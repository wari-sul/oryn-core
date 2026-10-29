package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

// Job kinds are the §7.1 event types the gateway enqueues and consumes.
const (
	KindMessageIn  = events.TypeMessageIn
	KindMessageOut = events.TypeMessageOut
)

// SignatureHeader carries the webhook signature, "sha256=<hex HMAC-SHA256 of the
// raw body>" (the Messenger header and format).
const SignatureHeader = "X-Hub-Signature-256"

// MaxBodyBytes bounds a webhook body unless the adapter says otherwise (Limits);
// the mock channel keeps it.
const MaxBodyBytes = 64 << 10

// MaxIDBytes bounds account, sender and message ids: they end up in index keys
// (dedupe_key), which Postgres limits in size.
const MaxIDBytes = 256

// MockWebhook is the mock channel's inbound message (one message per request).
type MockWebhook struct {
	AccountID string  `json:"account_id"` // the channel account's external_id (a Page id)
	SenderID  string  `json:"sender_id"`  // the customer's channel id (a PSID)
	MessageID string  `json:"message_id"` // unique within the account
	Text      string  `json:"text"`
	MediaRef  *string `json:"media_ref"`
}

// SecretLookup returns the secret a channel account's secret_ref names.
type SecretLookup func(ref string) ([]byte, error)

// EnvSecrets resolves "env:NAME" references from the environment.
func EnvSecrets(ref string) ([]byte, error) {
	name, ok := strings.CutPrefix(ref, "env:")
	if !ok || name == "" {
		return nil, fmt.Errorf("unsupported secret reference %q", ref)
	}
	v := os.Getenv(name)
	if v == "" {
		return nil, fmt.Errorf("secret %s is not set", name)
	}
	return []byte(v), nil
}

// Inbound serves channel webhooks: it resolves the channel account, verifies
// the signature, and enqueues a message.in event — nothing else (dumb pipe: no
// domain logic, no LLM). The ACK never waits on the core.
type Inbound struct {
	pool    *pgxpool.Pool
	secrets SecretLookup
	log     *slog.Logger
	now     func() time.Time

	ack      *obs.Histogram
	outcomes *obs.CounterVec
}

// NewInbound registers the gateway's inbound metrics on reg.
func NewInbound(pool *pgxpool.Pool, secrets SecretLookup, reg *obs.Registry, log *slog.Logger) *Inbound {
	return &Inbound{
		pool:     pool,
		secrets:  secrets,
		log:      log,
		now:      time.Now,
		ack:      reg.NewHistogram("gateway_webhook_ack_seconds", "Time from webhook receipt to response, all outcomes.", obs.DefaultLatencyBuckets),
		outcomes: reg.NewCounterVec("gateway_webhooks_total", "Webhook requests by outcome.", "outcome"),
	}
}

// Outcomes of a webhook request (the gateway_webhooks_total label).
const (
	OutcomeQueued       = "queued"
	OutcomeDuplicate    = "duplicate"
	OutcomeUnauthorized = "unauthorized"
	OutcomeBadRequest   = "bad_request"
	OutcomeError        = "error"
	OutcomeVerified     = "verified" // a GET handshake answered
	OutcomeIgnored      = "ignored"  // authentic, but nothing to queue (receipts, echoes, unknown Pages)
)

// MockHandler serves /webhooks/mock (POST; other methods get 405 here, so the
// metrics see every request).
func (in *Inbound) MockHandler() http.Handler { return in.handler(MockAdapter{}, nil) }

// Handler serves adapter a's webhook route: GET answers the channel's handshake
// (405 if it has none), POST carries messages. appSecret is the app-wide secret
// of a SigningApp adapter and is required for it; it is unused otherwise.
func (in *Inbound) Handler(a Adapter, appSecret []byte) (http.Handler, error) {
	if a.Signing() == SigningApp && len(appSecret) == 0 {
		return nil, fmt.Errorf("gateway: %s webhook needs an app secret", a.Channel())
	}
	return in.handler(a, appSecret), nil
}

