// T18 console acceptance (BUILD-PLAN §8 card T18): the inventory and
// agent-config pages. Render → submit → stored state equals input; stale
// saves keep the edits; the CSV error report names row + column; a config
// edit pins to new conversations only; product/variant/stock round-trips via
// the page handlers; tenant B paths 404 for tenant A's ids.
package console_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	fake "github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers/fake"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

// bearer is the Authorization header for the static admin token.
func bearer() map[string]string {
	return map[string]string{"Authorization": "Bearer " + adminToken}
}

// hxBearer is a bearer request that also looks like HTMX (so page POSTs
// answer HX-Redirect instead of the 303).
func hxBearer(base string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + adminToken, "HX-Request": "true", "Origin": base}
}

// postForm issues an urlencoded form POST and returns status + headers + body.
func postForm(t *testing.T, client *http.Client, dest string, headers map[string]string, values url.Values) (int, http.Header, string) {
	t.Helper()
	return rawDo(t, client, "POST", dest, "application/x-www-form-urlencoded", headers,
		strings.NewReader(values.Encode()))
}

// noFollow returns a client that does not follow redirects (for 303/HX
// assertions).
func noFollow() *http.Client {
	return &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// validConfigForm returns a complete §7.4 form (every field present) for the
// given expected version.
func validConfigForm(expected int) url.Values {
	v := url.Values{}
	v.Set("expected_version", strconv.Itoa(expected))
	v.Set("agent.name", "Page Agent")
	v.Set("agent.disclosure", "ami Page Agent, an AI assistant")
	v.Set("agent.tone", "formal")
	v.Set("agent.emoji", "light")
	v.Set("agent.language", "banglish")
	v.Set("agent.greeting", "Salaam, welcome!")
	v.Set("agent.max_reply_chars", "700")
	v.Set("business.store_name", "Page Store")
	v.Set("business.about", "Sold by the page.")
	v.Set("business.hours", "9-9")
	v.Set("business.service_area", "Dhaka")
	v.Set("business.delivery_time", "2 days")
	v.Set("commerce.payment_methods[0].method", "cod")
	v.Set("commerce.payment_methods[0].prepay", "none")
	v.Set("commerce.payment_methods[0].instructions", "Pay on delivery")
	v.Set("commerce.payment_methods[1].method", "bkash")
	v.Set("commerce.payment_methods[1].prepay", "full")
	v.Set("commerce.payment_methods[1].instructions", "Send first")
	v.Set("commerce.delivery_charge.flat", "80")
	v.Set("commerce.max_qty_per_order", "3")
	v.Add("commerce.required_fields", "name")
	v.Add("commerce.required_fields", "phone")
	v.Add("commerce.required_fields", "address")
	v.Set("knowledge.policies.returns", "7 days")
	v.Set("knowledge.policies.exchange", "Size swaps only")
	v.Set("knowledge.policies.warranty", "No warranty")
	v.Set("knowledge.faq[0].q", "Delivery koto?")
	v.Set("knowledge.faq[0].a", "Dhaka te 60 taka.")
	v.Add("handover.keywords", "manager")
	v.Add("handover.keywords", "human")
	v.Set("handover.message", "A human will join shortly.")
	v.Set("handover.quiet_minutes", "30")
	v.Add("guardrails.banned_topics", "politics")
	v.Set("guardrails.unknown_answer", "escalate")
	return v
}

// apiConfig reads the tenant's active config through the JSON API.
func apiConfig(t *testing.T, e env, tenant uuid.UUID) map[string]any {
	t.Helper()
	status, body := e.do(t, "GET", "/api/tenants/"+tenant.String()+"/config", adminToken, nil)
	wantStatus(t, status, http.StatusOK, "GET", "config", body)
	get := asMap(t, body)
	cfg, ok := get["config"].(map[string]any)
	if !ok {
		t.Fatalf("config missing: %v", get)
	}
	return cfg
}

// TestPagesConfigRoundTrip: render the config page → submit a valid form →
// the stored config equals the input (read back via the API).
func TestPagesConfigRoundTrip(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		path := "/t/" + tenantA.String() + "/config"

		status, _, page := rawDo(t, e.client, "GET", e.base+path, "", bearer(), nil)
		wantStatus(t, status, http.StatusOK, "GET", "config page", nil)
		for _, want := range []string{
			`name="expected_version"`, `name="agent.name"`, `name="agent.disclosure"`,
			`name="agent.tone"`, `name="agent.emoji"`, `name="agent.language"`,
			`name="agent.greeting"`, `name="agent.max_reply_chars"`,
			`name="business.store_name"`, `name="business.about"`, `name="business.hours"`,
			`name="business.service_area"`, `name="business.delivery_time"`,
			`name="commerce.payment_methods[0].method"`, `name="commerce.payment_methods[0].prepay"`,
			`name="commerce.delivery_charge.flat"`, `name="commerce.max_qty_per_order"`,
			`name="commerce.required_fields"`,
			`name="knowledge.policies.returns"`, `name="knowledge.policies.exchange"`,
			`name="knowledge.policies.warranty"`, `name="knowledge.faq[0].q"`,
			`name="handover.keywords"`, `name="handover.message"`, `name="handover.quiet_minutes"`,
			`name="guardrails.banned_topics"`, `name="guardrails.unknown_answer"`,
			"Version history", "Read-only", "applies to NEW conversations",
			// T21 r1: long-text fields are textareas (same names, so the form contract is unchanged).
			`<textarea id="cfg-agent.greeting" name="agent.greeting"`,
			`<textarea id="cfg-business.service_area" name="business.service_area"`,
			`<textarea id="cfg-business.delivery_time" name="business.delivery_time"`,
			`<textarea id="cfg-commerce.payment_methods[0].instructions" name="commerce.payment_methods[0].instructions"`,
		} {
			if !strings.Contains(page, want) {
				t.Fatalf("config page is missing %q", want)
			}
		}

		status, hdr, _ := postForm(t, e.client, e.base+path, hxBearer(e.base), validConfigForm(1))
		wantStatus(t, status, http.StatusOK, "POST", "config page save", nil)
		if loc := hdr.Get("HX-Redirect"); !strings.HasPrefix(loc, path) {
			t.Fatalf("page save HX-Redirect %q, want the config path", loc)
		}

		cfg := apiConfig(t, e, tenantA)
		agent := cfg["agent"].(map[string]any)
		if agent["name"] != "Page Agent" || agent["tone"] != "formal" || agent["language"] != "banglish" {
			t.Fatalf("stored agent differs from the submitted form: %v", agent)
		}
		commerce := cfg["commerce"].(map[string]any)
		pms := commerce["payment_methods"].([]any)
		if len(pms) != 2 || pms[1].(map[string]any)["method"] != "bkash" {
			t.Fatalf("stored payment methods differ: %v", pms)
		}
		knowledge := cfg["knowledge"].(map[string]any)
		faq := knowledge["faq"].([]any)
		if len(faq) != 1 || faq[0].(map[string]any)["q"] != "Delivery koto?" {
			t.Fatalf("stored faq differs: %v", faq)
		}
		handover := cfg["handover"].(map[string]any)
		if len(handover["keywords"].([]any)) != 2 {
			t.Fatalf("stored keywords differ: %v", handover)
		}

		// The history list on the page shows the new version.
		status, _, page = rawDo(t, e.client, "GET", e.base+path, "", bearer(), nil)
		wantStatus(t, status, http.StatusOK, "GET", "config page after save", nil)
		if !strings.Contains(page, ">2<") {
			t.Fatalf("version history does not list version 2: %.500s", page)
		}
		// T21: the panel is read-only (no form, no write path) and marks the
		// active version.
		panel := page[strings.Index(page, "version-panel"):]
		panel = panel[:strings.Index(panel, "History is append-only")]
		if strings.Contains(panel, "<form") || strings.Contains(panel, "hx-post") || !strings.Contains(panel, "Active") {
			t.Fatalf("version panel must be read-only and mark the active version: %.600s", panel)
		}
	})
}

