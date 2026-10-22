// Session auth for the console (T17; BUILD-PLAN §8 card T17). T15's /api/*
// endpoints took only the bearer header; T17 lets the same endpoints accept
// a session cookie issued by POST /login (which verifies ADMIN_TOKEN), and
// every state-changing request authenticated by the cookie must pass the
// CSRF checks (HX-Request + same-origin Origin). Bearer-authenticated
// requests skip CSRF.
//
// Sessions live in an in-memory mutex-guarded map: a core restart drops
// every session (documented — the operator logs in again). The session id
// is 32 crypto/rand bytes (hex); the token itself never leaves the server.
package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SessionCookie is the console's session cookie name.
const SessionCookie = "orphis_session"

// sessionTTLDefault is the login session lifetime (12 h, §8 T17).
const sessionTTLDefault = 12 * time.Hour

// sessionMaxAge is the cookie MaxAge matching the default TTL.
const sessionMaxAge = 12 * 60 * 60

// Sessions is the in-memory session store: ids to expiry times. Restarts
// invalidate every session (the map is not persisted — the operator logs in
// again after a core restart).
type Sessions struct {
	mu  sync.Mutex
	exp map[string]time.Time
}

func newSessions() *Sessions { return &Sessions{exp: map[string]time.Time{}} }

// Create mints a random session id living ttl.
func (ss *Sessions) Create(ttl time.Duration) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	ss.mu.Lock()
	ss.exp[id] = time.Now().Add(ttl)
	ss.mu.Unlock()
	return id, nil
}

// Valid reports whether id is a live session. Expired sessions are deleted
// on sight, so a replayed cookie never accumulates.
func (ss *Sessions) Valid(id string) bool {
	if id == "" {
		return false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	exp, ok := ss.exp[id]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(ss.exp, id)
		return false
	}
	return true
}

// Delete drops a session (logout, best-effort).
func (ss *Sessions) Delete(id string) {
	ss.mu.Lock()
	delete(ss.exp, id)
	ss.mu.Unlock()
}

// SetExpiry moves a session's expiry. The console never calls it outside
// tests (which inject an old expiry to prove refusal); it is exported so the
// acceptance test can expire a live session without waiting 12 hours.
func (ss *Sessions) SetExpiry(id string, t time.Time) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if _, ok := ss.exp[id]; !ok {
		return false
	}
	ss.exp[id] = t
	return true
}

// authKind names how a request authenticated (or didn't).
type authKind int

const (
	authNone authKind = iota
	authBearer
	authCookie
)

type authCtxKey struct{}

// withAuthKind carries the kind through to handlers (createdBy names the
// save author from it).
func withAuthKind(r *http.Request, k authKind) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authCtxKey{}, k))
}

// authKindOf reads the kind the guard recorded (authNone outside a guard).
func authKindOf(r *http.Request) authKind {
	k, _ := r.Context().Value(authCtxKey{}).(authKind)
	return k
}

// authenticate accepts EITHER the bearer header (T15) OR a valid unexpired
// session cookie (T17). The bearer is checked first; a request carrying both
// authenticates as bearer and skips CSRF.
func (s *Server) authenticate(r *http.Request) authKind {
	if given, ok := cutBearer(r.Header.Get("Authorization")); ok {
		want := sha256.Sum256([]byte(s.token))
		got := sha256.Sum256([]byte(given))
		if subtle.ConstantTimeCompare(want[:], got[:]) == 1 {
			return authBearer
		}
	}
	if c, err := r.Cookie(SessionCookie); err == nil && s.Sessions.Valid(c.Value) {
		return authCookie
	}
	return authNone
}

// isStateChanging reports the methods CSRF applies to.
func isStateChanging(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// csrfOK is the T17 cookie-auth CSRF rule: the request must carry the
// HX-Request header AND an Origin matching the request Host (same-origin).
// Missing or foreign → false (the caller answers 403).
func csrfOK(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("HX-Request"), "true") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// setSessionCookie writes the login cookie (Secure only behind the
// TLS-terminating proxy, CONSOLE_COOKIE_SECURE=1).
func (s *Server) setSessionCookie(w http.ResponseWriter, id string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   sessionMaxAge,
		Expires:  time.Now().Add(sessionTTLDefault),
		Secure:   s.SecureCookies,
	})
}

// clearSessionCookie expires the login cookie (logout).
func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
		Secure:   s.SecureCookies,
	})
}

// loginRequest is POST /login's body: a form (the page) or JSON (scripted
// clients) carrying the admin token.
type loginRequest struct {
	Token string `json:"token"`
}

// loginToken reads the token from a form field or a JSON body.
func loginToken(r *http.Request) (string, bool) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var req loginRequest
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&req); err != nil {
			return "", false
		}
		return req.Token, true
	}
	if err := r.ParseForm(); err != nil {
		return "", false
	}
	return r.FormValue("token"), true
}

// serveLoginPage renders the token form (GET /login). An already
// authenticated browser goes straight to the picker.
func (s *Server) serveLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.authenticate(r) != authNone {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	s.renderPage(w, "page-login", http.StatusOK, map[string]any{"Error": ""})
}

// serveLogin verifies ADMIN_TOKEN (constant-time, same as the guard; a
// placeholder or short token is rejected per ValidateToken) and issues a
// random server-side session id. Forms redirect to the picker; JSON gets a
// 200 with the cookie set.
func (s *Server) serveLogin(w http.ResponseWriter, r *http.Request) {
	token, ok := loginToken(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "body must carry the admin token as form field or JSON {\"token\": ...}", nil)
		return
	}
	if err := ValidateToken(token); err != nil {
		s.loginFailed(w, r)
		return
	}
	want := sha256.Sum256([]byte(s.token))
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		s.loginFailed(w, r)
		return
	}
	id, err := s.Sessions.Create(s.SessionTTL)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setSessionCookie(w, id)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, struct {
			OK bool `json:"ok"`
		}{true})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// loginFailed answers a wrong token: the form re-renders with an error
// (never which half failed — there is only one credential), JSON gets 401.
func (s *Server) loginFailed(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeErr(w, http.StatusUnauthorized, "unauthorized", nil)
		return
	}
	s.renderPage(w, "page-login", http.StatusUnauthorized, map[string]any{"Error": "Wrong token."})
}

// serveLogout drops the session and its cookie, then leaves for the login
// page (HTMX buttons follow HX-Redirect; plain navigations follow the 303).
func (s *Server) serveLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		s.Sessions.Delete(c.Value)
	}
	s.clearSessionCookie(w)
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", "/login")
		writeJSON(w, http.StatusOK, struct {
			OK bool `json:"ok"`
		}{true})
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
