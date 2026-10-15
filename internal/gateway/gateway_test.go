package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orhis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
	chanA   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	chanB   = uuid.MustParse("b0000000-0000-4000-8000-000000000c01")
)

const pageA, pageB = "page-dhaka-threads", "page-ctg-gadgets"

var (
	secret = []byte("test-secret")
	quiet  = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func secrets(ref string) ([]byte, error) {
	if ref == "env:HMAC_MOCK_SECRET" {
		return secret, nil
	}
	return nil, fmt.Errorf("unknown ref %q", ref)
}

type env struct {
	ctx   context.Context
	owner *pgx.Conn
	pool  *pgxpool.Pool
	reg   *obs.Registry
	srv   *httptest.Server
}

func newEnv(t *testing.T, owner storetest.Owner) env {
	t.Helper()
	ctx := context.Background()
	d := storetest.NewDB(t, owner)
	conn, err := pgx.Connect(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, conn, f); err != nil {
		t.Fatal(err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	reg := obs.NewRegistry()
	mux := http.NewServeMux()
	mux.Handle("/webhooks/mock", gateway.NewInbound(pool, secrets, reg, quiet).MockHandler())
	mux.Handle("GET /metrics", reg.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return env{ctx: ctx, owner: conn, pool: pool, reg: reg, srv: srv}
}

func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

func body(t *testing.T, page, sender, msgID, text string) []byte {
	t.Helper()
	b, err := json.Marshal(gateway.MockWebhook{AccountID: page, SenderID: sender, MessageID: msgID, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// post sends b with the given signature header ("" sends none).
func post(t *testing.T, e env, b []byte, sig string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/webhooks/mock", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if sig != "" {
		req.Header.Set(gateway.SignatureHeader, sig)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

type jobRow struct {
	kind, dedupe string
	payload      []byte
}

// jobs returns tenant's jobs as the owner, scoped to that tenant.
func jobs(t *testing.T, e env, tenant uuid.UUID) []jobRow {
	t.Helper()
	var out []jobRow
	err := pgx.BeginFunc(e.ctx, e.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
			return err
		}
		rows, err := tx.Query(e.ctx, `SELECT kind, coalesce(dedupe_key, ''), payload FROM jobs WHERE tenant_id = $1 ORDER BY id`, tenant)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r jobRow
			if err := rows.Scan(&r.kind, &r.dedupe, &r.payload); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type inEvent struct {
	EventID          uuid.UUID `json:"event_id"`
	SchemaVersion    int       `json:"schema_version"`
	Type             string    `json:"type"`
	TenantID         uuid.UUID `json:"tenant_id"`
	ChannelAccountID uuid.UUID `json:"channel_account_id"`
	DedupeKey        string    `json:"dedupe_key"`
	ReceivedAt       time.Time `json:"received_at"`
	Payload          struct {
		ConversationRef string  `json:"conversation_ref"`
		Text            string  `json:"text"`
		MediaRef        *string `json:"media_ref"`
	} `json:"payload"`
}

func TestSignedWebhookIsQueued(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		b := body(t, pageA, "psid-1", "m-1", "PJB-BLU-M ache?")
		if code := post(t, e, b, gateway.Sign(secret, b)); code != http.StatusOK {
			t.Fatalf("signed POST = %d, want 200", code)
		}
		js := jobs(t, e, tenantA)
		if len(js) != 1 {
			t.Fatalf("tenant A jobs = %d, want 1", len(js))
		}
		wantKey := "mock:" + chanA.String() + ":msg:m-1"
		if js[0].kind != gateway.KindMessageIn || js[0].dedupe != wantKey {
			t.Errorf("job kind=%q dedupe=%q, want message.in %q", js[0].kind, js[0].dedupe, wantKey)
		}
		var ev inEvent
		if err := json.Unmarshal(js[0].payload, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.EventID == uuid.Nil || ev.SchemaVersion != 1 || ev.Type != "message.in" || ev.TenantID != tenantA ||
			ev.ChannelAccountID != chanA || ev.DedupeKey != wantKey || ev.ReceivedAt.IsZero() ||
			ev.Payload.ConversationRef != "psid:psid-1" || ev.Payload.Text != "PJB-BLU-M ache?" || ev.Payload.MediaRef != nil {
			t.Errorf("event = %+v", ev)
		}
		if n := len(jobs(t, e, tenantB)); n != 0 {
			t.Errorf("tenant B jobs = %d, want 0", n)
		}
	})
}

func TestWebhookRoutesToTheAccountsTenant(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		b := body(t, pageB, "psid-9", "m-1", "hello") // same message id as tenant A's: per-account keys
		if code := post(t, e, b, gateway.Sign(secret, b)); code != http.StatusOK {
			t.Fatalf("POST = %d", code)
		}
		a := body(t, pageA, "psid-1", "m-1", "hi")
		if code := post(t, e, a, gateway.Sign(secret, a)); code != http.StatusOK {
			t.Fatalf("POST = %d", code)
		}
		jb, ja := jobs(t, e, tenantB), jobs(t, e, tenantA)
		if len(jb) != 1 || len(ja) != 1 {
			t.Fatalf("jobs A=%d B=%d, want 1 each", len(ja), len(jb))
		}
		if want := "mock:" + chanB.String() + ":msg:m-1"; jb[0].dedupe != want {
			t.Errorf("tenant B dedupe = %q, want %q", jb[0].dedupe, want)
		}
	})
}

func TestUnsignedOrBadlySignedWebhookIsRejected(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		b := body(t, pageA, "psid-1", "m-1", "hi")
		tampered := body(t, pageA, "psid-1", "m-1", "hi!")
		for _, tc := range []struct {
			name string
			body []byte
			sig  string
			want int
		}{
			{"unsigned", b, "", http.StatusUnauthorized},
			{"wrong secret", b, gateway.Sign([]byte("other"), b), http.StatusUnauthorized},
			{"tampered body", tampered, gateway.Sign(secret, b), http.StatusUnauthorized},
			{"no sha256 prefix", b, strings.TrimPrefix(gateway.Sign(secret, b), "sha256="), http.StatusUnauthorized},
			{"not hex", b, "sha256=zz", http.StatusUnauthorized},
			{"unknown account", body(t, "no-such-page", "p", "m", "x"), gateway.Sign(secret, body(t, "no-such-page", "p", "m", "x")), http.StatusUnauthorized},
			{"malformed json", []byte("{"), gateway.Sign(secret, []byte("{")), http.StatusBadRequest},
			{"missing message id", body(t, pageA, "psid-1", "", "x"), gateway.Sign(secret, body(t, pageA, "psid-1", "", "x")), http.StatusBadRequest},
		} {
			if code := post(t, e, tc.body, tc.sig); code != tc.want {
				t.Errorf("%s: POST = %d, want %d", tc.name, code, tc.want)
			}
		}
		big := bytes.Repeat([]byte("x"), gateway.MaxBodyBytes+1)
		if code := post(t, e, big, gateway.Sign(secret, big)); code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversize: POST = %d, want 413", code)
		}
		if n := len(jobs(t, e, tenantA)); n != 0 {
			t.Errorf("rejected requests queued %d jobs", n)
		}
	})
}

func TestDuplicateWebhookQueuesOneEvent(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		b := body(t, pageA, "psid-1", "m-dup", "hi")
		sig := gateway.Sign(secret, b)
		var wg sync.WaitGroup
		codes := make([]int, 5)
		for i := range codes {
			wg.Go(func() { codes[i] = post(t, e, b, sig) })
		}
		wg.Wait()
		for i, c := range codes {
			if c != http.StatusOK {
				t.Errorf("POST %d = %d, want 200 (a duplicate is ACKed)", i, c)
			}
		}
		if n := len(jobs(t, e, tenantA)); n != 1 {
			t.Errorf("jobs = %d, want 1", n)
		}
	})
}

func TestAckMetricsAreExported(t *testing.T) {
	e := newEnv(t, storetest.Owners()[0])
	b := body(t, pageA, "psid-1", "m-1", "hi")
	post(t, e, b, gateway.Sign(secret, b))
	post(t, e, b, gateway.Sign(secret, b))
	post(t, e, b, "")
	resp, err := e.srv.Client().Get(e.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		"# TYPE gateway_webhook_ack_seconds histogram",
		`gateway_webhook_ack_seconds_bucket{le="0.5"}`,
		"gateway_webhook_ack_seconds_count 3",
		`gateway_webhooks_total{outcome="queued"} 1`,
		`gateway_webhooks_total{outcome="duplicate"} 1`,
		`gateway_webhooks_total{outcome="unauthorized"} 1`,
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("metrics missing %q:\n%s", want, text)
		}
	}
}

