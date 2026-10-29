// T17 console acceptance (BUILD-PLAN §8 T17): session auth, CSRF, tenant
// isolation on pages + API, escaping, cookie flags, and the full-path
// integration test (gateway + core consumer + console in-process, fake
// scripted provider): a message sent from the inbox goes through the signed
// webhook and the agent's reply comes back on the page.
package console_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	fake "github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers/fake"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/console"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	o "github.com/wari-sul/orphis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// inboxSecret is the shared HMAC secret for the gateway and the console in
// these tests (the seed's mock accounts reference env:HMAC_MOCK_SECRET, and
// the gateway lookup below answers it with this value).
const inboxSecret = "t17-test-mock-secret-0123456789abcdef"

// ienv is the full-path harness: postgres + redis + gateway + consumer +
// console, all in-process.
type ienv struct {
	ctx      context.Context
	pool     *pgxpool.Pool
	srv      *console.Server
	base     string
	consumer *queue.Consumer
	handler  *o.Handler
	rdb      *redis.Client
}

func redisForInbox(t *testing.T) *redis.Client {
	t.Helper()
	target := "redis://localhost:6379"
	if u := os.Getenv("REDIS_URL"); u != "" {
		target = u
	}
	opts, err := redis.ParseURL(target)
	if err != nil {
		t.Fatalf("parse REDIS_URL %q: %v", target, err)
	}
	c := redis.NewClient(opts)
	t.Cleanup(func() { c.Close() })
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(pingCtx).Err(); err != nil {
		t.Fatalf("inbox test: cannot reach Redis at %s (run `make up`): %v", target, err)
	}
	return c
}

// newIEnv seeds a throwaway DB, wires a gateway (signed with inboxSecret),
// a core consumer with the scripted fake provider, and the console pointed
// at that gateway. steps are the scripted provider's turn script.
func newIEnv(t *testing.T, owner storetest.Owner, steps []fake.Step, secureCookies bool) (*ienv, *httptest.Server, *httptest.Server) {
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
		t.Fatalf("seed as %s: %v", d.OwnerUser, err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	log := slog.New(slog.DiscardHandler)

	gw := gateway.NewInbound(pool, func(ref string) ([]byte, error) { return []byte(inboxSecret), nil }, obs.NewRegistry(), log)
	gwServer := httptest.NewServer(gw.MockHandler())
	t.Cleanup(gwServer.Close)

	rdb := redisForInbox(t)
	deb := o.NewDebouncer(rdb, 10*time.Millisecond, nil)
	h := o.NewHandler(deb, log, nil)
	h.Pool = pool
	h.TurnRunner = &agent.Runner{
		Provider:     fake.NewScripted(steps),
		Tools:        tools.VisibleTools(),
		MaxSteps:     agent.DefaultMaxSteps,
		ProviderName: "fake",
		Model:        "fake-scripted",
	}
	consumer, err := queue.NewConsumer(pool, queue.Config{Worker: "t17-inbox-test", BatchSize: 1, Logger: log})
	if err != nil {
		t.Fatal(err)
	}

	srv := console.New(pool, adminToken, log, secureCookies)
	srv.GatewayURL = gwServer.URL
	srv.MockSecret = []byte(inboxSecret)
	mux, err := srv.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	consoleServer := httptest.NewServer(mux)
	t.Cleanup(consoleServer.Close)

	return &ienv{ctx: ctx, pool: pool, srv: srv, base: consoleServer.URL, consumer: consumer, handler: h, rdb: rdb}, consoleServer, gwServer
}

// jarClient returns a cookie-jar client for the server (a browser stand-in).
func jarClient(srv *httptest.Server, followRedirect bool) *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		panic(err)
	}
	c := srv.Client()
	c.Jar = jar
	if !followRedirect {
		c.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

// rawDo issues one request with explicit headers and no redirect following.
func rawDo(t *testing.T, client *http.Client, method, url, contentType string, headers map[string]string, body io.Reader) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(raw)
}

// jsonLogin logs in over JSON and returns the raw session cookie value.
func jsonLogin(t *testing.T, client *http.Client, base, token string) string {
	t.Helper()
	status, hdr, body := rawDo(t, client, "POST", base+"/login", "application/json", nil,
		strings.NewReader(`{"token":`+quoteJSON(token)+`}`))
	if status != http.StatusOK {
		t.Fatalf("POST /login: status %d, want 200 (body %s)", status, body)
	}
	for _, c := range hdr["Set-Cookie"] {
		if strings.HasPrefix(c, console.SessionCookie+"=") {
			return strings.SplitN(strings.TrimPrefix(c, console.SessionCookie+"="), ";", 2)[0]
		}
	}
	t.Fatalf("POST /login: no %s cookie in %v", console.SessionCookie, hdr["Set-Cookie"])
	return ""
}

