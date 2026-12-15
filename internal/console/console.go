// Package console is the admin API + test console served by the core binary
// (CONCEPT §10 — no third binary). T15 ships the skeleton: bearer-token auth on
// the JSON API (the session-cookie swap is T17), loopback-only listening
// unless explicitly allowed, tenant listing through the SECURITY DEFINER
// function, and the agent-config read/write/version-history endpoints. Pages,
// the test inbox and CSRF land in T17/T18.
package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// PlaceholderToken is .env.example's ADMIN_TOKEN placeholder; core refuses to
// serve a console guarded by it (an operator who never changed the default
// would ship an open console).
const PlaceholderToken = "dev-admin-token-change-me"

// ValidateToken rejects an admin token outside the start guard: empty, shorter
// than 32 characters, or the .env.example placeholder. The caller decides what
// "refuse" means (core logs a warning and registers no console routes).
func ValidateToken(token string) error {
	switch {
	case token == "":
		return errors.New("ADMIN_TOKEN is not set")
	case token == PlaceholderToken:
		// Before the length rule: the placeholder is 25 characters, and the
		// operator must hear "that's the default", not a length complaint.
		return fmt.Errorf("ADMIN_TOKEN is still the .env.example placeholder %q; change it", PlaceholderToken)
	case len(token) < 32:
		return fmt.Errorf("ADMIN_TOKEN is %d characters; it must be at least 32", len(token))
	}
	return nil
}

// CheckAddr validates CONSOLE_ADDR for the console: loopback means a loopback
// IP literal or "localhost" — an empty host (":8082"), "0.0.0.0" or "::" bind
// remote interfaces and are refused unless the operator allows it (core serves
// no TLS, so remote use belongs behind a TLS-terminating proxy).
func CheckAddr(addr string) (host string, remote bool, err error) {
	host, _, err = net.SplitHostPort(addr)
	if err != nil {
		return "", false, fmt.Errorf("CONSOLE_ADDR %q is not a host:port: %w", addr, err)
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return host, false, nil
	case "":
		return "", true, fmt.Errorf("CONSOLE_ADDR %q binds every interface (no host given), which is remote", addr)
	default:
		return host, true, fmt.Errorf("CONSOLE_ADDR %q is not loopback (host %q)", addr, host)
	}
}

// Server hosts the JSON console API on the app pool.
type Server struct {
	pool  *pgxpool.Pool
	token string
	log   *slog.Logger
	// SecureCookies marks the session cookie Secure (use behind a
	// TLS-terminating proxy, together with the REMOTE allowance of
	// CheckAddr).
	SecureCookies bool
	// GatewayURL is where the inbox composer POSTs its signed mock
	// webhooks (GATEWAY_URL, default the loopback gateway). Tests point
	// it at an httptest gateway.
	GatewayURL string
	// MockSecret resolves the mock channel accounts' secret_ref at
	// request time (HMAC_MOCK_SECRET); empty means inbox sends answer
	// 500 with a clear log until the env is set.
	MockSecret []byte
	// SessionTTL is the login session lifetime (default 12 h). Tests
	// shrink it to prove expiry; production never touches it.
	SessionTTL time.Duration
	// Sessions is the in-memory session store (restarts invalidate).
	Sessions *Sessions

	tmpl *template.Template
}

func New(pool *pgxpool.Pool, adminToken string, log *slog.Logger, secureCookies bool) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		pool: pool, token: adminToken, log: log,
		SecureCookies: secureCookies,
		SessionTTL:    sessionTTLDefault,
		Sessions:      newSessions(),
	}
	enrichServer(s, log)
	return s
}