// TestPagesConfigStale: render at v1, save v2 directly via the API, then
// submit the page form at expected_version=1 → the conflict banner, every
// submitted value preserved, nothing written (active stays v2).
func TestPagesConfigStale(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		path := "/t/" + tenantA.String() + "/config"

		// Save v2 straight through the API (as someone else would).
		cfg := apiConfig(t, e, tenantA)
		cfg["agent"].(map[string]any)["name"] = "API Winner"
		status, putRaw := e.do(t, "PUT", "/api/tenants/"+tenantA.String()+"/config", adminToken, map[string]any{
			"expected_version": 1, "config": cfg,
		})
		wantStatus(t, status, http.StatusOK, "PUT", "direct save", putRaw)

		form := validConfigForm(1)
		form.Set("agent.name", "Stale Page Edit")
		status, _, page := postForm(t, e.client, e.base+path, hxBearer(e.base), form)
		wantStatus(t, status, http.StatusConflict, "POST", "stale page save", nil)
		if !strings.Contains(page, "Someone else saved version 2") {
			t.Fatalf("conflict banner missing the active version: %.500s", page)
		}
		if !strings.Contains(page, "Stale Page Edit") {
			t.Fatalf("stale submit did not preserve the edits: %.500s", page)
		}
		if !strings.Contains(page, "Delivery koto?") || !strings.Contains(page, "Page Store") {
			t.Fatalf("stale submit lost other submitted values: %.500s", page)
		}

		stored := apiConfig(t, e, tenantA)
		if stored["agent"].(map[string]any)["name"] != "API Winner" {
			t.Fatalf("stale page save overwrote the active config: %v", stored)
		}
	})
}

