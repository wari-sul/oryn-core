// T21 console polish: the pieces that need no database — the icon helper,
// the Bengali font wiring, the "no external origin" rule, and the shared
// navbar / message markup. (Page-level behaviour stays covered by the
// integration tests in this directory.)
package console

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestIconSVG(t *testing.T) {
	got, err := iconSVG("inbox", "icon-sm me-1")
	if err != nil {
		t.Fatal(err)
	}
	svg := string(got)
	for _, want := range []string{`<svg class="icon icon-sm me-1"`, `stroke="currentColor"`, `aria-hidden="true"`, `<path d="M4 13h3l3 3h4l3 -3h3"`} {
		if !strings.Contains(svg, want) {
			t.Fatalf("icon svg is missing %q: %s", want, svg)
		}
	}
	if strings.Contains(svg, "M0 0h24v24H0z") {
		t.Fatalf("the empty bounding-box path was not stripped: %s", svg)
	}
	if strings.Contains(svg, "http") {
		t.Fatalf("inline icon carries a URL: %s", svg)
	}

	for _, bad := range []string{"no-such-icon", "", "../inbox", "Inbox", `inbox"onload="x`} {
		if _, err := iconSVG(bad); err == nil {
			t.Fatalf("icon %q should be rejected", bad)
		}
	}
	if _, err := iconSVG("inbox", `x" onload="y`); err == nil {
		t.Fatal("a class that could break out of the attribute should be rejected")
	}
}

// Every icon "name" used by a template exists in the embedded subset, so a
// typo fails here and not as a half-rendered page.
func TestTemplateIconsExist(t *testing.T) {
	have := map[string]bool{}
	for _, n := range iconNames() {
		have[n] = true
	}
	if len(have) < 20 {
		t.Fatalf("only %d icons embedded, want the ~24 vendored subset", len(have))
	}
	re := regexp.MustCompile(`\{\{\s*icon\s+"([^"]+)"`)
	entries, err := fs.Glob(tmplFS, "templates/*.html")
	if err != nil || len(entries) == 0 {
		t.Fatalf("no templates found: %v", err)
	}
	used := 0
	for _, f := range entries {
		raw, _ := fs.ReadFile(tmplFS, f)
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			used++
			if !have[m[1]] {
				t.Errorf("%s uses icon %q which is not embedded", f, m[1])
			}
		}
	}
	if used == 0 {
		t.Fatal("no icon calls found — the scan regexp is stale")
	}
	if _, err := parseTemplates(); err != nil {
		t.Fatalf("templates do not parse: %v", err)
	}
}

func TestHasBengali(t *testing.T) {
	for in, want := range map[string]bool{
		"":                false,
		"Hello, 2 pieces": false,
		"ami order korbo": false,
		"আপনার অর্ডার কনফার্ম":    true,
		"mixed: size M, দাম ৯৯০৳": true,
		"৳ 990":                   true, // U+09F3 BENGALI RUPEE SIGN is inside U+0980–09FF
		"\u0980":                  true,
		"\u097f \u09ff\u0a00":     true, // U+09FF is the last Bengali code point
		"\u097f\u0a00":            false,
	} {
		if got := hasBengali(in); got != want {
			t.Errorf("hasBengali(%q) = %v, want %v", in, got, want)
		}
	}
}

// The T21 rule: no template or authored stylesheet/script names an external
// origin. Tabler's own minified CSS is only checked for url() targets (it
// carries data:image/svg+xml URLs whose xmlns attribute is not a fetch).
func TestNoExternalOrigins(t *testing.T) {
	const xmlns = "http://www.w3.org/2000/svg" // a namespace name, not a network fetch
	scheme := regexp.MustCompile(`(?i)https?://`)
	protocolRel := regexp.MustCompile(`(?i)(?:src|href|action)\s*=\s*["']//|url\(\s*["']?//|@import\s+["']?(?:https?:)?//`)

	check := func(label, body string) {
		t.Helper()
		body = strings.ReplaceAll(body, xmlns, "")
		if m := scheme.FindStringIndex(body); m != nil {
			end := min(m[0]+60, len(body))
			t.Errorf("%s references an external origin: %q", label, body[m[0]:end])
		}
		if m := protocolRel.FindString(body); m != "" {
			t.Errorf("%s uses a protocol-relative external URL: %q", label, m)
		}
	}

	tmplFiles, err := fs.Glob(tmplFS, "templates/*.html")
	if err != nil || len(tmplFiles) < 8 {
		t.Fatalf("expected the console templates, found %v (%v)", tmplFiles, err)
	}
	for _, f := range tmplFiles {
		raw, _ := fs.ReadFile(tmplFS, f)
		check(f, string(raw))
	}
	for _, f := range []string{"static/orphis.css", "static/orphis.js", "static/favicon.svg"} {
		raw, err := fs.ReadFile(staticFS, f)
		if err != nil {
			t.Fatalf("authored asset %s: %v", f, err)
		}
		check(f, string(raw))
	}

	// Vendored minified CSS: only its url() targets may not be remote.
	raw, err := fs.ReadFile(staticFS, "static/tabler.min.css")
	if err != nil {
		t.Fatal(err)
	}
	urlRef := regexp.MustCompile(`url\(\s*["']?([^"')]+)`)
	n := 0
	for _, m := range urlRef.FindAllStringSubmatch(string(raw), -1) {
		n++
		target := strings.ToLower(strings.TrimSpace(m[1]))
		if strings.HasPrefix(target, "http:") || strings.HasPrefix(target, "https:") || strings.HasPrefix(target, "//") {
			t.Errorf("tabler.min.css has a remote url(): %q", m[1])
		}
	}
	if n == 0 {
		t.Fatal("no url() references found in tabler.min.css — the scan is stale")
	}
}

