package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

func decodeIn(t *testing.T, j jobRow) inEvent {
	t.Helper()
	var ev inEvent
	if err := json.Unmarshal(j.payload, &ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

type wantMsg struct {
	tenant uuid.UUID
	acct   uuid.UUID
	mid    string
	conv   string
	text   string
	media  string // "" for none
}

// Meta's recorded payloads are normalised to message.in events: key
// messenger:<account>:msg:<mid>, conversation psid:<sender>, the first
// attachment url as media_ref; echoes, receipts and postbacks queue nothing.
func TestMessengerFixturesAreNormalised(t *testing.T) {
	media1 := "https://scontent.xx.fbcdn.net/v/t1.15752-9/screenshot_1.jpg?_nc_cat=100&oh=abc"
	for _, tc := range []struct {
		fixture string
		want    []wantMsg
	}{
		{"text_message", []wantMsg{{tenantA, msgChanA, "m_text_0001", "psid:7000000000000001", "PJB-BLU-M আছে? Is the blue panjabi in stock?", ""}}},
		{"batched_two_entries", []wantMsg{
			{tenantA, msgChanA, "m_batch_a1", "psid:7000000000000011", "Size L ache?", ""},
			{tenantB, msgChanB, "m_batch_b1", "psid:7000000000000022", "Earbuds price koto?", ""},
		}},
		{"attachment_only", []wantMsg{{tenantA, msgChanA, "m_attach_0001", "psid:7000000000000001", "", media1}}},
		{"unknown_field", []wantMsg{{tenantA, msgChanA, "m_unknown_0001", "psid:7000000000000001", "Yes please", ""}}},
		{"echo", nil},
		{"delivery_receipt", nil},
		{"postback", nil},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			eachMenv(t, func(t *testing.T, e menv) {
				if code := signed(t, e, fixture(t, tc.fixture)); code != http.StatusOK {
					t.Fatalf("POST = %d, want 200", code)
				}
				got := map[uuid.UUID][]jobRow{tenantA: jobs(t, e.env, tenantA), tenantB: jobs(t, e.env, tenantB)}
				wantN := map[uuid.UUID]int{}
				for _, w := range tc.want {
					wantN[w.tenant]++
				}
				for tenant, js := range got {
					if len(js) != wantN[tenant] {
						t.Fatalf("tenant %s has %d jobs, want %d", tenant, len(js), wantN[tenant])
					}
				}
				for _, w := range tc.want {
					var ev inEvent
					for _, j := range got[w.tenant] {
						if strings.HasSuffix(j.dedupe, ":msg:"+w.mid) {
							ev = decodeIn(t, j)
							if j.kind != gateway.KindMessageIn {
								t.Errorf("kind = %q", j.kind)
							}
						}
					}
					media := ""
					if ev.Payload.MediaRef != nil {
						media = *ev.Payload.MediaRef
					}
					if ev.DedupeKey != "messenger:"+w.acct.String()+":msg:"+w.mid || ev.TenantID != w.tenant || ev.ChannelAccountID != w.acct ||
						ev.Type != "message.in" || ev.SchemaVersion != 1 || ev.ReceivedAt.IsZero() ||
						ev.Payload.ConversationRef != w.conv || ev.Payload.Text != w.text || media != w.media {
						t.Errorf("event for %s = %+v, want %+v", w.mid, ev, w)
					}
				}
			})
		})
	}
}

// Meta redelivers: replays and concurrent duplicates queue one event, and each
// is still ACKed.
func TestMessengerReplayIsDeduplicated(t *testing.T) {
	eachMenv(t, func(t *testing.T, e menv) {
		b := fixture(t, "batched_two_entries")
		var wg sync.WaitGroup
		codes := make([]int, 4)
		for i := range codes {
			wg.Go(func() { codes[i] = signed(t, e, b) })
		}
		wg.Wait()
		for i, c := range codes {
			if c != http.StatusOK {
				t.Errorf("delivery %d = %d, want 200", i, c)
			}
		}
		if a, b := len(jobs(t, e.env, tenantA)), len(jobs(t, e.env, tenantB)); a != 1 || b != 1 {
			t.Errorf("jobs A=%d B=%d, want 1 each", a, b)
		}
		if got := scrape(t, e); !strings.Contains(got, `gateway_webhooks_total{outcome="duplicate"}`) {
			t.Errorf("replays not counted as duplicates:\n%s", got)
		}
	})
}