func (in *Inbound) handler(a Adapter, appSecret []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		res := in.serve(a, appSecret, r)
		if res.status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", allowed(a))
		}
		if res.challenge != "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
		}
		w.WriteHeader(res.status)
		if res.challenge != "" {
			io.WriteString(w, res.challenge)
		}
		in.ack.Observe(time.Since(start).Seconds())
		in.outcomes.Inc(res.outcome)
	})
}

// allowed is the Allow header of a 405: GET only where the channel has a handshake.
func allowed(a Adapter) string {
	if _, err := a.VerifyWebhook(url.Values{}); errors.Is(err, ErrNoHandshake) {
		return http.MethodPost
	}
	return http.MethodGet + ", " + http.MethodPost
}

// result is a webhook response. Failures carry no body, the same for every
// kind, so a caller learns nothing about why it was refused.
type result struct {
	status    int
	outcome   string
	challenge string // body of a successful handshake
}

func fail(status int, outcome string) result { return result{status: status, outcome: outcome} }

type resolved struct {
	acct, tenant uuid.UUID
	secretRef    string
	found        bool
}

func (in *Inbound) serve(a Adapter, appSecret []byte, r *http.Request) result {
	switch r.Method {
	case http.MethodPost:
	case http.MethodGet:
		challenge, err := a.VerifyWebhook(r.URL.Query())
		switch {
		case errors.Is(err, ErrNoHandshake):
			return fail(http.StatusMethodNotAllowed, OutcomeBadRequest)
		case err != nil:
			return fail(http.StatusForbidden, OutcomeUnauthorized)
		}
		return result{status: http.StatusOK, outcome: OutcomeVerified, challenge: challenge}
	default:
		return fail(http.StatusMethodNotAllowed, OutcomeBadRequest)
	}
	lim := a.Limits()
	maxBody := int64(lim.MaxBody)
	if maxBody <= 0 {
		maxBody = MaxBodyBytes
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			return fail(http.StatusRequestEntityTooLarge, OutcomeBadRequest)
		}
		return fail(http.StatusBadRequest, OutcomeBadRequest)
	}
	// An app-wide secret is checked before anything is parsed or looked up: an
	// unauthenticated request never reaches the JSON decoder or the database.
	if a.Signing() == SigningApp && !validSignature(appSecret, body, r.Header.Get(SignatureHeader)) {
		return fail(http.StatusUnauthorized, OutcomeUnauthorized)
	}
	// Per-account secrets: the account must be read from the (not yet verified)
	// body to know whose secret verifies it; nothing else is trusted until the
	// signature checks out.
	msgs, err := a.ParseWebhook(body)
	if err != nil {
		return fail(http.StatusBadRequest, OutcomeBadRequest)
	}
	ctx := r.Context()
	if lim.DBTimeout > 0 {
		// The channel wants its 200 within seconds (Meta: 5 s): past this bound the
		// request is refused with 503 and retried rather than left hanging.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lim.DBTimeout)
		defer cancel()
	}
	channel := a.Channel()
	accounts := map[string]resolved{}
	for _, m := range msgs {
		if _, done := accounts[m.AccountExternalID]; done {
			continue
		}
		acct, tenant, ref, found, err := resolveAccount(ctx, in.pool, channel, m.AccountExternalID)
		if err != nil {
			in.log.Error("gateway: resolve channel account", "err", err)
			return fail(http.StatusServiceUnavailable, OutcomeError)
		}
		accounts[m.AccountExternalID] = resolved{acct: acct, tenant: tenant, secretRef: ref, found: found}
		if a.Signing() == SigningApp {
			if !found {
				// Authentic but not ours (a Page we have no account for): ACK, or
				// Meta retries it; log it with the id masked.
				in.log.Warn("gateway: webhook for an unknown channel account", "channel", channel, "external_id", mask(m.AccountExternalID))
			}
			continue
		}
		if !found {
			// Same response as a bad signature: don't reveal which accounts exist.
			return fail(http.StatusUnauthorized, OutcomeUnauthorized)
		}
		secret, err := in.secrets(ref)
		if err != nil {
			in.log.Error("gateway: channel account secret", "channel_account_id", acct, "tenant_id", tenant, "err", err)
			return fail(http.StatusInternalServerError, OutcomeError)
		}
		if !validSignature(secret, body, r.Header.Get(SignatureHeader)) {
			return fail(http.StatusUnauthorized, OutcomeUnauthorized)
		}
	}

	// Build every event first (one tenant's batch is queued in one transaction).
	var order []uuid.UUID
	byTenant := map[uuid.UUID][]events.Event{}
	for _, m := range msgs {
		acc := accounts[m.AccountExternalID]
		if !acc.found {
			continue
		}
		if m.SenderID == "" || m.MessageID == "" || len(m.SenderID) > MaxIDBytes || len(m.MessageID) > MaxIDBytes {
			return fail(http.StatusBadRequest, OutcomeBadRequest)
		}
		ev, err := newMessageIn(channel, acc.acct, acc.tenant, events.MessageInKey(channel, acc.acct, m.MessageID), m, in.now())
		if err != nil {
			in.log.Error("gateway: build message.in", "channel_account_id", acc.acct, "tenant_id", acc.tenant, "err", err)
			return fail(http.StatusInternalServerError, OutcomeError)
		}
		if _, seen := byTenant[acc.tenant]; !seen {
			order = append(order, acc.tenant)
		}
		byTenant[acc.tenant] = append(byTenant[acc.tenant], ev)
	}
	if len(order) == 0 {
		return result{status: http.StatusOK, outcome: OutcomeIgnored}
	}
	inserted := 0
	for _, tenant := range order {
		evs := byTenant[tenant]
		err := pgx.BeginFunc(ctx, in.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(ctx, tx, tenant); err != nil {
				return err
			}
			for _, ev := range evs {
				raw, err := json.Marshal(ev) // New has validated it
				if err != nil {
					return err
				}
				_, ok, err := queue.Enqueue(ctx, tx, tenant, KindMessageIn, raw, ev.DedupeKey, time.Time{})
				if err != nil {
					return err
				}
				if ok {
					inserted++
				}
			}
			return nil
		})
		if err != nil {
			// Not ACKed: the channel retries, and the dedupe key absorbs a retry of
			// a write that did commit.
			in.log.Error("gateway: enqueue message.in", "channel_account_id", evs[0].ChannelAccountID, "tenant_id", tenant, "err", err)
			return fail(http.StatusServiceUnavailable, OutcomeError)
		}
	}
	if inserted == 0 {
		return result{status: http.StatusOK, outcome: OutcomeDuplicate}
	}
	return result{status: http.StatusOK, outcome: OutcomeQueued}
}

