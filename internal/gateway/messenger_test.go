package gateway_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

// Two Messenger Pages, one per seeded tenant (the page ids of the fixtures).
var (
	msgChanA = uuid.MustParse("a0000000-0000-4000-8000-000000000c02")
	msgChanB = uuid.MustParse("b0000000-0000-4000-8000-000000000c02")
)

const (
	msgPageA, msgPageB = "1100000000000001", "1100000000000002"
	appSecret          = "test-app-secret"
	verifyToken        = "test-verify-token"
	tokenA, tokenB     = "PAGE-TOKEN-A-SECRET", "PAGE-TOKEN-B-SECRET"
)

var appSecretBytes = []byte(appSecret)

func pageTokens(ref string) ([]byte, error) {
	switch ref {
	case "env:MESSENGER_PAGE_TOKEN_A":
		return []byte(tokenA), nil
	case "env:MESSENGER_PAGE_TOKEN_B":
		return []byte(tokenB), nil
	}
	return nil, fmt.Errorf("unknown ref %q", ref)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/messenger/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// graphFake is a recording stand-in for the Graph API.
type graphFake struct {
	srv *httptest.Server

	mu     sync.Mutex
	reqs   []graphReq
	status int
	body   string
}

type graphReq struct {
	Method, Path, RawQuery, ContentType string
	Body                                []byte
}

func newGraphFake(t *testing.T) *graphFake {
	t.Helper()
	g := &graphFake{status: http.StatusOK, body: `{"recipient_id":"c","message_id":"m_out_1"}`}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.reqs = append(g.reqs, graphReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), b})
		status, body := g.status, g.body
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *graphFake) respond(status int, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status, g.body = status, body
}

func (g *graphFake) requests() []graphReq {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]graphReq(nil), g.reqs...)
}

func newMessenger(t *testing.T, graphBase string) *gateway.Messenger {
	t.Helper()
	m, err := gateway.NewMessenger(gateway.MessengerConfig{VerifyToken: verifyToken, BaseURL: graphBase, Version: "v99.0"})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type menv struct {
	env
	graph *graphFake
	m     *gateway.Messenger
	logs  *syncBuffer
	log   *slog.Logger // writes to logs (JSON)
	url   string       // /webhooks/messenger on the test server
}

func logText(b *syncBuffer) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// newMenv is newEnv plus a Messenger account per tenant and the Messenger route.
func newMenv(t *testing.T, owner storetest.Owner) menv { return newMenvTraced(t, owner, nil) }

// newMenvTraced is newMenv with a query tracer on the app pool (nil for none).
func newMenvTraced(t *testing.T, owner storetest.Owner, tracer pgx.QueryTracer) menv {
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
	for i := range f.Tenants {
		switch f.Tenants[i].ID {
		case tenantA:
			f.Tenants[i].ChannelAccounts = append(f.Tenants[i].ChannelAccounts, store.FixtureChannel{ID: msgChanA, Channel: "messenger", ExternalID: msgPageA, SecretRef: "env:MESSENGER_PAGE_TOKEN_A"})
		case tenantB:
			f.Tenants[i].ChannelAccounts = append(f.Tenants[i].ChannelAccounts, store.FixtureChannel{ID: msgChanB, Channel: "messenger", ExternalID: msgPageB, SecretRef: "env:MESSENGER_PAGE_TOKEN_B"})
		}
	}
	if err := store.Seed(ctx, conn, f); err != nil {
		t.Fatal(err)
	}
	var pool *pgxpool.Pool
	if tracer == nil {
		pool, err = store.NewPool(ctx, d.OwnerURL)
	} else { // store.NewPool's recipe, plus the tracer
		var cfg *pgxpool.Config
		if cfg, err = pgxpool.ParseConfig(d.OwnerURL); err == nil {
			cfg.ConnConfig.Tracer = tracer
			cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
				_, err := c.Exec(ctx, "SET ROLE "+store.AppRole)
				return err
			}
			pool, err = pgxpool.NewWithConfig(ctx, cfg)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	g := newGraphFake(t)
	m := newMessenger(t, g.srv.URL)
	logs := &syncBuffer{}
	reg := obs.NewRegistry()
	log := slog.New(slog.NewJSONHandler(logs, nil))
	in := gateway.NewInbound(pool, secrets, reg, log)
	h, err := in.Handler(m, appSecretBytes)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/webhooks/mock", in.MockHandler())
	mux.Handle("/webhooks/messenger", h)
	mux.Handle("GET /metrics", reg.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return menv{
		env:   env{ctx: ctx, owner: conn, pool: pool, reg: reg, srv: srv},
		graph: g, m: m, logs: logs, log: log, url: srv.URL + "/webhooks/messenger",
	}
}

func eachMenv(t *testing.T, fn func(t *testing.T, e menv)) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newMenv(t, o)) })
	}
}