// One tenant's batch is one transaction: when a message of the batch cannot be
// written (injected here: a trigger on jobs refuses one dedupe key), none of the
// batch is queued and Meta is told to retry (503). Once the fault is gone the
// same delivery queues everything.
func TestMessengerBatchIsOneTransactionPerTenant(t *testing.T) {
	eachMenv(t, func(t *testing.T, e menv) {
		for _, stmt := range []string{
			`CREATE FUNCTION inject_failure() RETURNS trigger LANGUAGE plpgsql AS $$
			 BEGIN
			   IF NEW.dedupe_key LIKE '%:msg:m_fail' THEN RAISE EXCEPTION 'injected failure'; END IF;
			   RETURN NEW;
			 END $$`,
			`CREATE TRIGGER inject_failure BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION inject_failure()`,
		} {
			if _, err := e.owner.Exec(e.ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		b := []byte(`{"object":"page","entry":[{"id":"` + msgPageA + `","messaging":[
			{"sender":{"id":"1"},"message":{"mid":"m_ok","text":"fine"}},
			{"sender":{"id":"2"},"message":{"mid":"m_fail","text":"refused by the injected fault"}}]}]}`)
		if code := signed(t, e, b); code != http.StatusServiceUnavailable {
			t.Fatalf("POST = %d, want 503", code)
		}
		if n := len(jobs(t, e.env, tenantA)); n != 0 {
			t.Fatalf("%d jobs queued from a failed batch, want 0 (atomic per tenant)", n)
		}
		if _, err := e.owner.Exec(e.ctx, `DROP TRIGGER inject_failure ON jobs`); err != nil {
			t.Fatal(err)
		}
		if code := signed(t, e, b); code != http.StatusOK {
			t.Fatalf("redelivery = %d, want 200", code)
		}
		if n := len(jobs(t, e.env, tenantA)); n != 2 {
			t.Fatalf("%d jobs after the redelivery, want 2", n)
		}
	})
}

// The ACK latency histogram and outcome counters cover the new route: handshake
// and POSTs alike.
func TestMessengerAckMetrics(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	if resp, err := http.Get(e.url + "?hub.mode=subscribe&hub.verify_token=" + verifyToken + "&hub.challenge=7"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	if resp, err := http.Get(e.url + "?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=7"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	b := fixture(t, "text_message")
	signed(t, e, b)
	postMsg(t, e.url, b, "")
	got := scrape(t, e)
	for _, want := range []string{
		"# TYPE gateway_webhook_ack_seconds histogram",
		"gateway_webhook_ack_seconds_count 4",
		`gateway_webhooks_total{outcome="verified"} 1`,
		`gateway_webhooks_total{outcome="queued"} 1`,
		`gateway_webhooks_total{outcome="unauthorized"} 2`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("metrics missing %q:\n%s", want, got)
		}
	}
}

// Gateway log lines mask ids and text (last 4 characters kept) and never carry
// a secret, a token or the app secret.
func TestMessengerLogsAreMaskedAndSecretFree(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	signed(t, e, fixture(t, "unknown_page"))
	postMsg(t, e.url, fixture(t, "text_message"), "") // refused
	signed(t, e, fixture(t, "text_message"))
	logs := logText(e.logs)
	if !strings.Contains(logs, `"external_id":"***9999"`) {
		t.Errorf("the unknown page is not logged masked:\n%s", logs)
	}
	for _, leak := range []string{"1199999999999999", "7000000000000077", "hello from a page we do not serve", appSecret, verifyToken, tokenA, tokenB} {
		if strings.Contains(logs, leak) {
			t.Errorf("log carries %q:\n%s", leak, logs)
		}
	}
}

// --- outbound ---------------------------------------------------------------

type jobState struct {
	status   string
	attempts int32
}

func outJobs(t *testing.T, e menv, tenant uuid.UUID) []jobState {
	t.Helper()
	var out []jobState
	err := pgx.BeginFunc(e.ctx, e.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
			return err
		}
		rows, err := tx.Query(e.ctx, `SELECT status, attempts FROM jobs WHERE tenant_id = $1 AND kind = 'message.out' ORDER BY id`, tenant)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s jobState
			if err := rows.Scan(&s.status, &s.attempts); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newOut(t *testing.T, e menv, sink *syncBuffer, perSecond int) *gateway.Outbound {
	t.Helper()
	return gateway.NewOutbound(sink, gateway.NewRateLimiter(perSecond, gateway.RealClock), gateway.RealClock).
		WithSender(e.m, pageTokens).WithLogger(e.log)
}

func outConsumer(t *testing.T, e menv) *queue.Consumer {
	t.Helper()
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", MaxAttempts: 5, Logger: quiet, Backoff: func(int32) time.Duration { return time.Hour }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMessengerOutboundSendsThroughGraph(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	enqueueOut(t, e.env, tenantA, msgChanA, 1) // conversation psid:c, text "reply 0"
	sink := &syncBuffer{}
	out := newOut(t, e, sink, 5)
	if n, err := outConsumer(t, e).RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	reqs := e.graph.requests()
	if len(reqs) != 1 {
		t.Fatalf("Graph got %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	q, _ := url.ParseQuery(r.RawQuery)
	if r.Method != http.MethodPost || r.Path != "/v99.0/me/messages" || q.Get("access_token") != tokenA || len(q) != 1 || r.ContentType != "application/json" {
		t.Errorf("request = %s %s ?%s (%s)", r.Method, r.Path, r.RawQuery, r.ContentType)
	}
	var body map[string]any
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatal(err)
	}
	want := `{"message":{"text":"reply 0"},"messaging_type":"RESPONSE","recipient":{"id":"c"}}`
	got, _ := json.Marshal(body)
	if string(got) != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if st := outJobs(t, e, tenantA); len(st) != 1 || st[0].status != "done" {
		t.Errorf("job = %+v, want done", st)
	}
	if recs := sink.records(t); len(recs) != 0 {
		t.Errorf("a Messenger send wrote %d mock sink lines", len(recs))
	}
}

// What the queue does with each Graph answer: transient answers retry (queued
// with the attempt counted), permanent ones dead-letter on the first attempt.
func TestMessengerOutboundClassifiesGraphErrors(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	sink := &syncBuffer{}
	out := newOut(t, e, sink, 100)
	c := outConsumer(t, e)
	graphErr := func(code, sub int) string {
		return `{"error":{"message":"(#` + strconv.Itoa(code) + `) text","type":"OAuthException","code":` + strconv.Itoa(code) + `,"error_subcode":` + strconv.Itoa(sub) + `,"fbtrace_id":"x"}}`
	}
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		permanent bool
	}{
		{"429", 429, graphErr(4, 0), false},
		{"500", 500, `oops`, false},
		{"503", 503, ``, false},
		{"400 rate limit code 4", 400, graphErr(4, 0), false},
		{"400 temporary code 2", 400, graphErr(2, 0), false},
		{"400 invalid parameter", 400, graphErr(100, 0), true},
		{"400 without a Graph body", 400, `<html>`, true},
		{"403", 403, graphErr(0, 0), true},
		{"401 bad token 190", 401, graphErr(190, 460), true},
		{"400 190", 400, graphErr(190, 0), true},
		{"403 code 10", 403, graphErr(10, 0), true},
		{"400 outside the window", 400, graphErr(10, 2018278), true},
		{"400 permission 200", 400, graphErr(200, 0), true},
		{"403 permission 299", 403, graphErr(299, 0), true},
	} {
		e.graph.respond(tc.status, tc.body)
		before := len(outJobs(t, e, tenantA))
		enqueueOut(t, e.env, tenantA, msgChanA, 1)
		if n, err := c.RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil || n != 1 {
			t.Fatalf("%s: RunOnce = %d, %v", tc.name, n, err)
		}
		st := outJobs(t, e, tenantA)
		if len(st) != before+1 {
			t.Fatalf("%s: %d jobs", tc.name, len(st))
		}
		got := st[len(st)-1]
		if tc.permanent && (got.status != "dead" || got.attempts != 1) {
			t.Errorf("%s: job %+v, want dead on the first attempt", tc.name, got)
		}
		if !tc.permanent && (got.status != "queued" || got.attempts != 1) {
			t.Errorf("%s: job %+v, want queued for a retry", tc.name, got)
		}
		// Park it so the next case claims its own job, not this retry.
		if err := pgx.BeginFunc(e.ctx, e.owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(e.ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantA.String()); err != nil {
				return err
			}
			_, err := tx.Exec(e.ctx, `UPDATE jobs SET status = 'done' WHERE tenant_id = $1 AND kind = 'message.out' AND status = 'queued'`, tenantA)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A network failure is transient: the job is retried.
func TestMessengerOutboundNetworkFailureRetries(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	enqueueOut(t, e.env, tenantA, msgChanA, 1)
	e.graph.srv.Close()
	out := newOut(t, e, &syncBuffer{}, 5)
	if n, err := outConsumer(t, e).RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	if st := outJobs(t, e, tenantA); len(st) != 1 || st[0].status != "queued" || st[0].attempts != 1 {
		t.Errorf("job = %+v, want queued for a retry", st)
	}
	if strings.Contains(logText(e.logs), tokenA) {
		t.Error("the token reached the log")
	}
}

// Misconfiguration cannot succeed on a retry: no sender for the channel, or no
// token for the account, dead-letters at once and sends nothing.
func TestMessengerOutboundMisconfigurationIsPermanent(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	c := outConsumer(t, e)

	enqueueOut(t, e.env, tenantA, msgChanA, 1)
	noMessenger := gateway.NewOutbound(&syncBuffer{}, gateway.NewRateLimiter(5, gateway.RealClock), gateway.RealClock)
	if n, err := c.RunOnce(e.ctx, gateway.KindMessageOut, noMessenger.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	if st := outJobs(t, e, tenantA); len(st) != 1 || st[0].status != "dead" || st[0].attempts != 1 {
		t.Errorf("no sender: job = %+v, want dead on the first attempt", st)
	}

	enqueueOut(t, e.env, tenantB, msgChanB, 1)
	noToken := gateway.NewOutbound(&syncBuffer{}, gateway.NewRateLimiter(5, gateway.RealClock), gateway.RealClock).
		WithSender(e.m, func(string) ([]byte, error) { return nil, context.DeadlineExceeded })
	if n, err := c.RunOnce(e.ctx, gateway.KindMessageOut, noToken.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	if st := outJobs(t, e, tenantB); len(st) != 1 || st[0].status != "dead" || st[0].attempts != 1 {
		t.Errorf("no token: job = %+v, want dead on the first attempt", st)
	}
	if n := len(e.graph.requests()); n != 0 {
		t.Errorf("%d requests reached Graph, want 0", n)
	}
}

// Messenger sends share the account rate limiter: past the budget a job is
// snoozed (no attempt counted, nothing sent).
func TestMessengerOutboundUsesTheRateLimiter(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	enqueueOut(t, e.env, tenantA, msgChanA, 2)
	out := newOut(t, e, &syncBuffer{}, 1)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := c.RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.graph.requests()); n != 1 {
		t.Errorf("%d sends in one second at 1/s, want 1", n)
	}
	st := outJobs(t, e, tenantA)
	if len(st) != 2 || st[0].status != "done" || st[1].status != "queued" || st[1].attempts != 0 {
		t.Errorf("jobs = %+v, want one done and one snoozed with its attempt refunded", st)
	}
}