// The Bengali font files are served from /static/, and the stylesheet that
// references them leads the sans-serif stack with the family.
func TestBengaliFontServedFromStatic(t *testing.T) {
	// Mount the handler the way console.go does (it strips "/static/" itself).
	mux := http.NewServeMux()
	mux.Handle("GET /static/", staticHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	resp, css := get("/static/orphis.css")
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "css") {
		t.Fatalf("orphis.css: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	body := string(css)
	if !strings.Contains(body, `--tblr-font-sans-serif: "Noto Sans Bengali",`) {
		t.Fatal("orphis.css does not lead --tblr-font-sans-serif with Noto Sans Bengali")
	}
	if n := strings.Count(body, "unicode-range: U+0980-09FF"); n != 2 {
		t.Fatalf("want both @font-face blocks scoped to U+0980-09FF, got %d", n)
	}
	if strings.Count(body, "font-display: swap") != 2 {
		t.Fatal("both @font-face blocks must use font-display: swap")
	}

	urls := regexp.MustCompile(`url\("(/static/[^"]+)"\)`).FindAllStringSubmatch(body, -1)
	if len(urls) != 2 {
		t.Fatalf("want 2 font url()s in orphis.css, got %d", len(urls))
	}
	for _, m := range urls {
		resp, data := get(m[1])
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", m[1], resp.StatusCode)
		}
		if len(data) < 20000 || string(data[:4]) != "wOF2" {
			t.Fatalf("%s is not a woff2 font (len %d, magic %q)", m[1], len(data), data[:4])
		}
	}

	// The vendored licences ship next to the assets.
	for _, p := range []string{"OFL-1.1-noto-sans-bengali.txt", "MIT-tabler.txt", "MIT-tabler-icons.txt"} {
		resp, data := get("/static/LICENSES/" + p)
		if resp.StatusCode != http.StatusOK || len(data) < 500 {
			t.Fatalf("licence %s not served (status %d, %d bytes)", p, resp.StatusCode, len(data))
		}
	}
}

func TestMessagesCarryBanglaLang(t *testing.T) {
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	err = tmpl.ExecuteTemplate(&buf, "messages", map[string]any{"Messages": []chatMessage{
		{Direction: "in", Text: "dam koto?", CreatedAt: now},
		{Direction: "out", Text: "দাম ৯৯০ টাকা", CreatedAt: now},
	}})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, `lang="bn"`) != 1 {
		t.Fatalf("exactly the Bangla message should be lang=bn:\n%s", out)
	}
	if !strings.Contains(out, `<div class="chat-text" lang="bn">দাম ৯৯০ টাকা</div>`) {
		t.Fatalf("Bangla body not tagged:\n%s", out)
	}
	if !strings.Contains(out, "chat-row-out") || !strings.Contains(out, "chat-row-in") {
		t.Fatalf("direction classes missing:\n%s", out)
	}
	// Hostile text stays escaped.
	buf.Reset()
	_ = tmpl.ExecuteTemplate(&buf, "messages", map[string]any{"Messages": []chatMessage{{Direction: "in", Text: "<script>x</script>", CreatedAt: now}}})
	if strings.Contains(buf.String(), "<script>x") {
		t.Fatal("message text is not escaped")
	}
}

