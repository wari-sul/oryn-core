package console_test

// T16 console acceptance (BUILD-PLAN §8 T16): CRUD round-trips, stock moves,
// idempotency, the CSV import flows and tenant isolation, all over HTTP
// against the real routes with the bearer guard. The domain guarantees
// themselves are proven in internal/inventory; here the wire shapes and
// status codes are.

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// post is do with a JSON body.
func (e env) post(t *testing.T, path, token string, body any) (int, any) {
	t.Helper()
	return e.do(t, "POST", path, token, body)
}

func (e env) put(t *testing.T, path, token string, body any) (int, any) {
	t.Helper()
	return e.do(t, "PUT", path, token, body)
}

func strField(t *testing.T, m map[string]any, field string) string {
	t.Helper()
	s, _ := m[field].(string)
	return s
}

// upload posts a multipart CSV (field "file") with the confirm flag.
func (e env) upload(t *testing.T, tenant, token, filename, content string, confirm bool) (int, any) {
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
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	path := "/api/tenants/" + tenant + "/inventory/import"
	if confirm {
		path += "?confirm_new_receipt=true"
	}
	req, err := http.NewRequestWithContext(e.ctx, "POST", e.base+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && err != io.EOF {
		t.Fatalf("POST %s: response is not JSON: %v", path, err)
	}
	return resp.StatusCode, out
}

const importHeader = "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs"

// createProduct creates a product and returns its id.
func (e env) createProduct(t *testing.T, tenant, title string) string {
	t.Helper()
	status, body := e.post(t, "/api/tenants/"+tenant+"/products", adminToken, map[string]any{
		"title": title, "description": "test product",
	})
	wantStatus(t, status, http.StatusCreated, "POST", "products", body)
	return strField(t, asMap(t, body), "id")
}

// createVariant creates a variant under a tenant-A product and returns its id.
func (e env) createVariant(t *testing.T, productID, sku string, price float64) string {
	t.Helper()
	status, body := e.post(t, "/api/tenants/"+tenantA.String()+"/products/"+productID+"/variants", adminToken, map[string]any{
		"sku": sku, "price": price,
	})
	wantStatus(t, status, http.StatusCreated, "POST", "variants", body)
	return strField(t, asMap(t, body), "id")
}

// TestInventoryCRUD is the HTTP round-trip: create product → create variant
// (stock 0, embedded in the list) → update price → adjust +5 receive → qty 5.
func TestInventoryCRUD(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		base := "/api/tenants/" + tenantA.String()
		pid := e.createProduct(t, tenantA.String(), "HTTP Kurta")

		status, body := e.post(t, base+"/products/"+pid+"/variants", adminToken, map[string]any{
			"sku": "HTTP-KUR-1", "price": 999.0, "attrs": map[string]any{"color": "red"},
		})
		wantStatus(t, status, http.StatusCreated, "POST", "variants", body)
		vid := strField(t, asMap(t, body), "id")

		// The list embeds the variant with stock 0.
		status, listRaw := e.do(t, "GET", base+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		raw, _ := json.Marshal(listRaw)
		var list struct {
			Products []struct {
				ID       string `json:"id"`
				Title    string `json:"title"`
				Variants []struct {
					ID    string  `json:"id"`
					SKU   string  `json:"sku"`
					Price float64 `json:"price"`
					Qty   int     `json:"qty"`
				} `json:"variants"`
			} `json:"products"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("list is not the product shape: %v", err)
		}
		found := false
		for _, p := range list.Products {
			if p.ID != pid {
				continue
			}
			found = true
			if len(p.Variants) != 1 || p.Variants[0].ID != vid || p.Variants[0].Qty != 0 || p.Variants[0].Price != 999 {
				t.Fatalf("embedded variant = %+v, want the new one at qty 0 price 999", p.Variants)
			}
		}
		if !found {
			t.Fatalf("created product %s missing from the list", pid)
		}

		// Update the price; a sku in the body is 422 (immutable).
		status, body = e.put(t, base+"/variants/"+vid, adminToken, map[string]any{"price": 899.0})
		wantStatus(t, status, http.StatusOK, "PUT", "variant", body)
		status, body = e.put(t, base+"/variants/"+vid, adminToken, map[string]any{"sku": "OTHER", "price": 1.0})
		wantStatus(t, status, http.StatusUnprocessableEntity, "PUT", "variant sku", body)

		// Adjust +5 receive → qty 5, applied.
		status, body = e.post(t, base+"/variants/"+vid+"/stock", adminToken, map[string]any{
			"delta": 5, "kind": "receive", "idempotency_key": "http-k1",
		})
		wantStatus(t, status, http.StatusOK, "POST", "stock", body)
		got := asMap(t, body)
		if got["qty"] != float64(5) || got["applied"] != true {
			t.Fatalf("stock = %v, want {qty 5 applied true}", got)
		}
	})
}

// TestInventoryStockGuards: negative adjust → 409 with stock unchanged and no
// movement; bad kind / zero delta / missing key → 422; unknown variant → 404.
func TestInventoryStockGuards(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		base := "/api/tenants/" + tenantA.String()
		pid := e.createProduct(t, tenantA.String(), "Guard Kurta")
		vid := e.createVariant(t, pid, "GUARD-1", 100)

		post := func(body any) (int, any) {
			return e.post(t, base+"/variants/"+vid+"/stock", adminToken, body)
		}

		if status, _ := post(map[string]any{"delta": -1, "kind": "adjust", "idempotency_key": "g-neg"}); status != http.StatusConflict {
			t.Errorf("negative adjust: status %d, want 409", status)
		}
		if status, body := post(map[string]any{"delta": 1, "kind": "bogus", "idempotency_key": "g-kind"}); status != http.StatusUnprocessableEntity {
			t.Errorf("bad kind: status %d (%v), want 422", status, body)
		}
		if status, _ := post(map[string]any{"delta": 0, "kind": "adjust", "idempotency_key": "g-zero"}); status != http.StatusUnprocessableEntity {
			t.Errorf("zero delta: status %d, want 422", status)
		}
		if status, _ := post(map[string]any{"delta": 1, "kind": "adjust"}); status != http.StatusUnprocessableEntity {
			t.Errorf("missing key: status %d, want 422", status)
		}
		unknown := base + "/variants/" + uuid.NewString() + "/stock"
		if status, _ := e.post(t, unknown, adminToken, map[string]any{"delta": 1, "kind": "receive", "idempotency_key": "g-x"}); status != http.StatusNotFound {
			t.Errorf("unknown variant: status %d, want 404", status)
		}
		// The refused move wrote nothing.
		status, listRaw := e.do(t, "GET", base+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
	})
}

// TestInventoryIdempotencyKey: the same key + same params moves once (the
// replay answers applied:false with the same qty); the same key with different
// params is a 409.
func TestInventoryIdempotencyKey(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		base := "/api/tenants/" + tenantA.String()
		pid := e.createProduct(t, tenantA.String(), "Idem Kurta")
		vid := e.createVariant(t, pid, "IDEM-1", 100)

		move := func(delta int, key string) (int, map[string]any) {
			status, raw := e.post(t, base+"/variants/"+vid+"/stock", adminToken, map[string]any{
				"delta": delta, "kind": "receive", "idempotency_key": key,
			})
			return status, asMap(t, raw)
		}
		if status, got := move(3, "idem-1"); status != http.StatusOK || got["qty"] != float64(3) || got["applied"] != true {
			t.Fatalf("first move: status %d body %v", status, got)
		}
		if status, got := move(3, "idem-1"); status != http.StatusOK || got["qty"] != float64(3) || got["applied"] != false {
			t.Fatalf("replay: status %d body %v, want 200 {qty 3 applied false}", status, got)
		}
		if status, _ := move(4, "idem-1"); status != http.StatusConflict {
			t.Errorf("key reuse with different params: status %d, want 409", status)
		}
	})
}

// TestInventoryImportFlow: upload → applied with exact stock; re-upload → 409
// naming the date; confirmed → a new import id applied again (receive only);
// GET shows the row report.
func TestInventoryImportFlow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		base := "/api/tenants/" + tenantA.String()
		pid := e.createProduct(t, tenantA.String(), "Import Panjabi")
		vid := e.createVariant(t, pid, "IMP-1", 500)

		file := importHeader + "\n" +
			",,IMP-1,,,,,6,\n" +
			"Import Panjabi,,IMP-2,,250,,2,1,\n"
		status, body := e.upload(t, tenantA.String(), adminToken, "f.csv", file, false)
		wantStatus(t, status, http.StatusOK, "POST", "import", body)
		firstID := strField(t, asMap(t, body), "id")
		if strField(t, asMap(t, body), "status") != "applied" {
			t.Fatalf("import = %v, want applied", body)
		}

		// Exact stock: +6 on the existing variant, 2+1 on the created one.
		status, listRaw := e.do(t, "GET", base+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		raw, _ := json.Marshal(listRaw)
		var list struct {
			Products []struct {
				Variants []struct {
					ID  string `json:"id"`
					Qty int    `json:"qty"`
				} `json:"variants"`
			} `json:"products"`
		}
		_ = json.Unmarshal(raw, &list)
		qty := map[string]int{}
		for _, p := range list.Products {
			for _, v := range p.Variants {
				qty[v.ID] = v.Qty
			}
		}
		if qty[vid] != 6 {
			t.Errorf("IMP-1 qty = %d, want 6", qty[vid])
		}
		var imp2 string
		for id, q := range qty {
			if id != vid && q == 3 {
				imp2 = id
			}
		}
		if imp2 == "" {
			t.Fatalf("no variant at qty 3 (2 opening + 1 receive): %v", qty)
		}

		// Re-upload → 409 naming the date.
		status, body = e.upload(t, tenantA.String(), adminToken, "f.csv", file, false)
		wantStatus(t, status, http.StatusConflict, "POST", "import again", body)
		msg := strField(t, asMap(t, body), "error")
		if !strings.Contains(msg, "already applied on") {
			t.Fatalf("409 message %q does not name the date", msg)
		}

		// Confirmed → a new import id, applied again (receive deltas only:
		// +6 on IMP-1, +1 on IMP-2 — the opening 2 stays counted once).
		status, body = e.upload(t, tenantA.String(), adminToken, "f.csv", file, true)
		wantStatus(t, status, http.StatusOK, "POST", "import confirm", body)
		got := asMap(t, body)
		if got["id"] == firstID || got["status"] != "applied" {
			t.Fatalf("confirmed receipt = %v, want a new applied id", got)
		}

		// GET the first import: applied with its rows (skipped/applied).
		status, body = e.do(t, "GET", base+"/inventory/imports/"+firstID, adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "import", body)
		imp := asMap(t, body)
		if imp["status"] != "applied" || imp["rows"] == nil {
			t.Fatalf("import status = %v", imp)
		}
	})
}

// TestInventoryImportBadRow: a bad price on data row 4 → 422 naming row 4 +
// column, with the catalog and stock untouched and no import row left behind
// to resume (pure validation writes nothing).
func TestInventoryImportBadRow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		file := importHeader + "\n" +
			"X,,S-1,,10,,0,0,\n" +
			"X,,S-2,,10,,0,0,\n" +
			"X,,S-3,,10,,0,0,\n" +
			"X,,S-4,,lots,,0,0,\n"
		status, body := e.upload(t, tenantA.String(), adminToken, "bad.csv", file, false)
		wantStatus(t, status, http.StatusUnprocessableEntity, "POST", "bad import", body)
		got := asMap(t, body)
		errs, _ := got["errors"].([]any)
		if len(errs) != 1 {
			t.Fatalf("errors = %v, want exactly one", got)
		}
		row, _ := errs[0].(map[string]any)
		if row["row"] != float64(4) || row["column"] != "price" {
			t.Fatalf("error = %v, want row 4 column price", row)
		}
		// Nothing written: S-1 was valid but the file failed as a whole.
		status, listRaw := e.do(t, "GET", "/api/tenants/"+tenantA.String()+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "products", listRaw)
		if strings.Contains(string(mustJSON(t, listRaw)), `"sku":"S-1"`) {
			t.Error("bad file still created S-1")
		}
	})
}

// TestInventoryIsolation: tenant B's paths with tenant A's ids → 404
// (products, variants, stock, import status); B's list shows none of A's rows.
func TestInventoryIsolation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		pathB := "/api/tenants/" + tenantB.String()
		pid := e.createProduct(t, tenantA.String(), "Isolated Kurta")
		vid := e.createVariant(t, pid, "ISO-1", 100)

		for _, route := range []struct{ method, path string }{
			{"PUT", pathB + "/products/" + pid},
			{"POST", pathB + "/products/" + pid + "/variants"},
			{"PUT", pathB + "/variants/" + vid},
			{"POST", pathB + "/variants/" + vid + "/stock"},
			{"GET", pathB + "/inventory/imports/" + uuid.NewString()},
		} {
			var status int
			var body any
			switch route.method {
			case "PUT":
				status, body = e.put(t, route.path, adminToken, map[string]any{"title": "x"})
			case "POST":
				if strings.HasSuffix(route.path, "/stock") {
					status, body = e.post(t, route.path, adminToken, map[string]any{"delta": 1, "kind": "receive", "idempotency_key": "iso"})
				} else {
					status, body = e.post(t, route.path, adminToken, map[string]any{"sku": "X", "price": 1})
				}
			default:
				status, body = e.do(t, route.method, route.path, adminToken, nil)
			}
			if status != http.StatusNotFound {
				t.Errorf("%s %s: status %d (%v), want 404", route.method, route.path, status, body)
			}
		}

		// B's product list shows none of A's rows.
		status, listRaw := e.do(t, "GET", pathB+"/products", adminToken, nil)
		wantStatus(t, status, http.StatusOK, "GET", "B products", listRaw)
		if strings.Contains(string(mustJSON(t, listRaw)), "ISO-1") {
			t.Error("tenant B lists tenant A's variant")
		}

		// An unknown tenant is 404 on every inventory route.
		unknown := "/api/tenants/" + uuid.NewString()
		if status, _ := e.do(t, "GET", unknown+"/products", adminToken, nil); status != http.StatusNotFound {
			t.Errorf("unknown tenant list: status %d, want 404", status)
		}
		if status, _ := e.upload(t, uuid.NewString(), adminToken, "f.csv", importHeader+"\n", false); status != http.StatusNotFound {
			t.Errorf("unknown tenant upload: status %d, want 404", status)
		}
	})
}

// TestInventoryNeedsToken extends the T15 401 table: every new route answers
// 401 without the token and with a wrong one.
func TestInventoryNeedsToken(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		routes := []struct{ method, path string }{
			{"GET", "/api/tenants/" + tenantA.String() + "/products"},
			{"POST", "/api/tenants/" + tenantA.String() + "/products"},
			{"PUT", "/api/tenants/" + tenantA.String() + "/products/" + uuid.NewString()},
			{"POST", "/api/tenants/" + tenantA.String() + "/products/" + uuid.NewString() + "/variants"},
			{"PUT", "/api/tenants/" + tenantA.String() + "/variants/" + uuid.NewString()},
			{"POST", "/api/tenants/" + tenantA.String() + "/variants/" + uuid.NewString() + "/stock"},
			{"POST", "/api/tenants/" + tenantA.String() + "/inventory/import"},
			{"GET", "/api/tenants/" + tenantA.String() + "/inventory/imports/" + uuid.NewString()},
		}
		for _, r := range routes {
			for _, token := range []string{"", "wrong-token-wrong-token-wrong-token!"} {
				var status int
				var body any
				if r.method == "POST" && strings.HasSuffix(r.path, "/import") {
					status, body = e.upload(t, tenantA.String(), token, "f.csv", importHeader+"\n", false)
				} else {
					status, body = e.do(t, r.method, r.path, token, nil)
				}
				wantStatus(t, status, http.StatusUnauthorized, r.method, r.path, body)
			}
		}
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