// fakeClock advances only when a waiter sleeps, so limiter tests are instant
// and exact.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func TestRateLimiterPerAccountPerSecond(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	l := gateway.NewRateLimiter(3, clock)
	ctx := context.Background()
	var times []time.Time
	for range 10 {
		if err := l.Wait(ctx, chanA); err != nil {
			t.Fatal(err)
		}
		times = append(times, clock.Now())
	}
	// No one-second window holds more than 3 sends …
	for i := 3; i < len(times); i++ {
		if d := times[i].Sub(times[i-3]); d < time.Second {
			t.Errorf("sends %d and %d are %s apart: 4 sends within a second", i-3, i, d)
		}
	}
	// … and the limiter waits no longer than it must: 10 sends at 3/s end at 3s.
	if got := times[9].Sub(times[0]); got != 3*time.Second {
		t.Errorf("10 sends took %s, want 3s", got)
	}
	// Another account has its own budget.
	before := clock.Now()
	for range 3 {
		if err := l.Wait(ctx, chanB); err != nil {
			t.Fatal(err)
		}
	}
	if clock.Now() != before {
		t.Errorf("account B waited on account A's budget")
	}
	// A cancelled wait returns the context's error and takes no budget.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.Wait(cctx, chanB); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Wait = %v, want context.Canceled", err)
	}
}

