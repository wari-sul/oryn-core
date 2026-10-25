package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MessengerChannel is the channel name of the Messenger adapter.
const MessengerChannel = "messenger"

// Defaults of the Graph API endpoint (overridable for tests and version bumps).
//
// DefaultGraphVersion is v26.0 per Meta's docs as fetched in October 2026; the
// phase B live run must confirm it (older versions reach end of life and Graph
// then rejects or silently upgrades them).
const (
	DefaultGraphBase    = "https://graph.facebook.com"
	DefaultGraphVersion = "v26.0"
)

// Meta batches up to 1,000 updates in one POST and disables a subscription that
// keeps failing, so the Messenger route accepts far more than the mock's 64 KiB,
// and must answer inside Meta's 5 s: the database work of one request is cut off
// at DefaultMessengerDBTimeout (503, Meta retries).
const (
	MessengerMaxBodyBytes     = 1 << 20
	DefaultMessengerDBTimeout = 4 * time.Second
)

// maxGraphResponse bounds how much of a Graph response is read.
const maxGraphResponse = 64 << 10

// MessengerConfig configures the Messenger adapter.
type MessengerConfig struct {
	// VerifyToken is the secret Meta echoes in the GET handshake. Empty refuses
	// every handshake.
	VerifyToken string
	BaseURL     string       // default DefaultGraphBase
	Version     string       // default DefaultGraphVersion
	Client      *http.Client // default: 10 s timeout, no redirects
	// DBTimeout bounds the database work of one webhook request; default
	// DefaultMessengerDBTimeout.
	DBTimeout time.Duration
}

// Messenger is the Facebook Messenger adapter: Meta's webhook shapes in, the
// Graph Send API out.
type Messenger struct {
	verifyHash [sha256.Size]byte // the verify token, hashed: compared in constant time
	hasToken   bool
	base       string
	version    string
	client     *http.Client
	dbTimeout  time.Duration
}

// NewMessenger validates cfg and returns the adapter.
func NewMessenger(cfg MessengerConfig) (*Messenger, error) {
	base := strings.TrimRight(cmpOr(cfg.BaseURL, DefaultGraphBase), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" {
		return nil, fmt.Errorf("gateway: GRAPH_API_BASE %q is not an http(s) base URL", cfg.BaseURL)
	}
	version := cmpOr(cfg.Version, DefaultGraphVersion)
	if strings.ContainsAny(version, "/?#") {
		return nil, fmt.Errorf("gateway: GRAPH_API_VERSION %q is not a version", cfg.Version)
	}
	client := cfg.Client
	if client == nil {
		client = defaultGraphClient()
	}
	dbTimeout := cfg.DBTimeout
	if dbTimeout <= 0 {
		dbTimeout = DefaultMessengerDBTimeout
	}
	return &Messenger{
		verifyHash: sha256.Sum256([]byte(cfg.VerifyToken)),
		hasToken:   cfg.VerifyToken != "",
		base:       base,
		version:    version,
		client:     client,
		dbTimeout:  dbTimeout,
	}, nil
}

func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// defaultGraphClient bounds every phase of a send. Redirects are never followed:
// the request URL carries the Page token.
func defaultGraphClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 8 * time.Second,
			MaxIdleConnsPerHost:   10,
			IdleConnTimeout:       60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (*Messenger) Channel() string  { return MessengerChannel }
func (*Messenger) Signing() Signing { return SigningApp }

func (m *Messenger) Limits() Limits {
	return Limits{MaxBody: MessengerMaxBodyBytes, DBTimeout: m.dbTimeout}
}

var errHandshake = errors.New("gateway: webhook verification refused")

// VerifyWebhook answers Meta's subscription handshake: hub.mode=subscribe and a
// hub.verify_token equal to the configured one (compared in constant time); the
// challenge to echo is hub.challenge.
func (m *Messenger) VerifyWebhook(q url.Values) (string, error) {
	got := sha256.Sum256([]byte(q.Get("hub.verify_token")))
	tokenOK := subtle.ConstantTimeCompare(got[:], m.verifyHash[:]) == 1
	challenge := q.Get("hub.challenge")
	if !m.hasToken || !tokenOK || q.Get("hub.mode") != "subscribe" || challenge == "" || len(challenge) > MaxIDBytes {
		return "", errHandshake
	}
	return challenge, nil
}

// Meta's webhook is decoded leniently, piece by piece (the envelope, each entry,
// each event), so an unexpected shape in one never loses the rest.
type messengerEntry struct {
	ID        string            `json:"id"` // the Page id
	Messaging []json.RawMessage `json:"messaging"`
}

type messengerEvent struct {
	Sender struct {
		ID string `json:"id"`
	} `json:"sender"`
	Message *struct {
		MID         string `json:"mid"`
		Text        string `json:"text"`
		IsEcho      bool   `json:"is_echo"`
		Attachments []struct {
			Payload struct {
				URL string `json:"url"`
			} `json:"payload"`
		} `json:"attachments"`
	} `json:"message"`
}