// postMsg POSTs b to the Messenger route; sig "" sends no signature header.
func postMsg(t *testing.T, url string, b []byte, sig string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if sig != "" {
		req.Header.Set(gateway.SignatureHeader, sig)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func signed(t *testing.T, e menv, b []byte) int {
	t.Helper()
	code, _ := postMsg(t, e.url, b, gateway.Sign(appSecretBytes, b))
	return code
}

func TestMessengerHandshake(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	get := func(query string) (int, string, string) {
		t.Helper()
		resp, err := http.Get(e.url + "?" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header.Get("Content-Type")
	}
	valid := url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verifyToken}, "hub.challenge": {"1158201444"}}
	for _, tc := range []struct {
		name  string
		query string
		want  int
	}{
		{"valid", valid.Encode(), http.StatusOK},
		{"wrong token", url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {"nope"}, "hub.challenge": {"1"}}.Encode(), http.StatusForbidden},
		{"token is a prefix of the real one", url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verifyToken[:5]}, "hub.challenge": {"1"}}.Encode(), http.StatusForbidden},
		{"wrong mode", url.Values{"hub.mode": {"unsubscribe"}, "hub.verify_token": {verifyToken}, "hub.challenge": {"1"}}.Encode(), http.StatusForbidden},
		{"missing mode", url.Values{"hub.verify_token": {verifyToken}, "hub.challenge": {"1"}}.Encode(), http.StatusForbidden},
		{"missing token", url.Values{"hub.mode": {"subscribe"}, "hub.challenge": {"1"}}.Encode(), http.StatusForbidden},
		{"missing challenge", url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verifyToken}}.Encode(), http.StatusForbidden},
		{"no parameters", "", http.StatusForbidden},
	} {
		code, body, _ := get(tc.query)
		if code != tc.want {
			t.Errorf("%s: GET = %d, want %d", tc.name, code, tc.want)
		}
		if tc.want != http.StatusOK && body != "" {
			t.Errorf("%s: refusal has body %q", tc.name, body)
		}
	}
	code, body, ctype := get(valid.Encode())
	if code != http.StatusOK || body != "1158201444" || !strings.HasPrefix(ctype, "text/plain") {
		t.Errorf("handshake = %d %q (%s), want 200 echoing the challenge as text/plain", code, body, ctype)
	}

	// An empty configured token refuses every handshake, even an empty one.
	m, err := gateway.NewMessenger(gateway.MessengerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.VerifyWebhook(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {""}, "hub.challenge": {"1"}}); err == nil {
		t.Error("an unset verify token accepted an empty one")
	}
}

func TestMessengerRouteMethods(t *testing.T) {
	e := newMenv(t, storetest.Owners()[0])
	req, _ := http.NewRequest(http.MethodPut, e.url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, POST" {
		t.Errorf("PUT = %d Allow %q, want 405 \"GET, POST\"", resp.StatusCode, resp.Header.Get("Allow"))
	}
	// The mock route is unchanged: no handshake, POST only.
	if resp, err := http.Get(e.srv.URL + "/webhooks/mock"); err != nil || resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST" {
		t.Errorf("GET mock = %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}
	big := bytes.Repeat([]byte("x"), 1<<20+1)
	if code, _ := postMsg(t, e.url, big, gateway.Sign(appSecretBytes, big)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize POST = %d, want 413", code)
	}
	// The mock route keeps its own, smaller cap.
	mockBig := bytes.Repeat([]byte("x"), gateway.MaxBodyBytes+1)
	if code := post(t, e.env, mockBig, gateway.Sign(secret, mockBig)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize mock POST = %d, want 413", code)
	}
}

func TestMessengerSignature(t *testing.T) {
	eachMenv(t, func(t *testing.T, e menv) {
		b := fixture(t, "text_message")
		tampered := bytes.Replace(b, []byte("in stock"), []byte("in stack"), 1)
		good := gateway.Sign(appSecretBytes, b)
		bare := strings.TrimPrefix(good, "sha256=")
		var refusals []string
		for _, tc := range []struct {
			name string
			body []byte
			sig  string
		}{
			{"missing", b, ""},
			{"tampered body", tampered, good},
			{"wrong secret", b, gateway.Sign([]byte("other"), b)},
			{"no prefix", b, bare},
			{"sha1 prefix", b, "sha1=" + bare},
			{"uppercase prefix", b, "SHA256=" + bare},
			{"not hex", b, "sha256=zz"},
			{"truncated", b, good[:len(good)-2]},
			{"empty digest", b, "sha256="},
			{"malformed json, bad signature", []byte("{"), gateway.Sign([]byte("other"), []byte("{"))},
		} {
			code, body := postMsg(t, e.url, tc.body, tc.sig)
			if code != http.StatusUnauthorized {
				t.Errorf("%s: POST = %d, want 401", tc.name, code)
			}
			refusals = append(refusals, body)
		}
		for i, body := range refusals {
			if body != refusals[0] {
				t.Errorf("refusal %d body %q differs from the first %q: failures must look alike", i, body, refusals[0])
			}
		}
		if n := len(jobs(t, e.env, tenantA)); n != 0 {
			t.Errorf("rejected requests queued %d jobs", n)
		}
		if code, _ := postMsg(t, e.url, b, good); code != http.StatusOK {
			t.Errorf("valid signature: POST = %d, want 200", code)
		}
		if n := len(jobs(t, e.env, tenantA)); n != 1 {
			t.Errorf("valid request queued %d jobs, want 1", n)
		}
		// Only after the signature is the body parsed: signed garbage is a 400.
		junk := []byte("{")
		if code, _ := postMsg(t, e.url, junk, gateway.Sign(appSecretBytes, junk)); code != http.StatusBadRequest {
			t.Errorf("signed malformed JSON = %d, want 400", code)
		}
	})
}

// failingPool is a pool whose every connection attempt is recorded and refused:
// any query against it fails and shows up in dials.
func failingPool(t *testing.T) (*pgxpool.Pool, *atomic.Int32) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(storetest.DefaultURL)
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	cfg.MinConns = 0
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("the database must not be touched")
	}
	cfg.ConnConfig.ConnectTimeout = time.Second
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, &dials
}

