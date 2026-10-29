package gateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

func TestParseWebhookOverFixtures(t *testing.T) {
	m := newMessenger(t, "http://unused.invalid")
	media := "https://scontent.xx.fbcdn.net/v/t1.15752-9/screenshot_1.jpg?_nc_cat=100&oh=abc"
	for _, tc := range []struct {
		fixture string
		want    []gateway.InboundMessage
	}{
		{"text_message", []gateway.InboundMessage{{AccountExternalID: msgPageA, SenderID: "7000000000000001", MessageID: "m_text_0001", Text: "PJB-BLU-M আছে? Is the blue panjabi in stock?"}}},
		{"batched_two_entries", []gateway.InboundMessage{
			{AccountExternalID: msgPageA, SenderID: "7000000000000011", MessageID: "m_batch_a1", Text: "Size L ache?"},
			{AccountExternalID: msgPageB, SenderID: "7000000000000022", MessageID: "m_batch_b1", Text: "Earbuds price koto?"},
		}},
		{"attachment_only", []gateway.InboundMessage{{AccountExternalID: msgPageA, SenderID: "7000000000000001", MessageID: "m_attach_0001", MediaRef: &media}}},
		{"unknown_field", []gateway.InboundMessage{{AccountExternalID: msgPageA, SenderID: "7000000000000001", MessageID: "m_unknown_0001", Text: "Yes please"}}},
		{"unknown_page", []gateway.InboundMessage{
			{AccountExternalID: "1199999999999999", SenderID: "7000000000000077", MessageID: "m_unknown_page_1", Text: "hello from a page we do not serve"},
			{AccountExternalID: msgPageA, SenderID: "7000000000000001", MessageID: "m_known_page_1", Text: "hello from a page we serve"},
		}},
		{"echo", nil},
		{"delivery_receipt", nil},
		{"postback", nil},
	} {
		got, err := m.ParseWebhook(fixture(t, tc.fixture))
		if err != nil {
			t.Errorf("%s: %v", tc.fixture, err)
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: %d messages, want %d: %+v", tc.fixture, len(got), len(tc.want), got)
			continue
		}
		for i := range got {
			g, w := got[i], tc.want[i]
			if g.AccountExternalID != w.AccountExternalID || g.SenderID != w.SenderID || g.MessageID != w.MessageID || g.Text != w.Text ||
				(g.MediaRef == nil) != (w.MediaRef == nil) || (g.MediaRef != nil && *g.MediaRef != *w.MediaRef) {
				t.Errorf("%s[%d] = %+v, want %+v", tc.fixture, i, g, w)
			}
		}
	}
}

// Unknown or hostile shapes never panic and never produce a message; only a
// body that is not a JSON object is an error.
func TestParseWebhookToleratesUnknownShapes(t *testing.T) {
	m := newMessenger(t, "http://unused.invalid")
	long := strings.Repeat("9", gateway.MaxIDBytes+1)
	for name, body := range map[string]string{
		"null":                    `null`,
		"empty object":            `{}`,
		"other object":            `{"object":"instagram","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"m","text":"x"}}]}]}`,
		"entry not a list":        `{"object":"page","entry":"x"}`,
		"entry elements wrong":    `{"object":"page","entry":[1,"a",null,[]]}`,
		"numeric page id":         `{"object":"page","entry":[{"id":1,"messaging":[{"sender":{"id":"2"},"message":{"mid":"m","text":"x"}}]}]}`,
		"no page id":              `{"object":"page","entry":[{"messaging":[{"sender":{"id":"2"},"message":{"mid":"m","text":"x"}}]}]}`,
		"messaging not a list":    `{"object":"page","entry":[{"id":"1","messaging":{}}]}`,
		"message not an object":   `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":"hi"}]}]}`,
		"text is a number":        `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"m","text":5}}]}]}`,
		"no sender":               `{"object":"page","entry":[{"id":"1","messaging":[{"message":{"mid":"m","text":"x"}}]}]}`,
		"no mid":                  `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"text":"x"}}]}]}`,
		"neither text nor media":  `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"m"}}]}]}`,
		"attachment without url":  `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"m","attachments":[{"type":"location","payload":{"coordinates":{"lat":1,"long":2}}}]}}]}]}`,
		"attachments wrong type":  `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"m","attachments":"x"}}]}]}`,
		"oversize mid":            `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"message":{"mid":"` + long + `","text":"x"}}]}]}`,
		"oversize sender":         `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"` + long + `"},"message":{"mid":"m","text":"x"}}]}]}`,
		"oversize page id":        `{"object":"page","entry":[{"id":"` + long + `","messaging":[{"sender":{"id":"2"},"message":{"mid":"m","text":"x"}}]}]}`,
		"echo flag":               `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"1"},"message":{"is_echo":true,"mid":"m","text":"x"}}]}]}`,
		"echo with an attachment": `{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"1"},"message":{"is_echo":true,"mid":"m","attachments":[{"payload":{"url":"https://x"}}]}}]}]}`,
	} {
		got, err := m.ParseWebhook([]byte(body))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: got %+v, %v; want no messages and no error", name, got, err)
		}
	}
	for _, body := range []string{``, `[]`, `"x"`, `5`, `{`} {
		if _, err := m.ParseWebhook([]byte(body)); !errors.Is(err, gateway.ErrBadWebhook) {
			t.Errorf("ParseWebhook(%q) error = %v, want ErrBadWebhook", body, err)
		}
	}
	// One bad event does not cost the good ones around it.
	mixed := `{"object":"page","entry":[7,{"id":"1","messaging":[5,{"sender":{"id":"2"},"message":{"mid":"m1","text":"a"}},{"sender":{"id":"2"},"message":{"mid":"m2","text":9}},{"sender":{"id":"3"},"message":{"mid":"m3","text":"c"}}]}]}`
	got, err := m.ParseWebhook([]byte(mixed))
	if err != nil || len(got) != 2 || got[0].MessageID != "m1" || got[1].MessageID != "m3" {
		t.Errorf("mixed batch = %+v, %v; want m1 and m3", got, err)
	}
}

