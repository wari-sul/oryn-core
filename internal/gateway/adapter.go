package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// InboundMessage is one customer message, normalised by a channel adapter. The
// gateway turns it into a message.in event (§7.1) once the account is resolved.
type InboundMessage struct {
	AccountExternalID string  // the channel account's external_id (Messenger: the Page id)
	SenderID          string  // the customer's channel id (Messenger: the PSID)
	MessageID         string  // unique within the account
	Text              string  // may be empty for a media-only message
	MediaRef          *string // the first attachment's url, if any
}

// Signing says how an adapter's POST bodies are authenticated.
type Signing int

const (
	// SigningPerAccount: each channel account has its own secret (its
	// secret_ref); the account is read from the still-untrusted body to find it
	// (the mock channel).
	SigningPerAccount Signing = iota
	// SigningApp: one app-wide secret, checked on the raw body before anything
	// is parsed or looked up (Messenger).
	SigningApp
)

// Limits bounds the work one webhook request may cause.
type Limits struct {
	// MaxBody is the largest accepted POST body in bytes (larger gets 413); zero
	// means MaxBodyBytes.
	MaxBody int
	// DBTimeout, when positive, bounds the account lookups and the enqueue of
	// one request; running out answers 503 so the channel retries (its dedupe
	// key absorbs a write that did commit). Zero means no bound beyond the
	// request's own context.
	DBTimeout time.Duration
}

// ErrNoHandshake is returned by VerifyWebhook for a channel without a GET
// handshake; the route then answers GET with 405.
var ErrNoHandshake = errors.New("gateway: channel has no webhook handshake")

// ErrBadWebhook is returned by ParseWebhook for a body that cannot be a webhook
// of the channel (the route answers 400).
var ErrBadWebhook = errors.New("gateway: malformed webhook body")

// Adapter is one messaging channel's side of the gateway: how its webhooks are
// verified and read, and how a reply is sent. Adapters hold no domain logic and
// no database access.
type Adapter interface {
	// Channel is the channel_accounts.channel value ("mock", "messenger"); it
	// is also the first segment of the message.in dedupe key.
	Channel() string
	// Signing tells the route how to authenticate POST bodies.
	Signing() Signing
	// Limits bounds the work one request may cause.
	Limits() Limits
	// VerifyWebhook answers the channel's GET handshake from the query: the
	// challenge to echo, or an error (ErrNoHandshake if the channel has none).
	VerifyWebhook(query url.Values) (challenge string, err error)
	// ParseWebhook reads a body into zero or more messages. For SigningApp the
	// signature has been checked already; for SigningPerAccount it has not (the
	// account named in the body is needed to find the secret), so the parse
	// must only extract. Shapes it does not handle (receipts, echoes, unknown
	// fields) yield no messages; a body that cannot be a webhook of the
	// channel is ErrBadWebhook.
	ParseWebhook(body []byte) ([]InboundMessage, error)
	// Send delivers text to recipientRef (the event's conversation_ref) with the
	// account's token. A failure is a *SendError saying whether a retry can help.
	Send(ctx context.Context, token, recipientRef, text string) error
}

// SendError is a failed send. Permanent means a retry cannot succeed (the
// channel rejected the message, the credentials or the recipient); otherwise
// the failure is transient and the queue retries it. Its text never contains
// the token or the message.
type SendError struct {
	Permanent bool
	Status    int    // HTTP status; 0 when no response arrived
	Code      int    // the channel's error code, if it gave one
	Subcode   int    // the channel's error subcode, if it gave one
	Msg       string // short, sanitised description
	Err       error  // underlying cause (never carries the request URL)
}

func (e *SendError) Error() string {
	kind := "transient"
	if e.Permanent {
		kind = "permanent"
	}
	s := fmt.Sprintf("send failed (%s)", kind)
	if e.Status != 0 {
		s += fmt.Sprintf(": http %d", e.Status)
	}
	if e.Code != 0 {
		s += fmt.Sprintf(" code %d", e.Code)
	}
	if e.Subcode != 0 {
		s += fmt.Sprintf(" subcode %d", e.Subcode)
	}
	if e.Msg != "" {
		s += ": " + e.Msg
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *SendError) Unwrap() error { return e.Err }

// IsPermanentSend reports whether err is, or wraps, a permanent *SendError.
func IsPermanentSend(err error) bool {
	se, ok := errors.AsType[*SendError](err)
	return ok && se.Permanent
}

// mask hides an identifier or text for logs, keeping only its last 4 characters
// ("***1234"); anything of 4 characters or fewer is fully hidden.
func mask(s string) string {
	r := []rune(s)
	if len(r) <= 4 {
		return "***"
	}
	return "***" + string(r[len(r)-4:])
}