// newMessageIn builds the message.in event for m. The dedupe key's channel must
// be the channel the account was resolved under: an adapter builds keys only for
// its own channel, and this is where key and account meet (a mismatch would
// dedupe, or fail to dedupe, across channels).
func newMessageIn(resolvedChannel string, acct, tenant uuid.UUID, key string, m InboundMessage, at time.Time) (events.Event, error) {
	if keyChannel, _, _ := strings.Cut(key, ":"); keyChannel != resolvedChannel {
		return events.Event{}, fmt.Errorf("gateway: message.in key channel %q is not the resolved account's channel %q", keyChannel, resolvedChannel)
	}
	return events.New(KindMessageIn, tenant, acct, key, at,
		events.MessageIn{ConversationRef: "psid:" + m.SenderID, Text: m.Text, MediaRef: m.MediaRef})
}

// resolveAccount calls the SECURITY DEFINER function — the gateway's only
// cross-tenant read (§6 A3-4).
func resolveAccount(ctx context.Context, pool *pgxpool.Pool, channel, externalID string) (acct, tenant uuid.UUID, secretRef string, found bool, err error) {
	err = pool.QueryRow(ctx, `SELECT channel_account_id, tenant_id, secret_ref FROM orphis_resolve_channel_account($1, $2)`, channel, externalID).
		Scan(&acct, &tenant, &secretRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return acct, tenant, "", false, nil
	}
	if err != nil {
		return acct, tenant, "", false, err
	}
	return acct, tenant, secretRef, true, nil
}

// Sign returns the SignatureHeader value for body under secret.
func Sign(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func validSignature(secret, body []byte, header string) bool {
	got, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	sig, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return hmac.Equal(sig, m.Sum(nil))
}