// pageUpload posts a multipart CSV to the page import endpoint.
func pageUpload(t *testing.T, client *http.Client, base, tenant, filename, content string, extra url.Values, headers map[string]string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	for k, vs := range extra {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	status, _, body := rawDo(t, client, "POST", base+"/t/"+tenant+"/inventory/import",
		mw.FormDataContentType(), headers, &buf)
	return status, body
}

const pageImportHeader = "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs"

// TestPagesImportErrorReport: a file with a bad row renders the error table
// (row + column) and writes nothing to the catalog.
func TestPagesImportErrorReport(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		bad := pageImportHeader + "\n" +
			"Broken Shirt,a shirt,BROKEN-SKU,{},abc,,1,,\n"
		status, body := pageUpload(t, e.client, e.base, tenantA.String(), "bad.csv", bad, nil, hxBearer(e.base))
		wantStatus(t, status, http.StatusUnprocessableEntity, "POST", "page import", nil)
		if !strings.Contains(body, ">1<") {
			t.Fatalf("error report does not name the bad row: %.800s", body)
		}
		if !strings.Contains(body, "price") {
			t.Fatalf("error report does not name the column: %.800s", body)
		}
		if !strings.Contains(body, "nothing was written") {
			t.Fatalf("error report does not say nothing was written: %.800s", body)
		}

		// Nothing in the catalog: the product list has no such title.
		status, listRaw := e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		raw, _ := json.Marshal(listRaw)
		if strings.Contains(string(raw), "Broken Shirt") {
			t.Fatalf("bad import wrote to the catalog: %s", raw)
		}
	})
}

// TestPagesImportAlreadyApplied: re-uploading a finished file renders the
// "already applied on <date>" message with the confirm box checked; resending
// with the flag applies it as a new receipt.
func TestPagesImportAlreadyApplied(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		good := pageImportHeader + "\n" +
			"Page Mug,a mug,PAGE-MUG-2,{},500,,2,,\n"
		status, _ := pageUpload(t, e.client, e.base, tenantA.String(), "mugs.csv", good, nil, hxBearer(e.base))
		wantStatus(t, status, http.StatusOK, "POST", "first page import", nil)

		status, body := pageUpload(t, e.client, e.base, tenantA.String(), "mugs.csv", good, nil, hxBearer(e.base))
		wantStatus(t, status, http.StatusConflict, "POST", "page re-upload", nil)
		if !strings.Contains(body, "already applied on") {
			t.Fatalf("re-upload does not name the first application: %.800s", body)
		}
		if !strings.Contains(body, "checked") {
			t.Fatalf("re-upload does not check the confirm-as-new-receipt box: %.800s", body)
		}

		status, _ = pageUpload(t, e.client, e.base, tenantA.String(), "mugs.csv", good,
			url.Values{"confirm_new_receipt": {"true"}}, hxBearer(e.base))
		wantStatus(t, status, http.StatusOK, "POST", "confirmed page re-upload", nil)
	})
}