// blockingPool is a pool whose connection attempts hang until their context ends.
func blockingPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(storetest.DefaultURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Nothing unauthenticated reaches the database or the JSON decoder: with a pool
// that fails (and counts) on use, every bad-signature request is refused with no
// connection attempt, whatever its body.
func TestMessengerRefusesBeforeAnyLookup(t *testing.T) {
	pool, dials := failingPool(t)
	in := gateway.NewInbound(pool, secrets, obs.NewRegistry(), quiet)
	h, err := in.Handler(newMessenger(t, "http://unused.invalid"), appSecretBytes)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	known, unknown := fixture(t, "text_message"), fixture(t, "unknown_page")
	for name, tc := range map[string]struct {
		body []byte
		sig  string
	}{
		"unsigned known page":        {known, ""},
		"unsigned unknown page":      {unknown, ""},
		"bad signature, known page":  {known, gateway.Sign([]byte("other"), known)},
		"bad signature, unknown":     {unknown, gateway.Sign([]byte("other"), unknown)},
		"bad signature, malformed":   {[]byte("{"), gateway.Sign([]byte("other"), []byte("{"))},
		"tampered after signing":     {append([]byte(" "), known...), gateway.Sign(appSecretBytes, known)},
		"signature of another body":  {unknown, gateway.Sign(appSecretBytes, known)},
		"digest in the wrong prefix": {known, "sha1=" + strings.TrimPrefix(gateway.Sign(appSecretBytes, known), "sha256=")},
	} {
		code, _ := postMsg(t, srv.URL, tc.body, tc.sig)
		if code != http.StatusUnauthorized {
			t.Errorf("%s: POST = %d, want 401", name, code)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("%d database connection attempts before the signature was verified", n)
	}

	// Control: the instrumentation is live. A correctly signed request does need
	// the database and is refused with 503 (Meta retries it).
	if code, _ := postMsg(t, srv.URL, known, gateway.Sign(appSecretBytes, known)); code != http.StatusServiceUnavailable {
		t.Errorf("signed request with the database down = %d, want 503", code)
	}
	if dials.Load() == 0 {
		t.Error("a signed request never tried the database: the guard above proves nothing")
	}
}

func TestMessengerNeedsAnAppSecret(t *testing.T) {
	in := gateway.NewInbound(nil, secrets, obs.NewRegistry(), quiet)
	if _, err := in.Handler(newMessenger(t, "http://unused.invalid"), nil); err == nil {
		t.Fatal("a Messenger route was built without an app secret")
	}
	if _, err := in.Handler(gateway.MockAdapter{}, nil); err != nil {
		t.Fatalf("the mock route needs no app secret: %v", err)
	}
}

// Unknown Pages are skipped only after the signature: signed, they are ACKed
// (Meta retries any non-200) and the rest of the batch is still queued.
func TestMessengerUnknownPage(t *testing.T) {
	eachMenv(t, func(t *testing.T, e menv) {
		b := fixture(t, "unknown_page")
		if code, _ := postMsg(t, e.url, b, ""); code != http.StatusUnauthorized {
			t.Fatalf("unsigned unknown page = %d, want 401", code)
		}
		if code := signed(t, e, b); code != http.StatusOK {
			t.Fatalf("signed unknown page = %d, want 200", code)
		}
		js := jobs(t, e.env, tenantA)
		if len(js) != 1 || js[0].dedupe != "messenger:"+msgChanA.String()+":msg:m_known_page_1" {
			t.Fatalf("jobs = %+v, want only the known page's message", js)
		}
		// Only unknown: still 200, nothing queued, counted as ignored.
		only := []byte(`{"object":"page","entry":[{"id":"1199999999999999","messaging":[{"sender":{"id":"1"},"message":{"mid":"m","text":"x"}}]}]}`)
		if code := signed(t, e, only); code != http.StatusOK {
			t.Fatalf("batch of unknown pages = %d, want 200", code)
		}
		if got := scrape(t, e); !strings.Contains(got, `gateway_webhooks_total{outcome="ignored"} 1`) {
			t.Fatalf("an authentic batch with nothing to queue is not counted as ignored:\n%s", got)
		}
	})
}

func scrape(t *testing.T, e menv) string {
	t.Helper()
	resp, err := http.Get(e.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
