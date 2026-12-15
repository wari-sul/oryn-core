package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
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
			{"oversize message id", body(t, pageA, "psid-1", strings.Repeat("m", gateway.MaxIDBytes+1), "x"), gateway.Sign(secret, body(t, pageA, "psid-1", strings.Repeat("m", gateway.MaxIDBytes+1), "x")), http.StatusBadRequest},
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
	if resp, err := e.srv.Client().Get(e.srv.URL + "/webhooks/mock"); err != nil || resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET webhook = %v, %v; want 405 with Allow: POST", resp, err)
	} else {
		resp.Body.Close()
	}
	resp, err := e.srv.Client().Get(e.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		"# TYPE gateway_webhook_ack_seconds histogram",
		`gateway_webhook_ack_seconds_bucket{le="0.5"}`,
		"gateway_webhook_ack_seconds_count 4",
		`gateway_webhooks_total{outcome="queued"} 1`,
		`gateway_webhooks_total{outcome="duplicate"} 1`,
		`gateway_webhooks_total{outcome="unauthorized"} 1`,
		`gateway_webhooks_total{outcome="bad_request"} 1`,
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("metrics missing %q:\n%s", want, text)
		}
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
	enqueueOut(t, e, tenantB, chanB, 2) // queued behind all of A's
	// One budget, shared by the limiter call below and every check: changing
	// the rate changes the expectations too, not just the limiter.
	const perSecond = 3
	sink := &syncBuffer{}
	out := gateway.NewOutbound(sink, gateway.NewRateLimiter(perSecond, gateway.RealClock), gateway.RealClock)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", Poll: 20 * time.Millisecond, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { c.Consume(ctx, gateway.KindMessageOut, out.Handle); close(done) }()
	// Delivery is at-least-once: a job sent again on retry yields a second
	// sink record with the same dedupe key. Count distinct messages,
	// keeping the first record seen for each key.
	dedupe := func(recs []gateway.SinkRecord) []gateway.SinkRecord {
		seen := make(map[string]struct{}, len(recs))
		uniq := make([]gateway.SinkRecord, 0, len(recs))
		for _, r := range recs {
			if _, ok := seen[r.DedupeKey]; ok {
				continue
			}
			seen[r.DedupeKey] = struct{}{}
			uniq = append(uniq, r)
		}
		return uniq
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(dedupe(sink.records(t))) < 8 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	recs := dedupe(sink.records(t))
	if len(recs) != 8 {
		t.Fatalf("sent %d distinct messages, want 8", len(recs))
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
	// SentAt is the limiter's grant time (ReserveAt), not a second clock
	// read after the grant, so spacing compares the very times the window
	// arithmetic used — no tolerance needed. Sort first, so the check does
	// not depend on sink write order matching grant order.
	slices.SortFunc(a, time.Time.Compare)
	for i := perSecond; i < len(a); i++ {
		if d := a[i].Sub(a[i-perSecond]); d < time.Second {
			t.Errorf("account A sends %d and %d are %s apart: over %d/s", i-perSecond, i, d, perSecond)
		}
	}
	// Loose upper bound, so over-throttling is caught too: 6 sends at
	// perSecond/s span about a second (two windows), so under 3s leaves
	// headroom for a loaded runner's poll and snooze delays.
	if span := a[len(a)-1].Sub(a[0]); span >= 3*time.Second {
		t.Errorf("account A took %s from first to last send: over-throttled", span)
	}
	// Account B has its own budget and is not held up behind A's throttled
	// backlog: both B sends go out before A's last (a shared budget, or a
	// consumer blocked on A, would put them after), and more than perSecond
	// sends land in one second — impossible under one shared perSecond/s
	// budget. (Counting sends in a window does not depend on how fast the
	// machine is, unlike a tight bound on the total span, which flaked on a
	// loaded CI runner; the loose bound above is the span check that remains.)
	for _, b := range byAccount[chanB] {
		if !b.Before(a[len(a)-1]) {
			t.Errorf("account B sent at %s, after A's last send %s: held up behind A", b, a[len(a)-1])
		}
	}
	all := make([]time.Time, 0, len(recs))
	for _, r := range recs {
		all = append(all, r.SentAt)
	}
	slices.SortFunc(all, time.Time.Compare)
	// More than perSecond sends within one second, across the two accounts.
	moreThanBudget := false
	for i := 0; i+perSecond < len(all); i++ {
		if all[i+perSecond].Sub(all[i]) < time.Second {
			moreThanBudget = true
			break
		}
	}
	if !moreThanBudget {
		t.Errorf("no %d sends within one second across two accounts at %d/s each: accounts share a budget", perSecond+1, perSecond)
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