// Handler returns the console's HTTP handler, having validated the address
// options first: a non-loopback CONSOLE_ADDR needs CONSOLE_ALLOW_REMOTE=1
// (the caller logs the operator's remote-allowance warning here — it knows
// the env values that lead to allowRemote).
func Handler(pool *pgxpool.Pool, addr string, adminToken string, log *slog.Logger, secureCookies, allowRemote bool) (http.Handler, error) {
	host, remote, err := CheckAddr(addr)
	if err != nil {
		// CheckAddr refuses remote binds; with CONSOLE_ALLOW_REMOTE that
		// refusal is demoted to the operator's warning here. Anything
		// malformed, and every remote bind without the allowance, still
		// fails to build.
		if !remote || !allowRemote {
			return nil, err
		}
		if log != nil {
			log.Warn("console: remote address allowed",
				"addr", addr, "host", host, "checkaddr_err", err.Error(),
				"note", "core serves no TLS; the console belongs behind a TLS-terminating proxy")
		}
	} else if remote && log != nil {
		log.Warn("console: remote address allowed",
			"addr", addr, "host", host,
			"note", "core serves no TLS; the console belongs behind a TLS-terminating proxy")
	}
	s := New(pool, adminToken, log, secureCookies)

	mux, err := s.BuildMux()
	if err != nil {
		return nil, err
	}
	return mux, nil
}

// BuildMux parses the templates and returns the console's mux. Exported so
// tests can tune the server (GatewayURL, MockSecret, Sessions) before
// wiring; Handler is the production entry point (addr check + New).
func (s *Server) BuildMux() (*http.ServeMux, error) {
	tmpl, err := parseTemplates()
	if err != nil {
		return nil, fmt.Errorf("console: parse templates: %w", err)
	}
	s.tmpl = tmpl

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		hctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if s.pool.Ping(hctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/tenants", s.guard(s.listTenants))
	mux.HandleFunc("GET /api/tenants/{tenant}/config", s.guard(s.getConfig))
	mux.HandleFunc("PUT /api/tenants/{tenant}/config", s.guard(s.putConfig))
	mux.HandleFunc("GET /api/tenants/{tenant}/config/versions", s.guard(s.listConfigVersions))
	registerInventoryRoutes(mux, s)
	registerInboxRoutes(mux, s)
	registerPaymentRoutes(mux, s)
	registerPageRoutes(mux, s)
	return mux, nil
}

// guard enforces auth on every /api/* route and state-changing console
// route: EITHER the bearer header (T15) OR a valid unexpired session cookie
// (T17). A request carrying both authenticates as bearer. Requests
// authenticated by the cookie must pass the CSRF checks on state-changing
// methods (HX-Request + same-origin Origin); header-authenticated requests
// skip CSRF. Anything else is 401 JSON.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind := s.authenticate(r)
		if kind == authNone {
			writeErr(w, http.StatusUnauthorized, "unauthorized", nil)
			return
		}
		if kind == authCookie && isStateChanging(r.Method) && !csrfOK(r) {
			writeErr(w, http.StatusForbidden, "CSRF check failed (the request needs the HX-Request header and a same-origin Origin)", nil)
			return
		}
		next(w, withAuthKind(r, kind))
	}
}

func cutBearer(header string) (string, bool) {
	given, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || strings.TrimSpace(given) == "" {
		return "", false
	}
	return given, true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, status int, msg string, errs agentcfg.ValidationErrors) {
	body := struct {
		Error  string                    `json:"error,omitempty"`
		Errors agentcfg.ValidationErrors `json:"errors,omitempty"`
	}{Error: msg, Errors: errs}
	writeJSON(w, status, body)
}

// fail logs a server-side problem and answers with a generic body.
func (s *Server) fail(w http.ResponseWriter, err error) {
	s.log.Error("console: request failed", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error", nil)
}

// dbErr maps query outcomes: an RLS'd empty read IS the 404 — a tenant path
// that finds nothing must not be distinguishable from a nonexistent tenant;
// anything else is a logged 500.
func (s *Server) dbErr(w http.ResponseWriter, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "no such tenant", nil)
		return
	}
	s.fail(w, err)
}

// tenantID parses {tenant} from the path; a malformed or nil uuid is refused
// before any query runs.
func tenantID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("tenant"))
	if err != nil || id == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path tenant is not a uuid", nil)
		return uuid.Nil, false
	}
	return id, true
}