// ParseWebhook flattens Meta's batched payload (entry[].messaging[]) into
// customer messages. Echoes of the Page's own sends, delivery and read receipts,
// postbacks and every other event without a message are ignored, as are
// messages with neither text nor an attachment url or with missing, oversize or
// NUL-bearing ids (U+0000 is stripped from text and media urls, nothing else is
// altered); a body that is not a JSON object is ErrBadWebhook.
func (*Messenger) ParseWebhook(body []byte) ([]InboundMessage, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, ErrBadWebhook
	}
	var entries []json.RawMessage
	if string(env["object"]) != `"page"` || json.Unmarshal(env["entry"], &entries) != nil {
		return nil, nil
	}
	var out []InboundMessage
	for _, rawEntry := range entries {
		var entry messengerEntry
		if json.Unmarshal(rawEntry, &entry) != nil || !validID(entry.ID) {
			continue
		}
		for _, rawEvent := range entry.Messaging {
			var ev messengerEvent
			if json.Unmarshal(rawEvent, &ev) != nil || ev.Message == nil || ev.Message.IsEcho {
				continue
			}
			msg := ev.Message
			if !validID(msg.MID) || !validID(ev.Sender.ID) {
				continue
			}
			var media *string
			for _, a := range msg.Attachments {
				if u := stripNUL(a.Payload.URL); u != "" {
					media = &u
					break
				}
			}
			text := stripNUL(msg.Text)
			if text == "" && media == nil {
				continue
			}
			out = append(out, InboundMessage{
				AccountExternalID: entry.ID, SenderID: ev.Sender.ID, MessageID: msg.MID, Text: text, MediaRef: media,
			})
		}
	}
	return out, nil
}

// validID reports whether s can be an account, sender or message id: non-empty,
// bounded, and free of U+0000 (which no text column or jsonb value can hold; an
// id cannot be repaired without changing its identity, so such a message is
// skipped).
func validID(s string) bool {
	return s != "" && len(s) <= MaxIDBytes && !strings.ContainsRune(s, 0)
}

// stripNUL removes U+0000 and nothing else. Postgres cannot store it in text or
// jsonb, so one such character in a customer's message would fail the write,
// get 503 on every retry by Meta and, left long enough, get the webhook
// subscription disabled.
func stripNUL(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

type graphSendRequest struct {
	Recipient     graphRecipient `json:"recipient"`
	MessagingType string         `json:"messaging_type"`
	Message       graphMessage   `json:"message"`
}

type graphRecipient struct {
	ID string `json:"id"`
}

type graphMessage struct {
	Text string `json:"text"`
}

type graphErrorBody struct {
	Error struct {
		Message     string `json:"message"`
		Code        int    `json:"code"`
		Subcode     int    `json:"error_subcode"`
		IsTransient bool   `json:"is_transient"`
	} `json:"error"`
}

// Send posts a RESPONSE message to the Graph Send API with the Page token as
// the access_token query parameter. The token and the text never appear in the
// returned error.
func (m *Messenger) Send(ctx context.Context, token, recipientRef, text string) error {
	psid, ok := strings.CutPrefix(recipientRef, "psid:")
	switch {
	case !ok || psid == "":
		return &SendError{Permanent: true, Msg: "recipient is not a psid reference"}
	case text == "":
		return &SendError{Permanent: true, Msg: "empty message text"}
	case token == "":
		return &SendError{Permanent: true, Msg: "no page token"}
	}
	payload, err := json.Marshal(graphSendRequest{
		Recipient: graphRecipient{ID: psid}, MessagingType: "RESPONSE", Message: graphMessage{Text: text},
	})
	if err != nil {
		return &SendError{Permanent: true, Msg: "encode request", Err: err}
	}
	endpoint := m.base + "/" + m.version + "/me/messages?" + url.Values{"access_token": {token}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return &SendError{Permanent: true, Msg: "build request", Err: scrubURL(err)}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return &SendError{Msg: "no response", Err: scrubURL(err)} // network, timeout, shutdown: retry
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxGraphResponse))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var ge graphErrorBody
	_ = json.Unmarshal(raw, &ge) // a non-JSON error body classifies by status alone
	e := ge.Error
	return &SendError{
		Permanent: graphPermanent(resp.StatusCode, e.Code, e.Subcode, e.IsTransient),
		Status:    resp.StatusCode, Code: e.Code, Subcode: e.Subcode, Msg: truncate(e.Message, 200),
	}
}

// Graph subcodes for "message sent outside of allowed window": Messenger
// (2018278) and Page/Instagram messaging (2534022).
const (
	graphSubcodeOutsideWindow     = 2018278
	graphSubcodeOutsideWindowPage = 2534022
)

// graphPermanent classifies a non-2xx Graph response: true when retrying cannot
// help. A closed messaging window (subcodes above) is permanent whatever else
// the error says. Rate limits and server trouble are transient whatever status
// carries them (Graph often uses 400/403 for them): codes 1 and 2 (unknown,
// temporary), 4 (app), 17 (user), 32 (Page), 341 (application request limit),
// 613 (custom limit), 80001 and 80006 (Page and Messenger business-use-case
// limits), and any error flagged is_transient. Auth errors (190, subcodes
// 458/460/463/467), invalid parameters (100), 10 (permission, incl. 2018065 and
// 2018108), permissions 200-299 and 551 (recipient unavailable) are permanent,
// as is any other 4xx.
func graphPermanent(status, code, subcode int, isTransient bool) bool {
	switch {
	case subcode == graphSubcodeOutsideWindow || subcode == graphSubcodeOutsideWindowPage:
		return true
	case isTransient:
		return false
	case status == http.StatusTooManyRequests || status >= 500:
		return false
	case code == 1 || code == 2 || code == 4 || code == 17 || code == 32 || code == 341 || code == 613 || code == 80001 || code == 80006:
		return false
	case code == 100 || code == 190 || code == 10 || code == 551 || (code >= 200 && code <= 299):
		return true
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout:
		return true
	}
	return false
}

// scrubURL drops the request URL (and with it the access_token) from a client
// error, keeping the operation and the cause.
func scrubURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