func sendTo(t *testing.T, g *graphFake, ref, text string) error {
	t.Helper()
	return newMessenger(t, g.srv.URL).Send(context.Background(), tokenA, ref, text)
}

func TestSendRequestShape(t *testing.T) {
	g := newGraphFake(t)
	if err := sendTo(t, g, "psid:7000000000000001", "Your order is confirmed ✓"); err != nil {
		t.Fatal(err)
	}
	reqs := g.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	r := reqs[0]
	wantBody := `{"recipient":{"id":"7000000000000001"},"messaging_type":"RESPONSE","message":{"text":"Your order is confirmed ✓"}}`
	if r.Method != http.MethodPost || r.Path != "/v99.0/me/messages" || r.RawQuery != "access_token="+tokenA || r.ContentType != "application/json" || string(r.Body) != wantBody {
		t.Errorf("request = %+v\nwant POST /v99.0/me/messages?access_token=... %s", r, wantBody)
	}
}

func TestSendClassifiesResponses(t *testing.T) {
	for _, tc := range []struct {
		status    int
		body      string
		permanent bool
	}{
		{429, ``, false},
		{500, ``, false},
		{502, `bad gateway`, false},
		{503, `{"error":{"code":2}}`, false},
		{408, ``, false},
		{400, `{"error":{"message":"rate","code":4}}`, false},
		{400, `{"error":{"message":"x","code":17}}`, false},
		{400, `{"error":{"message":"x","code":32}}`, false},
		{400, `{"error":{"message":"x","code":613}}`, false},
		{400, `{"error":{"message":"x","code":1}}`, false},
		{400, `{"error":{"message":"x","code":341}}`, false},
		{400, `{"error":{"message":"x","code":80001}}`, false},
		{403, `{"error":{"message":"x","code":80006}}`, false},
		{400, `{"error":{"code":10,"error_subcode":2534022}}`, true},
		{400, `{"error":{"code":2,"error_subcode":2534022}}`, true},
		{403, `{"error":{"code":10,"error_subcode":2018065}}`, true},
		{403, `{"error":{"code":10,"error_subcode":2018108}}`, true},
		{400, `{"error":{"code":100,"error_subcode":2018001}}`, true},
		{400, `{"error":{"code":190,"error_subcode":460}}`, true},
		{400, `{"error":{"code":551}}`, true},
		{400, `{"error":{"message":"x","code":0,"is_transient":true}}`, false},
		{302, ``, false},
		{400, ``, true},
		{400, `{"error":{"code":100}}`, true},
		{403, ``, true},
		{401, `{"error":{"code":190}}`, true},
		{404, ``, true},
		{400, `{"error":{"code":190}}`, true},
		{400, `{"error":{"code":10}}`, true},
		{400, `{"error":{"code":10,"error_subcode":2018278,"message":"outside the allowed window"}}`, true},
		{403, `{"error":{"code":200}}`, true},
		{403, `{"error":{"code":230}}`, true},
		{400, `{"error":{"code":299}}`, true},
		{400, `{"error":{"code":300}}`, true}, // a bare 400 stays permanent
	} {
		g := newGraphFake(t)
		g.respond(tc.status, tc.body)
		err := sendTo(t, g, "psid:1", "hi")
		var se *gateway.SendError
		if !errors.As(err, &se) {
			t.Errorf("%d %s: err = %v, want a *SendError", tc.status, tc.body, err)
			continue
		}
		if se.Permanent != tc.permanent || gateway.IsPermanentSend(err) != tc.permanent || se.Status != tc.status {
			t.Errorf("%d %s: permanent=%v status=%d, want permanent=%v", tc.status, tc.body, se.Permanent, se.Status, tc.permanent)
		}
	}

	// The error carries the Graph code and sub-code for the operator.
	g := newGraphFake(t)
	g.respond(400, `{"error":{"message":"(#10) outside","code":10,"error_subcode":2018278}}`)
	var se *gateway.SendError
	if err := sendTo(t, g, "psid:1", "hi"); !errors.As(err, &se) || se.Code != 10 || se.Subcode != 2018278 || !strings.Contains(err.Error(), "2018278") {
		t.Errorf("err = %v, want code 10 subcode 2018278 visible", err)
	}
	// 2xx is success.
	g.respond(200, `{"message_id":"m1"}`)
	if err := sendTo(t, g, "psid:1", "hi"); err != nil {
		t.Errorf("200: %v", err)
	}
}