type tenantOut struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// listTenants returns the tenant picker's rows: ids from the SECURITY DEFINER
// function (0005 — the only tenant read before any tenant is known), names
// under WithTenant (§6).
func (s *Server) listTenants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var tenants []tenantOut
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The generated scan can't name the function's output columns, so the
		// row arrives as one nullable composite; every value check keeps a
		// NULL result from becoming a nil-tenant lookup.
		ids, err := db.New(tx).ListTenantIDs(ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !id.Valid || id.UUID == uuid.Nil {
				continue
			}
			err := pgx.BeginFunc(ctx, s.pool, func(ttx pgx.Tx) error {
				if err := store.WithTenant(ctx, ttx, id.UUID); err != nil {
					return err
				}
				row, err := db.New(ttx).GetTenant(ctx, id.UUID)
				if err != nil {
					return err
				}
				tenants = append(tenants, tenantOut{ID: id.UUID, Name: row.Name})
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if tenants == nil {
		tenants = []tenantOut{}
	}
	writeJSON(w, http.StatusOK, tenants)
}

// configOut is the config GET response: the stored document (the form's
// round-trip source) and the active version.
type configOut struct {
	Version int32           `json:"version"`
	Config  json.RawMessage `json:"config"`
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var out configOut
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		q := db.New(tx)
		version, err := q.GetActiveConfigVersion(ctx, tenant)
		if err != nil {
			return err
		}
		row, err := q.GetConfigVersion(ctx, db.GetConfigVersionParams{TenantID: tenant, Version: version})
		if err != nil {
			return err
		}
		out = configOut{Version: row.Version, Config: json.RawMessage(row.Config)}
		return nil
	})
	if err != nil {
		s.dbErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// versionOut is one row of the version history.
type versionOut struct {
	Version   int32     `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
}

// Under RLS an empty read is indistinguishable from no such tenant — and an
// existing tenant always has at least the seeded version-1 history row — so an
// empty list IS the 404 (writeErr's dbErr mapping, list form).
func (s *Server) listConfigVersions(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var out []versionOut
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		rows, err := db.New(tx).ListConfigVersions(ctx, tenant)
		if err != nil {
			return err
		}
		out = make([]versionOut, 0, len(rows))
		for _, row := range rows {
			out = append(out, versionOut{Version: row.Version, CreatedAt: row.CreatedAt.Time, CreatedBy: row.CreatedBy})
		}
		return nil
	})
	if err != nil {
		s.dbErr(w, err)
		return
	}
	if len(out) == 0 {
		s.dbErr(w, pgx.ErrNoRows)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// putConfig is the save endpoint: body {"expected_version": int,
// "config": {...}}. The config document is strict-decoded (unknown fields
// rejected, ≤ 64 KiB, §7.4 rules checked with the field named), then saved
// through agentcfg.Save — history row + tenant_settings bump in one
// transaction. A stale expected_version is 409 with nothing written; an
// invalid document is 422 with the field-level errors.
func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	// The tenant is probed before the body is judged: an unknown tenant is
	// 404 even with an invalid document, so a 422 (field-level errors) never
	// hints at anything the 404 path already reveals.
	probeErr := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		_, err := db.New(tx).GetActiveConfigVersion(ctx, tenant)
		return err
	})
	if probeErr != nil {
		s.dbErr(w, probeErr)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, agentcfg.MaxDocBytes+64<<10))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body too large", nil)
		return
	}
	var req struct {
		ExpectedVersion int32           `json:"expected_version"`
		Config          json.RawMessage `json:"config"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, `body must be {"expected_version": int, "config": {...}}: `+err.Error(), nil)
		return
	}
	if req.ExpectedVersion < 0 {
		writeErr(w, http.StatusBadRequest, "expected_version must be >= 0", nil)
		return
	}
	cfg, errs, err := agentcfg.Decode(req.Config)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error(), nil)
		return
	}
	if len(errs) > 0 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid config", errs)
		return
	}

	var newVersion int
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		v, err := agentcfg.Save(ctx, tx, tenant, int(req.ExpectedVersion), cfg, createdBy(r))
		if err != nil {
			return err
		}
		newVersion = v
		return nil
	})
	switch {
	case errors.Is(err, agentcfg.ErrConflict):
		writeErr(w, http.StatusConflict,
			"version conflict: another save already moved past expected_version "+strconv.Itoa(int(req.ExpectedVersion)), nil)
	case err != nil:
		s.fail(w, err)
	default:
		writeJSON(w, http.StatusOK, struct {
			Version int `json:"version"`
		}{newVersion})
	}
}

// createdBy names who authored a save: session logins sign their own name,
// the bearer header keeps the T15 subject.
func createdBy(r *http.Request) string {
	if authKindOf(r) == authCookie {
		return "console-session"
	}
	return "admin-api"
}
