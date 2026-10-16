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
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
)

// Job kinds are the §7.1 event types the gateway enqueues and consumes.
const (
	KindMessageIn  = "message.in"
	KindMessageOut = "message.out"
)

// SignatureHeader carries the webhook signature, "sha256=<hex HMAC-SHA256 of the
// raw body>" (the Messenger header and format).
const SignatureHeader = "X-Hub-Signature-256"

// MaxBodyBytes bounds a webhook body.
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

// event is the §7.1 internal message event (v1, frozen). T5 moves the type and
// its codec to internal/events; the wire format is the contract.
type event struct {
	EventID          uuid.UUID       `json:"event_id"`
	SchemaVersion    int             `json:"schema_version"`
	Type             string          `json:"type"`
	TenantID         uuid.UUID       `json:"tenant_id"`
	ChannelAccountID uuid.UUID       `json:"channel_account_id"`
	DedupeKey        string          `json:"dedupe_key"`
	ReceivedAt       time.Time       `json:"received_at"`
	Payload          json.RawMessage `json:"payload"`
}

type messageInPayload struct {
	ConversationRef string  `json:"conversation_ref"`
	Text            string  `json:"text"`
	MediaRef        *string `json:"media_ref"`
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
)

// MockHandler serves /webhooks/mock (POST; other methods get 405 here, so the
// metrics see every request).
func (in *Inbound) MockHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		status, outcome := in.serveMock(r)
		if status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", http.MethodPost)
		}
		w.WriteHeader(status)
		in.ack.Observe(time.Since(start).Seconds())
		in.outcomes.Inc(outcome)
	})
}

func (in *Inbound) serveMock(r *http.Request) (status int, outcome string) {
	if r.Method != http.MethodPost {
		return http.StatusMethodNotAllowed, OutcomeBadRequest
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, MaxBodyBytes))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			return http.StatusRequestEntityTooLarge, OutcomeBadRequest
		}
		return http.StatusBadRequest, OutcomeBadRequest
	}
	// The account must be read from the (not yet verified) body to know whose
	// secret verifies it; nothing else is trusted until the signature checks out.
	var msg MockWebhook
	if err := json.Unmarshal(body, &msg); err != nil || msg.AccountID == "" || len(msg.AccountID) > MaxIDBytes {
		return http.StatusBadRequest, OutcomeBadRequest
	}
	ctx := r.Context()
	acct, tenant, ref, found, err := resolveAccount(ctx, in.pool, "mock", msg.AccountID)
	if err != nil {
		in.log.Error("gateway: resolve channel account", "err", err)
		return http.StatusServiceUnavailable, OutcomeError
	}
	if !found {
		// Same response as a bad signature: don't reveal which accounts exist.
		return http.StatusUnauthorized, OutcomeUnauthorized
	}
	secret, err := in.secrets(ref)
	if err != nil {
		in.log.Error("gateway: channel account secret", "channel_account_id", acct, "tenant_id", tenant, "err", err)
		return http.StatusInternalServerError, OutcomeError
	}
	if !validSignature(secret, body, r.Header.Get(SignatureHeader)) {
		return http.StatusUnauthorized, OutcomeUnauthorized
	}
	if msg.SenderID == "" || msg.MessageID == "" || len(msg.SenderID) > MaxIDBytes || len(msg.MessageID) > MaxIDBytes {
		return http.StatusBadRequest, OutcomeBadRequest
	}

	payload, err := json.Marshal(messageInPayload{ConversationRef: "psid:" + msg.SenderID, Text: msg.Text, MediaRef: msg.MediaRef})
	if err != nil {
		return http.StatusInternalServerError, OutcomeError
	}
	ev := event{
		EventID:          uuid.New(),
		SchemaVersion:    1,
		Type:             KindMessageIn,
		TenantID:         tenant,
		ChannelAccountID: acct,
		DedupeKey:        fmt.Sprintf("mock:%s:msg:%s", acct, msg.MessageID),
		ReceivedAt:       in.now().UTC(),
		Payload:          payload,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return http.StatusInternalServerError, OutcomeError
	}
	var inserted bool
	err = pgx.BeginFunc(ctx, in.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		_, inserted, err = queue.Enqueue(ctx, tx, tenant, KindMessageIn, raw, ev.DedupeKey, time.Time{})
		return err
	})
	if err != nil {
		// Not ACKed: the channel retries, and the dedupe key absorbs a retry of a
		// write that did commit.
		in.log.Error("gateway: enqueue message.in", "channel_account_id", acct, "tenant_id", tenant, "err", err)
		return http.StatusServiceUnavailable, OutcomeError
	}
	if !inserted {
		return http.StatusOK, OutcomeDuplicate
	}
	return http.StatusOK, OutcomeQueued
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