// Network failures, timeouts and cancellation are transient, and the error never
// shows the request URL, so the token cannot leak through it.
func TestSendNetworkFailureIsTransientAndSecretFree(t *testing.T) {
	g := newGraphFake(t)
	m := newMessenger(t, g.srv.URL)
	g.srv.Close()
	err := m.Send(context.Background(), tokenA, "psid:1", "a secret message")
	if err == nil || gateway.IsPermanentSend(err) {
		t.Fatalf("err = %v, want a transient error", err)
	}
	if se := new(gateway.SendError); !errors.As(err, &se) || se.Permanent || se.Status != 0 {
		t.Errorf("err = %#v", err)
	}
	for _, leak := range []string{tokenA, "access_token", "a secret message"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error text %q leaks %q", err, leak)
		}
	}

	// A hung server: the client gives up (context deadline) with a transient error.
	hang := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	defer slow.Close()
	defer close(hang)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = newMessenger(t, slow.URL).Send(ctx, tokenA, "psid:1", "hi")
	if err == nil || gateway.IsPermanentSend(err) || strings.Contains(err.Error(), tokenA) {
		t.Errorf("timeout: err = %v, want a transient, secret-free error", err)
	}
}

// The request URL carries the token, so redirects are never followed.
func TestSendDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal?"+r.URL.RawQuery, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	err := newMessenger(t, redirector.URL).Send(context.Background(), tokenA, "psid:1", "hi")
	if err == nil {
		t.Fatal("a redirect was treated as success")
	}
	if hits.Load() != 0 {
		t.Fatal("the redirect was followed: the token was sent to another host")
	}
}

func TestSendRefusesBadInputsWithoutARequest(t *testing.T) {
	g := newGraphFake(t)
	m := newMessenger(t, g.srv.URL)
	for name, tc := range map[string]struct{ token, ref, text string }{
		"not a psid ref": {tokenA, "customer-1", "hi"},
		"empty psid":     {tokenA, "psid:", "hi"},
		"empty text":     {tokenA, "psid:1", ""},
		"no token":       {"", "psid:1", "hi"},
	} {
		if err := m.Send(context.Background(), tc.token, tc.ref, tc.text); !gateway.IsPermanentSend(err) {
			t.Errorf("%s: err = %v, want permanent", name, err)
		}
	}
	if n := len(g.requests()); n != 0 {
		t.Errorf("%d requests for invalid input", n)
	}
}

