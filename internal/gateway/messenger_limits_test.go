package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

type evSpec struct{ page, sender, mid, text string }

// batchBody builds Meta's batched payload: one entry per page, in first-seen order.
func batchBody(t *testing.T, evs []evSpec) []byte {
	t.Helper()
	type message struct {
		MID  string `json:"mid"`
		Text string `json:"text"`
	}
	type event struct {
		Sender    map[string]string `json:"sender"`
		Recipient map[string]string `json:"recipient"`
		Timestamp int64             `json:"timestamp"`
		Message   message           `json:"message"`
	}
	type entry struct {
		ID        string  `json:"id"`
		Time      int64   `json:"time"`
		Messaging []event `json:"messaging"`
	}
	var entries []*entry
	byPage := map[string]*entry{}
	for _, e := range evs {
		en := byPage[e.page]
		if en == nil {
			en = &entry{ID: e.page, Time: 1761350000000}
			byPage[e.page] = en
			entries = append(entries, en)
		}
		en.Messaging = append(en.Messaging, event{
			Sender: map[string]string{"id": e.sender}, Recipient: map[string]string{"id": e.page},
			Timestamp: 1761350000000, Message: message{MID: e.mid, Text: e.text},
		})
	}
	b, err := json.Marshal(map[string]any{"object": "page", "entry": entries})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// events returns n events alternating between the two pages, with mids
// "<prefix>-<i>" and a text long enough to make a realistic body.
func events(prefix string, n int) []evSpec {
	text := strings.Repeat("Panjabi blue M ache? ", 12)
	out := make([]evSpec, n)
	for i := range out {
		page := msgPageA
		if i%2 == 1 {
			page = msgPageB
		}
		out[i] = evSpec{page: page, sender: fmt.Sprintf("70000000%08d", i), mid: fmt.Sprintf("%s-%d", prefix, i), text: text}
	}
	return out
}

// Meta batches up to 1,000 updates in one POST and disables a subscription that
// keeps failing: a full batch (hundreds of KiB, far over the mock's 64 KiB) is
// accepted and queued; past 1 MiB it is refused.
func TestMessengerAcceptsAFullMetaBatch(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	b := batchBody(t, events("big", 1000))
	if len(b) < 250<<10 || len(b) > 600<<10 {
		t.Fatalf("test batch is %d bytes, want roughly 300 KiB", len(b))
	}
	if len(b) <= gateway.MaxBodyBytes {
		t.Fatal("the batch must exceed the mock's cap to prove anything")
	}
	start := time.Now()
	if code := signed(t, e, b); code != http.StatusOK {
		t.Fatalf("%d byte batch = %d, want 200", len(b), code)
	}
	t.Logf("1000 events (%d bytes) acknowledged in %s", len(b), time.Since(start).Round(time.Millisecond))
	if a, bb := len(jobs(t, e.env, tenantA)), len(jobs(t, e.env, tenantB)); a != 500 || bb != 500 {
		t.Fatalf("queued A=%d B=%d, want 500 each", a, bb)
	}

	const oneMiB = 1 << 20 // literal on purpose: the cap itself is what is under test
	over := append([]byte(`{"object":"page","pad":"`), []byte(strings.Repeat("x", oneMiB))...)
	over = append(over, `"}`...)
	if code, _ := postMsg(t, e.url, over, gateway.Sign(appSecretBytes, over)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("body over 1 MiB = %d, want 413", code)
	}
	// Just under the cap is read in full (and then, being no webhook, ignored).
	under := append([]byte(`{"object":"page","pad":"`), []byte(strings.Repeat("x", oneMiB-100))...)
	under = append(under, `"}`...)
	if code, _ := postMsg(t, e.url, under, gateway.Sign(appSecretBytes, under)); code != http.StatusOK {
		t.Errorf("body just under 1 MiB = %d, want 200", code)
	}
}

// countTracer counts the statements a request runs, by kind.
type countTracer struct{ resolve, begin, insert atomic.Int64 }

func (c *countTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	switch sql := strings.ToLower(d.SQL); {
	case strings.Contains(sql, "orphis_resolve_channel_account"):
		c.resolve.Add(1)
	case sql == "begin":
		c.begin.Add(1)
	case strings.Contains(sql, "insert into jobs"):
		c.insert.Add(1)
	}
	return ctx
}

func (*countTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *countTracer) snapshot() [3]int64 {
	return [3]int64{c.resolve.Load(), c.begin.Load(), c.insert.Load()}
}

// The database work of a request scales with the Pages and tenants in it, not
// with its events: one account lookup per distinct Page and one transaction per
// tenant, whether the batch holds 500 events or 1000. (The jobs are inserted one
// statement per event inside that transaction.)
func TestMessengerRoundTripsDoNotScalePerEvent(t *testing.T) {
	tr := &countTracer{}
	e := newMenvTraced(t, storetest.Owners()[0], tr)
	for _, n := range []int{500, 1000} {
		before := tr.snapshot()
		start := time.Now()
		if code := signed(t, e, batchBody(t, events(fmt.Sprintf("rt%d", n), n))); code != http.StatusOK {
			t.Fatalf("%d events = %d, want 200", n, code)
		}
		after := tr.snapshot()
		resolves, begins, inserts := after[0]-before[0], after[1]-before[1], after[2]-before[2]
		t.Logf("%d events from 2 pages: %d lookups, %d transactions, %d inserts, %s", n, resolves, begins, inserts, time.Since(start).Round(time.Millisecond))
		if resolves != 2 || begins != 2 || inserts != int64(n) {
			t.Fatalf("%d events: %d lookups, %d transactions, %d inserts; want 2, 2, %d", n, resolves, begins, inserts, n)
		}
	}
}

// A database that does not answer cannot hold the webhook past Meta's 5 s: the
// request's database work is cut off and answered 503 so Meta retries.
func TestMessengerDatabaseWorkIsTimeBounded(t *testing.T) {
	m, err := gateway.NewMessenger(gateway.MessengerConfig{VerifyToken: verifyToken, DBTimeout: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h, err := gateway.NewInbound(blockingPool(t), secrets, obs.NewRegistry(), quiet).Handler(m, appSecretBytes)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 3 * time.Second}
	b := fixture(t, "text_message")
	post := func(sig string) (int, time.Duration, error) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(string(b)))
		req.Header.Set(gateway.SignatureHeader, sig)
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return 0, time.Since(start), err
		}
		resp.Body.Close()
		return resp.StatusCode, time.Since(start), nil
	}
	code, took, err := post(gateway.Sign(appSecretBytes, b))
	if err != nil || code != http.StatusServiceUnavailable || took > 2*time.Second {
		t.Fatalf("signed request with a hanging database = %d after %s (%v), want 503 within the bound", code, took, err)
	}
	if code, _, err := post("sha256=00"); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, %v, want 401", code, err)
	}
}

