// Templates and vendored static assets (T17; BUILD-PLAN §8 card T17,
// CONCEPT §10: Tabler + Go templates + HTMX, SSE for the live inbox, no
// build step — in dev core serves the static files itself).
//
// Vendored (committed) under static/:
//   - Tabler v1.6.1 (MIT): https://cdn.jsdelivr.net/npm/@tabler/core@1.6.1/dist/css/tabler.min.css
//     and .../dist/js/tabler.min.js
//   - HTMX v2.0.11 LTS (0BSD): https://unpkg.com/htmx.org@2.0.11/dist/htmx.min.js
//     and the SSE extension https://unpkg.com/htmx.org@2.0.11/dist/ext/sse.js
//     (SSE was extracted from HTMX core — the inbox needs it).
package console

import (
	"embed"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed templates/*.html
var tmplFS embed.FS

//go:embed static
var staticFS embed.FS

// parseTemplates loads every page + fragment template with the shared func
// map. html/template throughout (auto-escaping ON) — user content is never
// piped through safeHTML.
func parseTemplates() (*template.Template, error) {
	return template.New("").Funcs(template.FuncMap{
		"truncate": truncateRunes,
		"slice": func(v ...string) []string {
			return v
		},
		"fmtTime": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("Jan 2 15:04:05")
		},
		"fmtFull": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format(time.RFC3339)
		},
		"lower": strings.ToLower,
	}).ParseFS(tmplFS, "templates/*.html")
}

// truncateRunes shortens s to n runes (never splitting one), appending "…".
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	if n <= 0 {
		return "…"
	}
	return string(runes[:n]) + "…"
}

// staticHandler serves the vendored Tabler/HTMX files under /static/. No
// auth: the login page needs its CSS before any session exists, and the
// files carry no tenant data.
func staticHandler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		// Unreachable (the embed prefix is fixed) — fail loudly at wiring.
		panic("console: static embed prefix: " + err.Error())
	}
	return http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
}

// renderPage executes a full-page template (login, tenants, inbox).
func (s *Server) renderPage(w http.ResponseWriter, name string, status int, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		s.log.Error("console: render page", "page", name, "err", err)
	}
}

// renderFragment executes an HTMX/SSE fragment template (messages, convs,
// debug) into the writer with a 200 HTML content type.
func (s *Server) renderFragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		s.log.Error("console: render fragment", "fragment", name, "err", err)
	}
}