func TestNavbarActiveStateAndTenantSwitcher(t *testing.T) {
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	page := map[string]any{"TenantID": "a0000000-0000-4000-8000-000000000001", "TenantName": "Dhaka <Threads>"}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "navbar", navContext(page, "inventory")); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		`nav-link active" href="/t/a0000000-0000-4000-8000-000000000001/inventory" aria-current="page"`,
		`Dhaka &lt;Threads&gt;`, // tenant switcher shows the (escaped) current tenant
		`data-theme-toggle`,
		`hx-post="/logout"`,
		`aria-label="Log out"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("navbar is missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, `aria-current="page"`) != 1 {
		t.Errorf("exactly one nav item must be current:\n%s", out)
	}

	// Tenant picker: no tenant context, only the Tenants item is current.
	buf.Reset()
	if err := tmpl.ExecuteTemplate(&buf, "navbar", navContext(map[string]any{"Tenants": 1}, "tenants")); err != nil {
		t.Fatal(err)
	}
	out = buf.String()
	if strings.Contains(out, "/inventory") || strings.Contains(out, "tenant-switch") || !strings.Contains(out, `aria-current="page">`) {
		t.Errorf("picker navbar should have no tenant items:\n%s", out)
	}
}

// The <head> applies the stored theme before first paint (a blocking script
// ahead of the stylesheets) and everything it loads is local.
func TestHeadLoadsThemeScriptFirst(t *testing.T) {
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "head", nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	theme := strings.Index(out, `src="/static/tabler-theme.min.js"`)
	css := strings.Index(out, `href="/static/tabler.min.css"`)
	own := strings.Index(out, `href="/static/orphis.css"`)
	if theme < 0 || css < 0 || own < 0 || !(theme < css && css < own) {
		t.Fatalf("want tabler-theme.min.js, then tabler.min.css, then orphis.css:\n%s", out)
	}
	if strings.Contains(out[theme:theme+80], "defer") {
		t.Fatal("the theme script must not be deferred (flash of the wrong theme)")
	}
}

func TestPrettyJSON(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"object is indented, order kept": {`{"qty": 1, "a": {"b": 2}}`, "{\n  \"qty\": 1,\n  \"a\": {\n    \"b\": 2\n  }\n}"},
		"double-encoded object":          {`"{\"found\":false,\"variants\":[]}"`, "{\n  \"found\": false,\n  \"variants\": []\n}"},
		"triple-encoded":                 {`"\"{\\\"ok\\\":true}\""`, "{\n  \"ok\": true\n}"},
		"big numbers untouched":          {`{"n":12345678901234567890}`, "{\n  \"n\": 12345678901234567890\n}"},
		"array":                          {`[1,2]`, "[\n  1,\n  2\n]"},
		"plain string stays as stored":   {`"hello"`, `"hello"`},
		"string holding non-JSON":        {`"{not json"`, `"{not json"`},
		"not json at all":                {`rate limited`, `rate limited`},
		"empty":                          {``, ``},
		"number":                         {`42`, `42`},
	} {
		if got := prettyJSON(tc.in); got != tc.want {
			t.Errorf("%s: prettyJSON(%q) =\n%q\nwant\n%q", name, tc.in, got, tc.want)
		}
	}
}

// The debug fragment shows tool results unescaped and pretty-printed, and
// still HTML-escapes whatever the tool returned.
func TestDebugPaneRendersToolResultUnescaped(t *testing.T) {
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err = tmpl.ExecuteTemplate(&buf, "debug", map[string]any{"Turns": []turnDebug{{
		CreatedAt: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC),
		ToolCalls: []toolCallDebug{{
			Name:   "catalog_lookup",
			Args:   `{"text": "pant"}`,
			Result: `"{\"found\":false,\"note\":\"<b>x</b>\"}"`,
		}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, `\&#34;`) || strings.Contains(out, `\"`) {
		t.Fatalf("result still shows escaped JSON:\n%s", out)
	}
	if !strings.Contains(out, "&#34;found&#34;: false") {
		t.Fatalf("result is not pretty-printed:\n%s", out)
	}
	if strings.Contains(out, "<b>x</b>") || !strings.Contains(out, "&lt;b&gt;x&lt;/b&gt;") {
		t.Fatalf("tool output must stay HTML-escaped:\n%s", out)
	}
}

// Mobile inbox: with a conversation open the page offers a way back to the
// list and a composer that is sticky (always on screen).
func TestInboxMobileBackLinkAndStickyComposer(t *testing.T) {
	tmpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err = tmpl.ExecuteTemplate(&buf, "page-inbox", map[string]any{
		"TenantID": "a0000000-0000-4000-8000-000000000001", "TenantName": "Dhaka Threads",
		"ConvList": map[string]any{"Convs": []convSummary{}},
		"Conv":     &convDetail{ID: "798102ed-2845-4b45-a54d-376b0fbff503", StateName: "greeting", CustomerName: "Rina"},
		"Messages": map[string]any{"Messages": []chatMessage{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		`class="btn btn-outline-secondary back-link d-md-none mb-2"`,
		`href="/t/a0000000-0000-4000-8000-000000000001"`,
		`class="card-footer chat-composer"`,
		`title="798102ed-2845-4b45-a54d-376b0fbff503"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("inbox page is missing %q", want)
		}
	}
	css, _ := fs.ReadFile(staticFS, "static/orphis.css")
	if !strings.Contains(string(css), ".chat-composer {\n  position: sticky;\n  bottom: 0;") {
		t.Error("the composer is not sticky in orphis.css")
	}
	if strings.Contains(string(css), "mask-image") {
		t.Error("the chat pane must not fade its top edge (it hid message text)")
	}
}