// U+0000 cannot be stored in text or jsonb. One in a customer's message must not
// fail the write (503 on every retry would get the subscription disabled): it
// is stripped from text and media urls, every other character is left as it
// was, and messages whose ids contain one are skipped.
func TestMessengerStripsNULAndKeepsEverythingElse(t *testing.T) {
	eachMenv(t, func(t *testing.T, e menv) {
		type attach struct {
			Type    string            `json:"type"`
			Payload map[string]string `json:"payload"`
		}
		msg := func(sender, mid, text string, urls ...string) map[string]any {
			m := map[string]any{"mid": mid}
			if text != "" {
				m["text"] = text
			}
			var as []attach
			for _, u := range urls {
				as = append(as, attach{"image", map[string]string{"url": u}})
			}
			if as != nil {
				m["attachments"] = as
			}
			return map[string]any{"sender": map[string]string{"id": sender}, "message": m}
		}
		raw, err := json.Marshal(map[string]any{"object": "page", "entry": []any{
			map[string]any{"id": msgPageA, "messaging": []any{
				msg("1", "m_text_nul", "a\x00b ✓ \x01\t বাংলা \U0001F600\x00"),
				msg("2", "m_media_nul", "\x00", "https://cdn.example/\x00img.jpg?x=1"),
				msg("3", "m_only_nul", "\x00\x00"),
				msg("4", "m\x00_nul_mid", "skipped: NUL in the message id"),
				msg("5\x00", "m_nul_sender", "skipped: NUL in the sender id"),
				msg("6", "m_clean", "clean"),
			}},
			map[string]any{"id": msgPageA + "\x00", "messaging": []any{msg("7", "m_nul_page", "skipped: NUL in the page id")}},
		}})
		if err != nil || !strings.Contains(string(raw), `\u0000`) {
			t.Fatalf("test body has no NUL escapes: %v", err)
		}
		if code := signed(t, e, raw); code != http.StatusOK {
			t.Fatalf("POST = %d, want 200", code)
		}
		got := map[string]inEvent{}
		for _, j := range jobs(t, e.env, tenantA) {
			ev := decodeIn(t, j)
			got[ev.DedupeKey[strings.LastIndex(ev.DedupeKey, ":msg:")+5:]] = ev
		}
		if len(got) != 3 {
			t.Fatalf("queued %d messages (%v), want m_text_nul, m_media_nul and m_clean", len(got), got)
		}
		if ev := got["m_text_nul"]; ev.Payload.Text != "ab ✓ \x01\t বাংলা \U0001F600" || ev.Payload.MediaRef != nil {
			t.Errorf("m_text_nul payload = %+v, want only the NULs removed", ev.Payload)
		}
		if ev := got["m_media_nul"]; ev.Payload.Text != "" || ev.Payload.MediaRef == nil || *ev.Payload.MediaRef != "https://cdn.example/img.jpg?x=1" {
			t.Errorf("m_media_nul payload = %+v, want an empty text and the url without its NUL", ev.Payload)
		}
		if ev := got["m_clean"]; ev.Payload.Text != "clean" || ev.Payload.ConversationRef != "psid:6" {
			t.Errorf("m_clean payload = %+v", ev.Payload)
		}
	})
}