func quoteJSON(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// csrfHeaders are the headers a cookie-authenticated HTMX request carries.
func csrfHeaders(base string) map[string]string {
	return map[string]string{"HX-Request": "true", "Origin": base}
}

// cookieAuth drains one message.in round for tenant (bounded, or the test
// fails rather than hang).
func drainInbox(t *testing.T, e *ienv, tenant uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		_, err := e.consumer.RunOnce(ctx, events.TypeMessageIn, e.handler.HandleMessageIn)
		cancel()
		if err != nil {
			t.Fatalf("drain RunOnce: %v", err)
		}
		var pending int
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer tx.Rollback(e.ctx)
			if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRow(e.ctx,
				`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2 AND status <> 'done'`,
				tenant, events.TypeMessageIn).Scan(&pending); err != nil {
				t.Fatal(err)
			}
		}()
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("drain: %d message.in jobs did not finish", pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// jobCount counts a tenant's jobs of kind (proves the gateway enqueue).
func jobCount(t *testing.T, e *ienv, tenant uuid.UUID, kind string) int {
	t.Helper()
	var n int
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(e.ctx, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2`, tenant, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pollPage GETs path until body contains want (bounded).
func pollPage(t *testing.T, client *http.Client, path, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := client.Get(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), want) {
			return string(raw)
		}
		if time.Now().After(deadline) {
			t.Fatalf("poll %s: %q never appeared (last status %d, %d bytes)", path, want, resp.StatusCode, len(raw))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Every page and API needs the token or a live session: unauthenticated
// page GETs redirect to /login, API calls without auth are 401, and an
// expired session is refused on both.
func TestInboxAuth(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		plain := e.client
		plain.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

		// Unauthenticated page GET → redirect to /login.
		status, hdr, _ := rawDo(t, plain, "GET", e.base+"/", "", nil, nil)
		if status != http.StatusFound && status != http.StatusSeeOther {
			t.Fatalf("GET / unauthenticated: status %d, want redirect", status)
		}
		if loc := hdr.Get("Location"); loc != "/login" {
			t.Fatalf("GET / unauthenticated: Location %q, want /login", loc)
		}

		// API without auth → 401.
		status, _, _ = rawDo(t, plain, "GET", e.base+"/api/tenants", "", nil, nil)
		wantStatus(t, status, http.StatusUnauthorized, "GET", "/api/tenants", nil)

		// A live session opens the page (expiry itself is proven in
		// TestInboxSessionLifecycle, which can reach the session store).
		logged := jarClientFor(e.base, plain)
		_ = jsonLogin(t, logged, e.base, adminToken)
		status, _, _ = rawDo(t, logged, "GET", e.base+"/", "", nil, nil)
		if status != http.StatusOK {
			t.Fatalf("GET / with live session: status %d, want 200", status)
		}
	})
}

// jarClientFor builds a jar client sharing nothing with e.client.
func jarClientFor(base string, _ *http.Client) *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		panic(err)
	}
	return &http.Client{Jar: jar}
}

// Session expiry, cookie flags and the login shapes, over a tuned server.
func TestInboxSessionLifecycle(t *testing.T) {
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, consoleServer, _ := newIEnv(t, owner, nil, false)

			plain := consoleServer.Client()
			plain.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

			// GET /login renders the token form without auth.
			status, _, body := rawDo(t, plain, "GET", e.base+"/login", "", nil, nil)
			wantStatus(t, status, http.StatusOK, "GET", "/login", nil)
			if !strings.Contains(body, "name=\"token\"") {
				t.Fatalf("GET /login does not render the token form")
			}
			// Wrong token re-renders with an error (form) or 401 (JSON).
			status, _, body = rawDo(t, plain, "POST", e.base+"/login", "application/x-www-form-urlencoded", nil,
				strings.NewReader(url.Values{"token": {"wrong-token-wrong-token-wrong-token!"}}.Encode()))
			wantStatus(t, status, http.StatusUnauthorized, "POST", "/login", nil)
			if !strings.Contains(body, "Wrong token") {
				t.Fatalf("POST /login with a wrong token does not re-render the form: %.200s", body)
			}

			// JSON login sets the cookie with HttpOnly + SameSite=Strict
			// (no Secure without CONSOLE_COOKIE_SECURE).
			noredir := consoleServer.Client()
			noredir.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
			status, hdr, _ := rawDo(t, noredir, "POST", e.base+"/login", "application/json", nil,
				strings.NewReader(`{"token":`+quoteJSON(adminToken)+`}`))
			wantStatus(t, status, http.StatusOK, "POST", "/login JSON", nil)
			setCookie := strings.Join(hdr["Set-Cookie"], "; ")
			for _, want := range []string{"HttpOnly", "SameSite=Strict", console.SessionCookie + "="} {
				if !strings.Contains(setCookie, want) {
					t.Fatalf("Set-Cookie %q missing %q", setCookie, want)
				}
			}
			if strings.Contains(setCookie, "Secure") {
				t.Fatalf("Set-Cookie %q carries Secure without SecureCookies", setCookie)
			}
			sid := ""
			for _, c := range hdr["Set-Cookie"] {
				if strings.HasPrefix(c, console.SessionCookie+"=") {
					sid = strings.SplitN(strings.TrimPrefix(c, console.SessionCookie+"="), ";", 2)[0]
				}
			}
			if sid == "" {
				t.Fatal("no session cookie issued")
			}

			// An expired session is refused: pages redirect, APIs 401.
			if !e.srv.Sessions.SetExpiry(sid, time.Now().Add(-time.Minute)) {
				t.Fatal("SetExpiry did not find the live session")
			}
			jar := jarClient(consoleServer, false)
			u, _ := url.Parse(e.base)
			jar.Jar.SetCookies(u, []*http.Cookie{{Name: console.SessionCookie, Value: sid, Path: "/"}})
			status, hdr, _ = rawDo(t, jar, "GET", e.base+"/", "", nil, nil)
			if status != http.StatusFound && status != http.StatusSeeOther {
				t.Fatalf("GET / with an expired session: status %d, want redirect to /login", status)
			}
			if loc := hdr.Get("Location"); loc != "/login" {
				t.Fatalf("expired session redirect Location %q, want /login", loc)
			}
			status, _, _ = rawDo(t, jar, "GET", e.base+"/api/tenants", "", nil, nil)
			wantStatus(t, status, http.StatusUnauthorized, "GET", "expired session API", nil)

			// Unknown sessions are refused too.
			jar2 := jarClient(consoleServer, false)
			jar2.Jar.SetCookies(u, []*http.Cookie{{Name: console.SessionCookie, Value: "no-such-session", Path: "/"}})
			status, _, _ = rawDo(t, jar2, "GET", e.base+"/api/tenants", "", nil, nil)
			wantStatus(t, status, http.StatusUnauthorized, "GET", "unknown session API", nil)
		})
	}
}

// SecureCookies adds the Secure flag (behind the TLS proxy).
func TestInboxSecureCookieFlag(t *testing.T) {
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, consoleServer, _ := newIEnv(t, owner, nil, true)
			plain := consoleServer.Client()
			plain.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
			status, hdr, _ := rawDo(t, plain, "POST", e.base+"/login", "application/json", nil,
				strings.NewReader(`{"token":`+quoteJSON(adminToken)+`}`))
			wantStatus(t, status, http.StatusOK, "POST", "/login JSON", nil)
			setCookie := strings.Join(hdr["Set-Cookie"], "; ")
			if !strings.Contains(setCookie, "Secure") {
				t.Fatalf("Set-Cookie %q missing Secure with SecureCookies", setCookie)
			}
		})
	}
}

// State-changing requests authenticated by cookie need HX-Request + a
// same-origin Origin; header-authenticated ones skip CSRF.
func TestInboxCSRF(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		body := map[string]any{"expected_version": 1, "config": map[string]any{}}
		path := "/api/tenants/" + tenantA.String() + "/config"

		// Log in for a cookie (form login follows the 303 to / with the
		// jar; the cookie lands in it).
		jar := jarClientFor(e.base, e.client)
		jar.CheckRedirect = nil // follow, like a browser
		status, hdr, _ := rawDo(t, jar, "POST", e.base+"/login", "application/json", nil,
			strings.NewReader(`{"token":`+quoteJSON(adminToken)+`}`))
		_ = hdr
		if status != http.StatusOK {
			t.Fatalf("login: status %d, want 200", status)
		}

		// Cookie without HX-Request → 403.
		raw, _ := json.Marshal(body)
		status, _, _ = rawDo(t, jar, "PUT", e.base+path, "application/json",
			map[string]string{"Origin": e.base}, strings.NewReader(string(raw)))
		wantStatus(t, status, http.StatusForbidden, "PUT", "cookie without HX-Request", nil)

		// Cookie with HX-Request but a foreign Origin → 403.
		status, _, _ = rawDo(t, jar, "PUT", e.base+path, "application/json",
			map[string]string{"HX-Request": "true", "Origin": "https://evil.example"}, strings.NewReader(string(raw)))
		wantStatus(t, status, http.StatusForbidden, "PUT", "cookie with foreign Origin", nil)

		// Cookie with both → past the guard (422: the empty document, not
		// a 403 — auth and CSRF both passed).
		status, _, _ = rawDo(t, jar, "PUT", e.base+path, "application/json",
			csrfHeaders(e.base), strings.NewReader(string(raw)))
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			t.Fatalf("PUT with cookie + CSRF headers: status %d, want past the guard", status)
		}

		// The same request with the bearer header and no CSRF headers
		// passes the guard (422 on the empty document — never 403).
		bearer := map[string]string{"Authorization": "Bearer " + adminToken}
		status, _, _ = rawDo(t, jar, "PUT", e.base+path, "application/json", bearer, strings.NewReader(string(raw)))
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			t.Fatalf("PUT with bearer and no CSRF headers: status %d, want past the guard", status)
		}
	})
}

// The full path: login → pick tenant → new test customer → send "panjabi"
// → the signed webhook is accepted (gateway 200) → the core consumer turns
// → the reply is listed on the conversation page. The debug pane returns
// the turn's tool calls, and tenant B's paths 404 for tenant A's ids.
func TestInboxFullPath(t *testing.T) {
	steps := []fake.Step{
		{Tool: "catalog_lookup", Args: map[string]any{"query_type": "text", "text": "panjabi"}},
		{Reply: "Assalamu Alaikum! We have the Flash Sale Panjabi in blue."},
		{Reply: "Noted — a teammate will confirm the details shortly."},
	}
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, _, _ := newIEnv(t, owner, steps, false)
			client := jarClientFor(e.base, nil)
			if _, _, body := rawDo(t, client, "GET", e.base+"/login", "", nil, nil); !strings.Contains(body, "name=\"token\"") {
				t.Fatal("login page does not render the token form")
			}
			jsonLogin(t, client, e.base, adminToken)

			// Pick a tenant.
			_, _, picker := rawDo(t, client, "GET", e.base+"/", "", nil, nil)
			if !strings.Contains(picker, "Dhaka Threads") || !strings.Contains(picker, tenantA.String()) {
				t.Fatalf("tenant picker does not list Dhaka Threads: %.300s", picker)
			}

			// New test customer → HX-Redirect into the conversation view.
			status, hdr, _ := rawDo(t, client, "POST", e.base+"/t/"+tenantA.String()+"/customers", "", csrfHeaders(e.base), nil)
			wantStatus(t, status, http.StatusOK, "POST", "new test customer", nil)
			loc := hdr.Get("HX-Redirect")
			if !strings.HasPrefix(loc, "/t/"+tenantA.String()+"/c/") {
				t.Fatalf("new test customer HX-Redirect %q, want the conversation view", loc)
			}
			convID := strings.TrimPrefix(loc, "/t/"+tenantA.String()+"/c/")
			if _, err := uuid.Parse(convID); err != nil {
				t.Fatalf("HX-Redirect conversation %q is not a uuid", convID)
			}
			convPath := "/t/" + tenantA.String() + "/c/" + convID

			// The conversation view shows the test customer.
			_, _, convPage := rawDo(t, client, "GET", e.base+convPath, "", nil, nil)
			if !strings.Contains(convPage, "test-") {
				t.Fatalf("conversation view does not name the test customer: %.300s", convPage)
			}

			// Send "panjabi" from the inbox: the console signs for the
			// tenant's mock account and the gateway accepts (else 502).
			status, _, sendBody := rawDo(t, client, "POST", e.base+convPath+"/send", "application/x-www-form-urlencoded",
				csrfHeaders(e.base), strings.NewReader(url.Values{"text": {"panjabi"}}.Encode()))
			wantStatus(t, status, http.StatusOK, "POST", "send", sendBody)
			if n := jobCount(t, e, tenantA, events.TypeMessageIn); n < 1 {
				t.Fatalf("no message.in job exists — the message did not arrive via the gateway")
			}

			// The core consumer turns; the agent's reply lands on the page.
			drainInbox(t, e, tenantA)
			page := pollPage(t, client, e.base+convPath, "Flash Sale Panjabi")
			if !strings.Contains(page, "Flash Sale Panjabi") {
				t.Fatalf("agent reply missing from the conversation page: %.300s", page)
			}

			// The debug pane returns the turn's tool calls.
			_, _, debug := rawDo(t, client, "GET", e.base+convPath+"/debug", "", nil, nil)
			if !strings.Contains(debug, "catalog_lookup") {
				t.Fatalf("debug pane does not show the turn's tool calls: %.500s", debug)
			}
			if !strings.Contains(debug, "Config version") {
				t.Fatalf("debug pane does not show the config version: %.500s", debug)
			}

			// Tenant B's paths 404 for tenant A's conversation.
			status, _, _ = rawDo(t, client, "GET", e.base+"/t/"+tenantB.String()+"/c/"+convID, "", nil, nil)
			wantStatus(t, status, http.StatusNotFound, "GET", "tenant B path for tenant A conversation", nil)
			status, _, _ = rawDo(t, client, "POST", e.base+"/t/"+tenantB.String()+"/c/"+convID+"/send",
				"application/x-www-form-urlencoded", csrfHeaders(e.base),
				strings.NewReader(url.Values{"text": {"hello"}}.Encode()))
			wantStatus(t, status, http.StatusNotFound, "POST", "tenant B send for tenant A conversation", nil)

			// A cookie save signs its own name (created_by), unlike bearer.
			status, _, getRaw := rawDo(t, client, "GET", e.base+"/api/tenants/"+tenantA.String()+"/config", "", nil, nil)
			wantStatus(t, status, http.StatusOK, "GET", "config for save", nil)
			var getDoc struct {
				Version int             `json:"version"`
				Config  json.RawMessage `json:"config"`
			}
			if err := json.Unmarshal([]byte(getRaw), &getDoc); err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(getDoc.Config, &cfg); err != nil {
				t.Fatal(err)
			}
			cfg["agent"].(map[string]any)["name"] = "Inbox Agent"
			raw, _ := json.Marshal(map[string]any{"expected_version": getDoc.Version, "config": cfg})
			status, _, putRaw := rawDo(t, client, "PUT", e.base+"/api/tenants/"+tenantA.String()+"/config",
				"application/json", csrfHeaders(e.base), strings.NewReader(string(raw)))
			wantStatus(t, status, http.StatusOK, "PUT", "cookie save", putRaw)
			status, _, versionsRaw := rawDo(t, client, "GET", e.base+"/api/tenants/"+tenantA.String()+"/config/versions", "", nil, nil)
			wantStatus(t, status, http.StatusOK, "GET", "versions", nil)
			if !strings.Contains(versionsRaw, "console-session") {
				t.Fatalf("cookie save did not record console-session: %s", versionsRaw)
			}
		})
	}
}

// Customer text is HTML-escaped: a <script> message renders inert.
func TestInboxEscapesCustomerText(t *testing.T) {
	steps := []fake.Step{{Reply: "Thanks — noted."}}
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, _, _ := newIEnv(t, owner, steps, false)
			client := jarClientFor(e.base, nil)
			jsonLogin(t, client, e.base, adminToken)

			status, hdr, _ := rawDo(t, client, "POST", e.base+"/t/"+tenantA.String()+"/customers", "", csrfHeaders(e.base), nil)
			wantStatus(t, status, http.StatusOK, "POST", "new test customer", nil)
			convPath := strings.Replace(hdr.Get("HX-Redirect"), "/t/"+tenantA.String(), "/t/"+tenantA.String(), 1)

			payload := "<script>alert(1)</script>"
			status, _, _ = rawDo(t, client, "POST", e.base+convPath+"/send", "application/x-www-form-urlencoded",
				csrfHeaders(e.base), strings.NewReader(url.Values{"text": {payload}}.Encode()))
			wantStatus(t, status, http.StatusOK, "POST", "send hostile text", nil)
			drainInbox(t, e, tenantA)
			page := pollPage(t, client, e.base+convPath, "Thanks, noted.")
			if !strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") {
				t.Fatalf("hostile text is not escaped on the page: %.500s", page)
			}
			if strings.Contains(page, payload) {
				t.Fatalf("raw <script> payload reached the page")
			}
		})
	}
}

// The chat pane stays live over SSE: after the reply exists, a fresh stream
// pushes the re-rendered message list.
func TestInboxEventsStream(t *testing.T) {
	steps := []fake.Step{{Reply: "SSE hello from the agent."}}
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, _, _ := newIEnv(t, owner, steps, false)
			client := jarClientFor(e.base, nil)
			sid := jsonLogin(t, client, e.base, adminToken)

			status, hdr, _ := rawDo(t, client, "POST", e.base+"/t/"+tenantA.String()+"/customers", "", csrfHeaders(e.base), nil)
			wantStatus(t, status, http.StatusOK, "POST", "new test customer", nil)
			convPath := hdr.Get("HX-Redirect")

			status, _, _ = rawDo(t, client, "POST", e.base+convPath+"/send", "application/x-www-form-urlencoded",
				csrfHeaders(e.base), strings.NewReader(url.Values{"text": {"hello"}}.Encode()))
			wantStatus(t, status, http.StatusOK, "POST", "send", nil)
			drainInbox(t, e, tenantA)
			pollPage(t, client, e.base+convPath, "SSE hello from the agent.")

			req, err := http.NewRequestWithContext(context.Background(), "GET", e.base+convPath+"/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Cookie", console.SessionCookie+"="+sid)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req = req.WithContext(ctx)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET events: status %d, want 200", resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Fatalf("GET events Content-Type %q, want text/event-stream", ct)
			}
			// Read frames until the pushed message list carries the reply
			// (then stop — the server would otherwise stream until the
			// context deadline).
			chunks := make(chan string, 16)
			go func() {
				defer close(chunks)
				buf := make([]byte, 4096)
				for {
					n, err := resp.Body.Read(buf)
					if n > 0 {
						chunks <- string(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}()
			var seen strings.Builder
			matched := false
			timeout := time.After(9 * time.Second)
		loop:
			for !matched {
				select {
				case s, ok := <-chunks:
					if !ok {
						break loop
					}
					seen.WriteString(s)
					if strings.Contains(seen.String(), "event: message") &&
						strings.Contains(seen.String(), "SSE hello from the agent.") {
						matched = true
					}
				case <-timeout:
					break loop
				}
			}
			cancel()
			if !matched {
				t.Fatalf("SSE stream did not push the message list: %.500s", seen.String())
			}
		})
	}
}

// Static assets need no auth; the inbox pages reference them.
func TestInboxStatic(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		for _, path := range []string{"/static/htmx.min.js", "/static/ext/sse.js", "/static/tabler.min.css", "/static/tabler.min.js"} {
			status, hdr, body := rawDo(t, e.client, "GET", e.base+path, "", nil, nil)
			wantStatus(t, status, http.StatusOK, "GET", path, nil)
			if len(body) == 0 {
				t.Fatalf("GET %s: empty body", path)
			}
			_ = hdr
		}
		_, _, picker := rawDo(t, e.client, "GET", e.base+"/login", "", nil, nil)
		for _, ref := range []string{"/static/tabler.min.css", "/static/htmx.min.js", "/static/ext/sse.js", "/static/tabler.min.js"} {
			if !strings.Contains(picker, ref) {
				t.Fatalf("login page does not reference %s", ref)
			}
		}
	})
}

// Unknown tenants and foreign conversations are 404 pages that leak nothing.
func TestInboxUnknownTenant(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		jar := jarClientFor(e.base, e.client)
		jsonLogin(t, jar, e.base, adminToken)

		unknown := uuid.NewString()
		status, _, body := rawDo(t, jar, "GET", e.base+"/t/"+unknown, "", nil, nil)
		wantStatus(t, status, http.StatusNotFound, "GET", "unknown tenant inbox", nil)
		if strings.Contains(body, tenantA.String()) {
			t.Fatalf("unknown-tenant page leaks tenant ids: %.200s", body)
		}
		status, _, _ = rawDo(t, jar, "GET", e.base+"/t/"+tenantA.String()+"/c/"+uuid.NewString(), "", nil, nil)
		wantStatus(t, status, http.StatusNotFound, "GET", "unknown conversation", nil)
	})
}