// TestPagesInventoryRoundTrip: create product → add variant → adjust stock,
// all through the page handlers; the page shows the new qty.
func TestPagesInventoryRoundTrip(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		invPath := "/t/" + tenantA.String() + "/inventory"

		status, _, page := rawDo(t, e.client, "GET", e.base+invPath, "", bearer(), nil)
		wantStatus(t, status, http.StatusOK, "GET", "inventory page", nil)
		for _, want := range []string{"New product", "CSV import", "confirm_new_receipt"} {
			if !strings.Contains(page, want) {
				t.Fatalf("inventory page is missing %q", want)
			}
		}

		form := url.Values{"title": {"Page Kurta"}, "description": {"page test"}, "specs": {`{}`}}
		status, hdr, _ := postForm(t, e.client, e.base+invPath+"/products", hxBearer(e.base), form)
		wantStatus(t, status, http.StatusOK, "POST", "page product create", nil)
		if loc := hdr.Get("HX-Redirect"); !strings.Contains(loc, "notice=product-created") {
			t.Fatalf("product create HX-Redirect %q, want the inventory notice", loc)
		}

		// Resolve the product through the API, then add a variant via page.
		status, listRaw := e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		raw, _ := json.Marshal(listRaw)
		var list struct {
			Products []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"products"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		var pid string
		for _, p := range list.Products {
			if p.Title == "Page Kurta" {
				pid = p.ID
			}
		}
		if pid == "" {
			t.Fatalf("page-created product missing from the list: %s", raw)
		}

		vform := url.Values{"sku": {"PAGE-SKU-1"}, "attrs": {`{"size":"M"}`}, "price": {"999"}, "sale_price": {""}}
		status, hdr, _ = postForm(t, e.client, e.base+invPath+"/products/"+pid+"/variants", hxBearer(e.base), vform)
		wantStatus(t, status, http.StatusOK, "POST", "page variant create", nil)
		if loc := hdr.Get("HX-Redirect"); !strings.Contains(loc, "notice=variant-created") {
			t.Fatalf("variant create HX-Redirect %q, want the inventory notice", loc)
		}

		// The variant id comes from the API; adjust stock via the page.
		status, listRaw = e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		raw, _ = json.Marshal(listRaw)
		var full struct {
			Products []struct {
				Variants []struct {
					ID  string `json:"id"`
					SKU string `json:"sku"`
					Qty int    `json:"qty"`
				} `json:"variants"`
			} `json:"products"`
		}
		if err := json.Unmarshal(raw, &full); err != nil {
			t.Fatal(err)
		}
		var vid string
		for _, p := range full.Products {
			for _, v := range p.Variants {
				if v.SKU == "PAGE-SKU-1" {
					vid = v.ID
					if v.Qty != 0 {
						t.Fatalf("new variant qty %d, want 0", v.Qty)
					}
				}
			}
		}
		if vid == "" {
			t.Fatalf("page-created variant missing: %s", raw)
		}

		sform := url.Values{"delta": {"5"}, "kind": {"receive"}, "idempotency_key": {"page-key-1"}}
		status, _, _ = postForm(t, e.client, e.base+invPath+"/variants/"+vid+"/stock", hxBearer(e.base), sform)
		wantStatus(t, status, http.StatusOK, "POST", "page stock adjust", nil)

		status, _, page = rawDo(t, e.client, "GET", e.base+invPath, "", bearer(), nil)
		wantStatus(t, status, http.StatusOK, "GET", "inventory page after adjust", nil)
		if !strings.Contains(page, "PAGE-SKU-1") || !strings.Contains(page, ">5<") {
			t.Fatalf("page does not show the adjusted qty: %.800s", page)
		}

		// An empty kind is a field error beside that variant's form.
		bad := url.Values{"delta": {"1"}, "kind": {""}, "idempotency_key": {"page-key-2"}}
		status, _, page = postForm(t, noFollow(), e.base+invPath+"/variants/"+vid+"/stock", bearer(), bad)
		wantStatus(t, status, http.StatusUnprocessableEntity, "POST", "empty kind", nil)
		if !strings.Contains(page, "kind is required") {
			t.Fatalf("empty kind has no field error: %.800s", page)
		}
	})
}