// enqueueOut commits a message.out event for tenant through the app pool.
func enqueueOut(t *testing.T, e env, tenant, account uuid.UUID, n int) {
	t.Helper()
	err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		for i := range n {
			id := uuid.New()
			ev := map[string]any{
				"event_id": id, "schema_version": 1, "type": "message.out", "tenant_id": tenant,
				"channel_account_id": account, "dedupe_key": "out:" + id.String(), "received_at": time.Now().UTC(),
				"payload": map[string]any{"conversation_ref": "psid:c", "text": fmt.Sprintf("reply %d", i)},
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if _, _, err := queue.Enqueue(e.ctx, tx, tenant, gateway.KindMessageOut, raw, "out:"+id.String(), time.Time{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// syncBuffer is a goroutine-safe sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) records(t *testing.T) []gateway.SinkRecord {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []gateway.SinkRecord
	for line := range strings.SplitSeq(strings.TrimSpace(s.b.String()), "\n") {
		if line == "" {
			continue
		}
		var r gateway.SinkRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("sink line %q: %v", line, err)
		}
		out = append(out, r)
	}
	return out
}

// End to end: message.out jobs are sent to the sink, each account throttled to
// its per-second budget, across tenants.
func TestOutboundSendsThrottledPerAccount(t *testing.T) {
	e := newEnv(t, storetest.Owners()[0])
	enqueueOut(t, e, tenantA, chanA, 6)
	enqueueOut(t, e, tenantB, chanB, 2)
	sink := &syncBuffer{}
	out := gateway.NewOutbound(sink, gateway.NewRateLimiter(3, gateway.RealClock), gateway.RealClock)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", Poll: 20 * time.Millisecond, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { c.Consume(ctx, gateway.KindMessageOut, out.Handle); close(done) }()
	deadline := time.Now().Add(15 * time.Second)
	for len(sink.records(t)) < 8 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	recs := sink.records(t)
	if len(recs) != 8 {
		t.Fatalf("sent %d, want 8", len(recs))
	}
	byAccount := map[uuid.UUID][]time.Time{}
	for _, r := range recs {
		if (r.ChannelAccountID == chanA) != (r.TenantID == tenantA) {
			t.Errorf("record %+v: account and tenant disagree", r)
		}
		byAccount[r.ChannelAccountID] = append(byAccount[r.ChannelAccountID], r.SentAt)
	}
	a := byAccount[chanA]
	if len(a) != 6 {
		t.Fatalf("account A sent %d, want 6", len(a))
	}
	for i := 3; i < len(a); i++ {
		if d := a[i].Sub(a[i-3]); d < time.Second {
			t.Errorf("account A sends %d and %d are %s apart: over 3/s", i-3, i, d)
		}
	}
	// Account B has its own budget: with A's 6 at 3/s, all 8 sends fit in about
	// one second (a shared budget would need over two).
	first, last := recs[0].SentAt, recs[0].SentAt
	for _, r := range recs {
		if r.SentAt.Before(first) {
			first = r.SentAt
		}
		if r.SentAt.After(last) {
			last = r.SentAt
		}
	}
	if span := last.Sub(first); span >= 1800*time.Millisecond {
		t.Errorf("8 sends over two accounts took %s: accounts share a budget", span)
	}
}

// A message.out naming another tenant's channel account is not sent.
func TestOutboundRefusesAnotherTenantsAccount(t *testing.T) {
	e := newEnv(t, storetest.Owners()[0])
	enqueueOut(t, e, tenantA, chanB, 1)
	sink := &syncBuffer{}
	out := gateway.NewOutbound(sink, gateway.NewRateLimiter(3, gateway.RealClock), gateway.RealClock)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := c.RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	if recs := sink.records(t); len(recs) != 0 {
		t.Errorf("sent %d records through another tenant's account", len(recs))
	}
}
