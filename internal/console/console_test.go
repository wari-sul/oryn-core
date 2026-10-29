package console_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/console"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
)

// adminToken satisfies the start guard but is never the placeholder.
const adminToken = "0123456789abcdef0123456789abcdef"

// env is a console server over a seeded throwaway database.
type env struct {
	ctx    context.Context
	client *http.Client
	base   string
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
		t.Fatalf("seed as %s: %v", d.OwnerUser, err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	handler, err := console.Handler(pool, "127.0.0.1:8082", adminToken, slog.New(slog.DiscardHandler), false, false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return env{ctx: ctx, client: server.Client(), base: server.URL}
}

func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	t.Helper()
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// do issues one API request; body may be nil. The response is decoded as raw
// JSON (object or list — /api/tenants and /config/versions return lists).
func (e env) do(t *testing.T, method, path, token string, body any) (int, any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.base+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && err != io.EOF {
		t.Fatalf("%s %s: response is not JSON: %v", method, path, err)
	}
	return resp.StatusCode, out
}

// asMap narrows a decoded object body for object-level assertions.
func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected a JSON object, got %T (%v)", v, v)
	}
	return m
}

func wantStatus(t *testing.T, got, want int, method, path string, body any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s %s: status %d (body %v), want %d", method, path, got, body, want)
	}
}

// every API route answers 401 without the token and with a wrong one.
func TestAPINeedsToken(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		routes := []struct{ method, path string }{
			{"GET", "/api/tenants"},
			{"GET", "/api/tenants/" + tenantA.String() + "/config"},
			{"PUT", "/api/tenants/" + tenantA.String() + "/config"},
			{"GET", "/api/tenants/" + tenantA.String() + "/config/versions"},
		}
		for _, r := range routes {
			for _, token := range []string{"", "wrong-token-wrong-token-wrong-token!"} {
				status, body := e.do(t, r.method, r.path, token, nil)
				wantStatus(t, status, http.StatusUnauthorized, r.method, r.path, body)
				if m, _ := body.(map[string]any); m["error"] != "unauthorized" {
					t.Errorf("%s %s: error %v, want unauthorized", r.method, r.path, body)
				}
			}
		}
		// The token works: the tenant list answers 200.
		status, body := e.do(t, "GET", "/api/tenants", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "/api/tenants", body)
	})
}

// The tenant picker comes from the SECURITY DEFINER function (ids) with the
// names read under WithTenant.
func TestListTenants(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		status, body := e.do(t, "GET", "/api/tenants", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "/api/tenants", body)
		want := []map[string]any{
			{"id": tenantA.String(), "name": "Dhaka Threads"},
			{"id": tenantB.String(), "name": "Chattogram Gadgets"},
		}
		// Decode through raw JSON once to compare list shape.
		raw, _ := json.Marshal(body)
		var tenants []map[string]any
		if err := json.Unmarshal(raw, &tenants); err != nil {
			t.Fatalf("tenants response %v is not a list: %v", body, err)
		}
		if len(tenants) != 2 {
			t.Fatalf("tenants = %v, want the 2 seeded tenants", tenants)
		}
		for _, wantRow := range want {
			found := false
			for _, row := range tenants {
				if row["id"] == wantRow["id"] && row["name"] == wantRow["name"] {
					found = true
				}
			}
			if !found {
				t.Errorf("tenants missing %v: %v", wantRow, tenants)
			}
		}
	})
}