func TestNewMessengerValidatesConfig(t *testing.T) {
	for _, base := range []string{"ftp://x", "graph.facebook.com", "http://", "https://x?token=1"} {
		if _, err := gateway.NewMessenger(gateway.MessengerConfig{BaseURL: base}); err == nil {
			t.Errorf("base %q accepted", base)
		}
	}
	if _, err := gateway.NewMessenger(gateway.MessengerConfig{Version: "v1/../x"}); err == nil {
		t.Error("version with a slash accepted")
	}
	// Defaults: Meta's endpoint and version.
	if _, err := gateway.NewMessenger(gateway.MessengerConfig{}); err != nil {
		t.Errorf("defaults rejected: %v", err)
	}
}

// The sink line's sent_at is the time the limiter granted the slot, not a later
// clock read (#27): a clock that moves on every read tells them apart.
type steppingClock struct {
	t time.Time
	n atomic.Int64
}

func (c *steppingClock) Now() time.Time { return c.t.Add(time.Duration(c.n.Add(1)) * time.Hour) }

func TestSinkSentAtIsTheLimiterGrantTime(t *testing.T) {
	e := newEnv(t, storetest.Owners()[0])
	enqueueOut(t, e, tenantA, chanA, 1)
	lim := &steppingClock{t: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	later := &steppingClock{t: time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)}
	sink := &syncBuffer{}
	out := gateway.NewOutbound(sink, gateway.NewRateLimiter(3, lim), later)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "gw-test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := c.RunOnce(e.ctx, gateway.KindMessageOut, out.Handle); err != nil || n != 1 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	recs := sink.records(t)
	if len(recs) != 1 {
		t.Fatalf("%d sink lines", len(recs))
	}
	// The limiter read its clock once, for the grant (reading 1).
	if want := lim.t.Add(time.Hour); !recs[0].SentAt.Equal(want) {
		t.Errorf("sent_at = %s, want the grant time %s", recs[0].SentAt, want)
	}
	if recs[0].Text != "reply 0" || recs[0].ChannelAccountID != chanA || recs[0].ConversationRef != "psid:c" || recs[0].EventID == uuid.Nil {
		t.Errorf("sink record changed shape: %+v", recs[0])
	}
}

// U+0000 is removed from text and media urls, nothing else is touched; a
// message whose ids carry one is skipped (an id cannot be repaired).
func TestParseWebhookStripsNUL(t *testing.T) {
	m := newMessenger(t, "http://unused.invalid")
	body := `{"object":"page","entry":[{"id":"1","messaging":[
		{"sender":{"id":"2"},"message":{"mid":"m1","text":"a\u0000b ✓ \u0001 \u00e9\u0000"}},
		{"sender":{"id":"2"},"message":{"mid":"m2","text":"\u0000","attachments":[{"payload":{"url":"https://x/\u0000y"}}]}},
		{"sender":{"id":"2"},"message":{"mid":"m3","text":"\u0000"}},
		{"sender":{"id":"2"},"message":{"mid":"m\u00004","text":"x"}},
		{"sender":{"id":"2\u0000"},"message":{"mid":"m5","text":"x"}}]},
		{"id":"1\u0000","messaging":[{"sender":{"id":"2"},"message":{"mid":"m6","text":"x"}}]}]}`
	got, err := m.ParseWebhook([]byte(body))
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v; want m1 and m2 only", got, err)
	}
	if got[0].MessageID != "m1" || got[0].Text != "ab ✓ \x01 é" {
		t.Errorf("m1 = %+v", got[0])
	}
	if got[1].MessageID != "m2" || got[1].Text != "" || got[1].MediaRef == nil || *got[1].MediaRef != "https://x/y" {
		t.Errorf("m2 = %+v", got[1])
	}
}

// With no version configured, sends go to Meta's current default (v26.0 per
// Meta's docs, Oct 2026; the phase B live run confirms it).
func TestSendUsesTheDefaultGraphVersion(t *testing.T) {
	g := newGraphFake(t)
	m, err := gateway.NewMessenger(gateway.MessengerConfig{BaseURL: g.srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Send(context.Background(), tokenA, "psid:1", "hi"); err != nil {
		t.Fatal(err)
	}
	if reqs := g.requests(); len(reqs) != 1 || reqs[0].Path != "/v26.0/me/messages" {
		t.Fatalf("requests = %+v, want one to /v26.0/me/messages", reqs)
	}
	if gateway.DefaultGraphVersion != "v26.0" || gateway.DefaultGraphBase != "https://graph.facebook.com" {
		t.Errorf("defaults = %s %s", gateway.DefaultGraphBase, gateway.DefaultGraphVersion)
	}
}
