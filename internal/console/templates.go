// Templates and vendored static assets (T17, restyled in T21; BUILD-PLAN §8
// cards T17 and T21, CONCEPT §10: Tabler + Go templates + HTMX, SSE for the
// live inbox, no build step — in dev core serves the static files itself).
//
// Vendored (committed) under static/ — licences in static/LICENSES/:
//   - Tabler v1.7.1 (MIT): https://cdn.jsdelivr.net/npm/@tabler/core@1.7.1/dist/css/tabler.min.css,
//     .../dist/js/tabler.min.js and .../dist/js/tabler-theme.min.js (light/dark)
//   - Tabler Icons v3.49.0 (MIT), outline subset in static/icons/ from
//     https://registry.npmjs.org/@tabler/icons/-/icons-3.49.0.tgz (icons/outline/<name>.svg)
//   - Noto Sans Bengali 5.3.0 (OFL-1.1), static/fonts/ (400 and 600 woff2, Bengali
//     subset) from https://registry.npmjs.org/@fontsource/noto-sans-bengali/-/noto-sans-bengali-5.3.0.tgz
//   - HTMX v2.0.11 LTS (0BSD): https://unpkg.com/htmx.org@2.0.11/dist/htmx.min.js
//     and the SSE extension https://unpkg.com/htmx.org@2.0.11/dist/ext/sse.js
//     (SSE was extracted from HTMX core — the inbox needs it).
//
// Authored here (not vendored): static/orphis.css (brand palette, Bengali
// @font-face, component polish), static/orphis.js (theme toggle, chat scroll),
// static/favicon.svg. Templates never reference an external origin
// (TestNoExternalOrigins).
package console

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"sync"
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
		"lower":      strings.ToLower,
		"icon":       iconSVG,
		"isBangla":   hasBengali,
		"navctx":     navContext,
		"initial":    initialRune,
		"prettyJSON": prettyJSON,
	}).ParseFS(tmplFS, "templates/*.html")
}

// iconNameRE / iconClassRE keep both icon arguments inert: names are looked
// up in the embedded set and classes are written into a class attribute.
var (
	iconNameRE  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	iconClassRE = regexp.MustCompile(`^[a-z0-9 _-]*$`)
	svgInnerRE  = regexp.MustCompile(`(?s)<svg[^>]*>(.*)</svg>`)
	svgBlankRE  = regexp.MustCompile(`<path stroke="none" d="M0 0h24v24H0z" fill="none"\s*/>`)
	spaceRE     = regexp.MustCompile(`\s*\n\s*`)

	iconOnce sync.Once
	iconBody map[string]string
)

// loadIcons reads the embedded Tabler Icons outline subset (static/icons/*.svg)
// once and keeps just the drawing (inner markup) of each.
func loadIcons() {
	iconBody = map[string]string{}
	entries, err := fs.ReadDir(staticFS, "static/icons")
	if err != nil {
		// Unreachable (the embed is fixed) — fail loudly at first use.
		panic("console: icons embed: " + err.Error())
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".svg")
		if !ok {
			continue
		}
		raw, err := fs.ReadFile(staticFS, "static/icons/"+e.Name())
		if err != nil {
			panic("console: icon " + e.Name() + ": " + err.Error())
		}
		m := svgInnerRE.FindSubmatch(raw)
		if m == nil {
			panic("console: icon " + e.Name() + " is not an <svg>")
		}
		inner := svgBlankRE.ReplaceAllString(string(m[1]), "")
		iconBody[name] = strings.TrimSpace(spaceRE.ReplaceAllString(inner, " "))
	}
}

// iconNames lists the embedded icon names (tests).
func iconNames() []string {
	iconOnce.Do(loadIcons)
	out := make([]string, 0, len(iconBody))
	for n := range iconBody {
		out = append(out, n)
	}
	return out
}

// iconSVG is the template helper `icon "name" ["extra classes"]`: an inline,
// decorative <svg> (stroke=currentColor, aria-hidden) from the embedded
// Tabler Icons subset. An unknown name is an error, so a typo fails the render
// loudly (and TestTemplateIconsExist catches it before that).
func iconSVG(name string, classes ...string) (template.HTML, error) {
	iconOnce.Do(loadIcons)
	if !iconNameRE.MatchString(name) {
		return "", fmt.Errorf("icon: invalid name %q", name)
	}
	body, ok := iconBody[name]
	if !ok {
		return "", fmt.Errorf("icon: unknown icon %q", name)
	}
	cls := "icon"
	for _, c := range classes {
		if !iconClassRE.MatchString(c) {
			return "", fmt.Errorf("icon: invalid class %q", c)
		}
		if c != "" {
			cls += " " + c
		}
	}
	// name, cls and body are all from the validated/embedded set above.
	return template.HTML(`<svg class="` + cls + `" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" ` +
		`stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">` + body + `</svg>`), nil
}

// hasBengali reports whether s contains a Bengali-script rune (U+0980–U+09FF),
// so message bodies can carry lang="bn".
func hasBengali(s string) bool {
	for _, r := range s {
		if r >= 0x0980 && r <= 0x09FF {
			return true
		}
	}
	return false
}

// prettyJSON renders a stored tool argument/result for the debug pane: valid
// JSON is indented (key order and numbers untouched), and a JSON *string* that
// itself holds a JSON object or array (the result column stores some tool
// results double-encoded: "{\"found\":false}") is unwrapped first. Anything
// that is not JSON comes back unchanged. The result is plain text — templates
// still HTML-escape it.
func prettyJSON(raw string) string {
	cur := strings.TrimSpace(raw)
	for range 3 { // at most three layers of string wrapping
		if cur == "" || !json.Valid([]byte(cur)) {
			return raw
		}
		if cur[0] == '{' || cur[0] == '[' {
			var buf bytes.Buffer
			if err := json.Indent(&buf, []byte(cur), "", "  "); err != nil {
				return raw
			}
			return buf.String()
		}
		if cur[0] != '"' {
			return raw
		}
		var inner string
		if err := json.Unmarshal([]byte(cur), &inner); err != nil {
			return raw
		}
		inner = strings.TrimSpace(inner)
		if inner == "" || (inner[0] != '{' && inner[0] != '[' && inner[0] != '"') {
			return raw // a plain string value: leave it as stored
		}
		cur = inner
	}
	return raw
}

// initialRune is the first letter of s, upper-cased, for avatar chips ("?" if
// s is blank).
func initialRune(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "?"
	}
	r, _ := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r))
}

// navContext gives the shared navbar its inputs from a page's data map plus
// the active section ("tenants", "inbox", "inventory", "config"), so no
// handler needs to know about navigation state.
func navContext(data any, active string) map[string]any {
	out := map[string]any{"Active": active}
	if m, ok := data.(map[string]any); ok {
		out["TenantID"] = m["TenantID"]
		out["TenantName"] = m["TenantName"]
	}
	return out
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