// TestConfigFlow covers GET → PUT (save) → history: a save bumps exactly one
// history row and the active version; a stale save is 409 with nothing
// written; an invalid document is 422 with the field named.
func TestConfigFlow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// GET the seeded active config.
		status, getRaw := e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/config", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "config", nil)
		get := asMap(t, getRaw)
		if get["version"] != float64(1) {
			t.Fatalf("version %v, want 1", get["version"])
		}
		cfg, ok := get["config"].(map[string]any)
		if !ok {
			t.Fatalf("config missing: %v", get)
		}
		agentFromGet, _ := cfg["agent"].(map[string]any)
		if agentFromGet["name"] != "Rina" {
			t.Fatalf("document is not tenant A's seeded config: %v", agentFromGet)
		}

		// Save a valid modified config at expected_version 1.
		cfgm, _ := json.Marshal(cfg)
		var modified map[string]any
		if err := json.Unmarshal(cfgm, &modified); err != nil {
			t.Fatal(err)
		}
		modAgent, _ := modified["agent"].(map[string]any)
		modAgent["name"] = "Renamed Agent"
		status, putRaw := e.do(t, "PUT", "/api/tenants/"+tenantA.String()+"/config", adminToken, map[string]any{
			"expected_version": 1,
			"config":           modified,
		})
		wantStatus(t, status, http.StatusOK, "PUT", "config", putRaw)
		put := asMap(t, putRaw)
		if put["version"] != float64(2) {
			t.Fatalf("PUT version %v, want 2", put["version"])
		}

		// The active GET now shows the save; history has 2 rows.
		status, getRaw = e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/config", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "config", nil)
		get = asMap(t, getRaw)
		if get["version"] != float64(2) {
			t.Fatalf("version after save %v, want 2", get["version"])
		}
		status, versions := e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/config/versions", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "versions", nil)
		raw, _ := json.Marshal(versions)
		var history []map[string]any
		if err := json.Unmarshal(raw, &history); err != nil {
			t.Fatalf("history is not a list: %v", err)
		}
		if len(history) != 2 {
			t.Fatalf("history rows = %d, want exactly one per save + the seed row", len(history))
		}
		if history[0]["version"] != float64(2) {
			t.Errorf("history newest-first: %v", history)
		}
		if createdBy, _ := history[0]["created_by"].(string); createdBy != "admin-api" {
			t.Errorf("created_by %q, want admin-api", createdBy)
		}

		// A stale save (an edit against version 1 now that 2 is active) is a
		// 409 and writes nothing.
		status, stale := e.do(t, "PUT", "/api/tenants/"+tenantA.String()+"/config", adminToken, map[string]any{
			"expected_version": 1,
			"config":           modified,
		})
		wantStatus(t, status, http.StatusConflict, "PUT", "stale config", stale)
		status, versions = e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/config/versions", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "versions-after-conflict", nil)
		raw, _ = json.Marshal(versions)
		history = nil
		_ = json.Unmarshal(raw, &history)
		if n := len(history); n != 2 {
			t.Fatalf("history rows after conflict = %d, want 2 (nothing written): %v", n, versions)
		}

		// An invalid config is 422 with the offending field named.
		bad := map[string]any{
			"expected_version": 2,
			"config": map[string]any{
				"schema":   1,
				"agent":    map[string]any{"disclosure": "", "tone": "friendly", "emoji": "none", "language": "auto"},
				"commerce": map[string]any{"payment_methods": []any{map[string]any{"method": "cod", "prepay": "none"}}, "required_fields": []any{"phone", "address"}, "delivery_charge": map[string]any{"flat": 60}},
			},
		}
		status, invalidRaw := e.do(t, "PUT", "/api/tenants/"+tenantA.String()+"/config", adminToken, bad)
		wantStatus(t, status, http.StatusUnprocessableEntity, "PUT", "invalid config", invalidRaw)
		invalid := asMap(t, invalidRaw)
		wantField := "agent.disclosure"
		errs, _ := invalid["errors"].([]any)
		found := false
		for _, raw := range errs {
			if e, _ := raw.(map[string]any); e["field"] == wantField {
				found = true
			}
		}
		if !found {
			t.Fatalf("422 errors do not name %s: %v", wantField, invalid)
		}

		// An unknown field is rejected too.
		bad["config"].(map[string]any)["bogus"] = 1
		status, unknown := e.do(t, "PUT", "/api/tenants/"+tenantA.String()+"/config", adminToken, bad)
		wantStatus(t, status, http.StatusUnprocessableEntity, "PUT", "unknown field", unknown)
	})
}

// TestConfigTenantIsolation (T15 acceptance): tenant B's paths read and write
// B's config only — A's save never shows on B, and B's save never touches A.
func TestConfigTenantIsolation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		pathA := "/api/tenants/" + tenantA.String() + "/config"
		pathB := "/api/tenants/" + tenantB.String() + "/config"

		// B's config is B's own (Samir, not A's Rina).
		status, getBRaw := e.do(t, "GET", pathB, adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", pathB, nil)
		getB := asMap(t, getBRaw)
		cfgB := getB["config"].(map[string]any)
		if cfgB["agent"].(map[string]any)["name"] != "Samir" {
			t.Fatalf("tenant B read tenant A's config: %v", cfgB)
		}

		// Cross-reading with the wrong tenant id names the other path: fetch A
		// with B's expected version — A is at version 1; if the endpoint read
		// B's history the version would match, proving scopes cross.
		_, getARaw := e.do(t, "GET", pathA, adminToken, nil)
		getA := asMap(t, getARaw)
		if getA["version"] != float64(1) {
			t.Fatalf("tenant A version %v, want 1", getA["version"])
		}

		// A save written via B's path stays in B (and A stays untouched).
		cfgm, _ := json.Marshal(cfgB)
		var modified map[string]any
		_ = json.Unmarshal(cfgm, &modified)
		modAgent, _ := modified["agent"].(map[string]any)
		modAgent["name"] = "B-Only"
		status, putRaw := e.do(t, "PUT", pathB, adminToken, map[string]any{
			"expected_version": 1,
			"config":           modified,
		})
		wantStatus(t, status, http.StatusOK, "PUT", pathB, putRaw)
		put := asMap(t, putRaw)
		if put["version"] != float64(2) {
			t.Fatalf("PUT B version %v, want 2", put["version"])
		}
		_, getARaw = e.do(t, "GET", pathA, adminToken, nil)
		getA = asMap(t, getARaw)
		if getA["version"] != float64(1) {
			t.Fatalf("B's save moved tenant A's version to %v", getA["version"])
		}
		cfg := getA["config"].(map[string]any)
		if cfg["agent"].(map[string]any)["name"] != "Rina" {
			t.Fatalf("tenant A config changed via B's path: %v", cfg)
		}
	})
}