// turnsOf reads (config_version, request) for a conversation's agent turns.
type turnRow struct {
	version int
	request string
}

func turnsOf(t *testing.T, e *ienv, tenant, conv uuid.UUID) []turnRow {
	t.Helper()
	var out []turnRow
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(e.ctx, `SELECT config_version, request::text FROM agent_turns
		WHERE tenant_id = $1 AND conversation_id = $2 ORDER BY created_at`, tenant, conv)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r turnRow
		var v *int
		if err := rows.Scan(&v, &r.request); err != nil {
			t.Fatal(err)
		}
		if v != nil {
			r.version = *v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// newPageCustomer creates a test customer through the page endpoint (bearer +
// HTMX answers the conversation id as JSON).
func newPageCustomer(t *testing.T, client *http.Client, base string, tenant uuid.UUID) uuid.UUID {
	t.Helper()
	status, _, body := rawDo(t, client, "POST", base+"/t/"+tenant.String()+"/customers", "",
		hxBearer(base), nil)
	wantStatus(t, status, http.StatusOK, "POST", "new test customer", body)
	var out struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("new customer body is not JSON: %s", body)
	}
	id, err := uuid.Parse(out.ConversationID)
	if err != nil {
		t.Fatalf("conversation id %q is not a uuid", out.ConversationID)
	}
	return id
}

// sendPageText sends one customer message through the inbox composer.
func sendPageText(t *testing.T, client *http.Client, base string, tenant, conv uuid.UUID, text string) {
	t.Helper()
	status, _, body := rawDo(t, client, "POST",
		base+"/t/"+tenant.String()+"/c/"+conv.String()+"/send",
		"application/x-www-form-urlencoded", hxBearer(base),
		strings.NewReader(url.Values{"text": {text}}.Encode()))
	wantStatus(t, status, http.StatusOK, "POST", "send", body)
}

// TestPagesConfigPinning: after a config edit via the page, a NEW
// conversation's turn carries the new values while a conversation created
// BEFORE the edit keeps the old ones in its next turn.
func TestPagesConfigPinning(t *testing.T) {
	steps := make([]fake.Step, 0, 12)
	for i := 0; i < 12; i++ {
		steps = append(steps, fake.Step{Reply: "noted"})
	}
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, _, _ := newIEnv(t, owner, steps, false)
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Jar: jar}
			jsonLogin(t, client, e.base, adminToken)

			conv1 := newPageCustomer(t, client, e.base, tenantA)
			sendPageText(t, client, e.base, tenantA, conv1, "hello one")
			drainInbox(t, e, tenantA)
			pollPage(t, client, e.base+"/t/"+tenantA.String()+"/c/"+conv1.String(), "noted")
			turns := turnsOf(t, e, tenantA, conv1)
			if len(turns) == 0 {
				t.Fatal("no agent turns for the first conversation")
			}
			if turns[0].version != 1 {
				t.Fatalf("first turn config_version %d, want 1", turns[0].version)
			}
			if !strings.Contains(turns[0].request, "Rina") {
				t.Fatalf("first turn prompt does not carry the seeded persona: %.300s", turns[0].request)
			}

			// Edit the config through the page: rename the agent.
			form := validConfigForm(1)
			form.Set("agent.name", "Pinned Agent")
			status, _, _ := postForm(t, client, e.base+"/t/"+tenantA.String()+"/config", hxBearer(e.base), form)
			wantStatus(t, status, http.StatusOK, "POST", "page config save", nil)

			// The running conversation's next turn keeps the old version.
			sendPageText(t, client, e.base, tenantA, conv1, "hello two")
			drainInbox(t, e, tenantA)
			pollPage(t, client, e.base+"/t/"+tenantA.String()+"/c/"+conv1.String(), "noted")
			turns = turnsOf(t, e, tenantA, conv1)
			last := turns[len(turns)-1]
			if last.version != 1 {
				t.Fatalf("running conversation turn config_version %d, want the pinned 1", last.version)
			}
			if strings.Contains(last.request, "Pinned Agent") {
				t.Fatalf("running conversation picked up the new config: %.300s", last.request)
			}

			// A new conversation turns with the new values.
			conv2 := newPageCustomer(t, client, e.base, tenantA)
			sendPageText(t, client, e.base, tenantA, conv2, "hello new")
			drainInbox(t, e, tenantA)
			pollPage(t, client, e.base+"/t/"+tenantA.String()+"/c/"+conv2.String(), "noted")
			turns2 := turnsOf(t, e, tenantA, conv2)
			if len(turns2) == 0 {
				t.Fatal("no agent turns for the new conversation")
			}
			if turns2[0].version != 2 {
				t.Fatalf("new conversation turn config_version %d, want 2", turns2[0].version)
			}
			if !strings.Contains(turns2[0].request, "Pinned Agent") {
				t.Fatalf("new conversation prompt does not carry the edit: %.300s", turns2[0].request)
			}
		})
	}
}