// Unknown or malformed tenants are 404 (malformed: 400) — a tenant path that
// finds nothing must not be distinguishable from a nonexistent tenant, and
// never leaks.
func TestConfigUnknownTenant(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		unknown := uuid.NewString()
		for _, route := range []string{
			"/api/tenants/" + unknown + "/config",
			"/api/tenants/" + unknown + "/config/versions",
		} {
			status, body := e.do(t, "GET", route, adminToken, nil)
			wantStatus(t, status, http.StatusNotFound, "GET", route, body)
		}
		status, body := e.do(t, "PUT", "/api/tenants/"+unknown+"/config", adminToken, map[string]any{
			"expected_version": 1,
			"config":           map[string]any{},
		})
		wantStatus(t, status, http.StatusNotFound, "PUT", "unknown tenant", body)

		status, body = e.do(t, "GET", "/api/tenants/not-a-uuid/config", adminToken, nil)
		wantStatus(t, status, http.StatusBadRequest, "GET", "malformed tenant", body)
	})
}

// TestValidateToken is the start guard's table: empty, short and the
// .env.example placeholder are refused; anything else ≥ 32 chars passes.
func TestValidateToken(t *testing.T) {
	for _, tc := range []struct {
		token   string
		wantErr string
	}{
		{token: "", wantErr: "not set"},
		{token: "short", wantErr: "at least 32"},
		{token: "dev-admin-token-change-me", wantErr: "placeholder"},
		{token: strings.Repeat("x", 31), wantErr: "at least 32"},
		{token: strings.Repeat("x", 32)},
		{token: strings.Repeat("x", 64)},
	} {
		err := console.ValidateToken(tc.token)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("token %q…: %v, want ok", tc.token[:8], err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("token %q…: err %v, want containing %q", tc.token[:8]+"", err, tc.wantErr)
		}
	}
}

// TestCheckAddr is the loopback table: localhost and loopback IPs bind, an
// empty host or any other interface is remote.
func TestCheckAddr(t *testing.T) {
	for _, tc := range []struct {
		addr     string
		host     string
		remote   bool
		wantFail bool
	}{
		{addr: "127.0.0.1:8082", host: "127.0.0.1"},
		{addr: "localhost:8082", host: "localhost"},
		{addr: "[::1]:8082", host: "::1"},
		{addr: ":8082", remote: true, wantFail: true},
		{addr: "0.0.0.0:8082", remote: true, wantFail: true},
		{addr: "::", remote: true, wantFail: true},
		{addr: "10.0.0.1:8082", remote: true, wantFail: true},
		{addr: "8082", wantFail: true},
	} {
		host, remote, err := console.CheckAddr(tc.addr)
		if tc.wantFail && err == nil {
			t.Errorf("CheckAddr(%q): host %q remote %v, want refusal", tc.addr, host, remote)
			continue
		}
		if !tc.wantFail && err != nil {
			t.Errorf("CheckAddr(%q): %v", tc.addr, err)
			continue
		}
		if !tc.wantFail && (host != tc.host || remote != tc.remote) {
			t.Errorf("CheckAddr(%q) = (%q, %v), want (%q, %v)", tc.addr, host, remote, tc.host, tc.remote)
		}
	}
}

// TestHandlerRemoteRefusal: a remote CONSOLE_ADDR is refused to build the
// console unless CONSOLE_ALLOW_REMOTE is set.
func TestHandlerRemoteRefusal(t *testing.T) {
	if _, err := console.Handler(nil, "0.0.0.0:8082", adminToken, nil, false, false); err == nil {
		t.Fatal("handler built for 0.0.0.0 without the allowance")
	}
	if _, err := console.Handler(nil, "0.0.0.0:8082", adminToken, nil, false, true); err != nil {
		t.Fatalf("handler refused with CONSOLE_ALLOW_REMOTE=1: %v", err)
	}
	if _, err := console.Handler(nil, "127.0.0.1:8082", adminToken, nil, false, false); err != nil {
		t.Fatalf("loopback handler refused: %v", err)
	}
}