// TestPagesTenantIsolation: unknown tenants 404; tenant A's product/variant
// ids 404 under tenant B's paths; B's pages never show A's catalog.
func TestPagesTenantIsolation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		unknown := uuid.NewString()
		for _, path := range []string{"/t/" + unknown + "/inventory", "/t/" + unknown + "/config"} {
			status, _, _ := rawDo(t, e.client, "GET", e.base+path, "", bearer(), nil)
			wantStatus(t, status, http.StatusNotFound, "GET", path, nil)
		}

		pid := e.createProduct(t, tenantA.String(), "Isolation Shirt")
		vid := e.createVariant(t, pid, "ISO-1", 100)

		foreign := []struct{ method, path string }{
			{"POST", "/t/" + tenantB.String() + "/inventory/products/" + pid + "/variants"},
			{"POST", "/t/" + tenantB.String() + "/inventory/variants/" + vid + "/stock"},
			{"POST", "/t/" + tenantB.String() + "/inventory/products/" + pid},
			{"POST", "/t/" + tenantB.String() + "/inventory/variants/" + vid},
			{"GET", "/t/" + tenantB.String() + "/inventory/products/" + pid + "/edit"},
			{"GET", "/t/" + tenantB.String() + "/inventory/variants/" + vid + "/edit"},
		}
		for _, r := range foreign {
			var status int
			if r.method == "GET" {
				status, _, _ = rawDo(t, e.client, "GET", e.base+r.path, "", bearer(), nil)
			} else {
				status, _, _ = postForm(t, e.client, e.base+r.path, hxBearer(e.base),
					url.Values{"title": {"x"}, "delta": {"1"}, "kind": {"receive"}, "sku": {"x"}, "price": {"1"}})
			}
			wantStatus(t, status, http.StatusNotFound, r.method, r.path, nil)
		}

		status, _, page := rawDo(t, e.client, "GET", e.base+"/t/"+tenantB.String()+"/inventory", "", bearer(), nil)
		wantStatus(t, status, http.StatusOK, "GET", "tenant B inventory", nil)
		if strings.Contains(page, "ISO-1") {
			t.Fatalf("tenant B inventory leaks tenant A's sku")
		}
	})
}

// TestPagesCSRF: a cookie-authed state-changing page POST without the HTMX
// CSRF headers is rejected (the T17 rule covers the new handlers too).
func TestPagesCSRF(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		jar, err := newJar()
		if err != nil {
			t.Fatal(err)
		}
		jsonLogin(t, jar, e.base, adminToken)
		status, _, _ := rawDo(t, jar, "POST", e.base+"/t/"+tenantA.String()+"/inventory/products",
			"application/x-www-form-urlencoded",
			map[string]string{"Origin": e.base},
			strings.NewReader(url.Values{"title": {"CSRF Shirt"}}.Encode()))
		wantStatus(t, status, http.StatusForbidden, "POST", "cookie page POST without HX-Request", nil)
	})
}

// newJar builds a cookie-jar client (a browser stand-in).
func newJar() (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{Jar: jar}, nil
}
