// Console pages: inventory + agent config (T18; BUILD-PLAN §8 card T18).
// Pages on the T15/T16 APIs: the product/variant/stock table with edit and
// stock-adjust affordances, CSV upload with the per-row error report, and the
// agent-config form (every §7.4 field, repeatable payment-method and FAQ rows)
// with per-field validation errors and the version history list.
//
// Presentation only: the handlers call the same domain logic as the JSON API
// (internal/inventory, internal/agentcfg) and never duplicate it. Multipart
// parsing is the only glue repeated (a few lines). Everything is
// tenant-scoped: every page probes the path tenant first (unknown → the 404
// page that never leaks) and every product/variant write goes through
// WithTenant (foreign ids → 404). html/template auto-escaping stays ON —
// user content is never piped through safeHTML. Session-authed POSTs pass the
// T17 CSRF checks (guard/pageGuard); the stock idempotency key is generated
// per form render so a double submit replays safely.
package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/inventory"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

func registerPageRoutes(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("GET /t/{tenant}/inventory", s.pageGuard(s.serveInventory))
	mux.HandleFunc("POST /t/{tenant}/inventory/products", s.guard(s.serveProductCreate))
	mux.HandleFunc("GET /t/{tenant}/inventory/products/{id}/edit", s.pageGuard(s.serveProductEdit))
	mux.HandleFunc("POST /t/{tenant}/inventory/products/{id}", s.guard(s.serveProductUpdate))
	mux.HandleFunc("POST /t/{tenant}/inventory/products/{id}/variants", s.guard(s.serveVariantCreate))
	mux.HandleFunc("GET /t/{tenant}/inventory/variants/{id}/edit", s.pageGuard(s.serveVariantEdit))
	mux.HandleFunc("POST /t/{tenant}/inventory/variants/{id}", s.guard(s.serveVariantUpdate))
	mux.HandleFunc("POST /t/{tenant}/inventory/variants/{id}/stock", s.guard(s.serveStockAdjust))
	mux.HandleFunc("POST /t/{tenant}/inventory/import", s.guard(s.serveImportPage))
	mux.HandleFunc("GET /t/{tenant}/config", s.pageGuard(s.serveConfig))
	mux.HandleFunc("POST /t/{tenant}/config", s.guard(s.serveConfigSave))
	mux.HandleFunc("GET /t/{tenant}/config/pm-row", s.pageGuard(s.servePMRow))
	mux.HandleFunc("GET /t/{tenant}/config/faq-row", s.pageGuard(s.serveFAQRow))
	mux.HandleFunc("GET /t/{tenant}/config/kw-row", s.pageGuard(s.serveKWRow))
	mux.HandleFunc("GET /t/{tenant}/config/banned-row", s.pageGuard(s.serveBannedRow))
}

// pageDone answers a successful page POST: HTMX requests get the HX-Redirect
// header (the pattern of serveNewCustomer); plain form posts follow the 303.
func (s *Server) pageDone(w http.ResponseWriter, r *http.Request, loc string) {
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", loc)
		writeJSON(w, http.StatusOK, struct {
			Redirect string `json:"redirect"`
		}{loc})
		return
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// freshKey mints one idempotency key (the stock form embeds a random value per
// render, so a double submit replays with applied:false instead of moving
// stock twice).
func freshKey() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return uuid.NewString()
	}
	return hex.EncodeToString(raw[:])
}

// --- inventory page ---

// invVariantRow is one variant row for the template (money as plain strings
// so the form round-trips what the merchant typed).
type invVariantRow struct {
	ID        string
	SKU       string
	Attrs     string
	Price     string
	SalePrice string
	Window    string
	Qty       int
	StockKey  string
}

// invProductRow is one product with its variants embedded.
type invProductRow struct {
	ID          string
	Title       string
	Description string
	Specs       string
	Variants    []invVariantRow
}

func fmtMoney(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

func fmtWindow(w *inventory.SaleWindow) string {
	if w == nil {
		return ""
	}
	start, end := "", ""
	if w.Start != nil {
		start = w.Start.UTC().Format("2006-01-02")
	}
	if w.End != nil {
		end = w.End.UTC().Format("2006-01-02")
	}
	switch {
	case start != "" && end != "":
		return start + " → " + end
	case start != "":
		return "from " + start
	case end != "":
		return "until " + end
	}
	return ""
}

// loadInventory reads the tenant's catalog for the page (probe first: unknown
// tenant is the 404 page, never a leak).
func (s *Server) loadInventory(ctx context.Context, tenant uuid.UUID) ([]invProductRow, error) {
	var views []inventory.ProductView
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		var err error
		views, err = inventory.ListCatalog(ctx, tx, tenant)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]invProductRow, 0, len(views))
	for _, p := range views {
		row := invProductRow{ID: p.ID.String(), Title: p.Title, Description: p.Description, Specs: string(p.Specs)}
		for _, v := range p.Variants {
			attrs := string(v.Attrs)
			if attrs == "" {
				attrs = "{}"
			}
			row.Variants = append(row.Variants, invVariantRow{
				ID: v.ID.String(), SKU: v.SKU, Attrs: attrs,
				Price: fmtMoney(v.Price), SalePrice: fmtMoney(v.SalePrice),
				Window: fmtWindow(v.Window), Qty: v.Qty, StockKey: freshKey(),
			})
		}
		out = append(out, row)
	}
	return out, nil
}

// invForm carries the preserved inputs + errors for one inventory re-render.
type invForm struct {
	Error          string            // page-level banner (update paths)
	ProductErr     string            // product-create field error (inside its form)
	StockErrors    map[string]string // variant id → field error beside its form
	VariantProduct string            // product id whose variant form failed
	VariantErr     string            // variant-create field error
	UpdateErr      string            // product/variant update error (inside the product card)
	Values         map[string]string // preserved inputs (title/description/specs/sku/price/...)
	ImportErrors   []inventory.RowError
	ImportNotice   string
	AlreadyApplied string
	ConfirmChecked bool
}

// serveInventory renders GET /t/{tenant}/inventory.
func (s *Server) serveInventory(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	products, err := s.loadInventory(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	data := map[string]any{
		"TenantID": tenant.String(), "TenantName": name,
		"Products": products, "Form": &invForm{Values: map[string]string{}},
	}
	if n := r.URL.Query().Get("notice"); n != "" {
		data["Notice"] = inventoryNotice(n)
	}
	s.renderPage(w, "page-inventory", http.StatusOK, data)
}

// inventoryNotice maps the ?notice= key (unknown keys render nothing — the
// value never reaches the page raw).
func inventoryNotice(key string) string {
	switch key {
	case "product-created":
		return "Product created."
	case "variant-created":
		return "Variant created — its stock starts at 0."
	case "stock-adjusted":
		return "Stock adjusted."
	case "import-applied":
		return "Import applied."
	case "config-saved":
		return "Config saved."
	}
	return ""
}

// renderInventory re-renders the page with the form's errors (422/409).
func (s *Server) renderInventory(w http.ResponseWriter, r *http.Request, tenant uuid.UUID, name string, status int, form *invForm) {
	products, err := s.loadInventory(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	if form.Values == nil {
		form.Values = map[string]string{}
	}
	if form.StockErrors == nil {
		form.StockErrors = map[string]string{}
	}
	s.renderPage(w, "page-inventory", status, map[string]any{
		"TenantID": tenant.String(), "TenantName": name,
		"Products": products, "Form": form,
	})
}

// invWrite opens the tenant-scoped write transaction for an inventory page
// POST (unknown tenant → the 404 page). The caller commits on success.
func (s *Server) invWrite(w http.ResponseWriter, r *http.Request, tenant uuid.UUID) (pgx.Tx, context.Context, string, bool) {
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return nil, nil, "", false
		}
		s.fail(w, err)
		return nil, nil, "", false
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.fail(w, err)
		return nil, nil, "", false
	}
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		tx.Rollback(ctx)
		s.fail(w, err)
		return nil, nil, "", false
	}
	return tx, ctx, name, true
}

// serveProductCreate handles POST .../inventory/products (title required).
func (s *Server) serveProductCreate(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	desc := strings.TrimSpace(r.FormValue("description"))
	specs := json.RawMessage(strings.TrimSpace(r.FormValue("specs")))
	form := &invForm{Values: map[string]string{
		"title": title, "description": desc, "specs": string(specs),
	}}
	tx, ctx, name, ok := s.invWrite(w, r, tenant)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	id, err := inventory.CreateProduct(ctx, tx, tenant, title, desc, specs)
	if err != nil {
		switch {
		case errors.Is(err, inventory.ErrNoTitle):
			form.ProductErr = "title is required"
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		case errors.Is(err, inventory.ErrBadSpecs):
			form.ProductErr = "specs must be valid JSON"
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		default:
			s.fail(w, err)
		}
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("console: product created", "tenant_id", tenant, "product_id", id)
	s.pageDone(w, r, "/t/"+tenant.String()+"/inventory?notice=product-created")
}

// serveVariantCreate handles POST .../products/{id}/variants: a new variant
// gets its stock_levels row at qty 0 (the page says so).
func (s *Server) serveVariantCreate(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	productID, ok := idParam(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	sku := strings.TrimSpace(r.FormValue("sku"))
	attrs := json.RawMessage(strings.TrimSpace(r.FormValue("attrs")))
	priceRaw := strings.TrimSpace(r.FormValue("price"))
	saleRaw := strings.TrimSpace(r.FormValue("sale_price"))
	form := &invForm{
		VariantProduct: productID.String(),
		Values: map[string]string{
			"sku": sku, "attrs": string(attrs), "price": priceRaw, "sale_price": saleRaw,
		},
	}
	fail := func(status int, msg string) {
		form.VariantErr = msg
		name, err := s.probeTenant(r.Context(), tenant)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				s.pageNotFound(w)
				return
			}
			s.fail(w, err)
			return
		}
		s.renderInventory(w, r, tenant, name, status, form)
	}
	price, err := strconv.ParseFloat(priceRaw, 64)
	if priceRaw == "" || err != nil {
		fail(http.StatusUnprocessableEntity, "price is required and must be a number")
		return
	}
	var sale *float64
	if saleRaw != "" {
		v, err := strconv.ParseFloat(saleRaw, 64)
		if err != nil {
			fail(http.StatusUnprocessableEntity, "sale_price must be a number")
			return
		}
		sale = &v
	}
	tx, ctx, name, ok := s.invWrite(w, r, tenant)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	id, err := inventory.CreateVariant(ctx, tx, tenant, productID, sku, attrs, price, sale, nil)
	if err != nil {
		switch {
		case errors.Is(err, inventory.ErrNotFound):
			s.pageNotFound(w)
		case errors.Is(err, inventory.ErrNoSKU):
			form.VariantErr = "sku is required"
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		case errors.Is(err, inventory.ErrNoPrice), errors.Is(err, inventory.ErrBadPrice):
			form.VariantErr = "price must be a finite number ≥ 0 that fits numeric(12,2)"
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		case errors.Is(err, inventory.ErrBadAttrs):
			form.VariantErr = "attrs must be a JSON object"
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		case errors.Is(err, inventory.ErrSKUExists):
			form.VariantErr = "sku already exists in this tenant"
			s.renderInventory(w, r, tenant, name, http.StatusConflict, form)
		default:
			s.fail(w, err)
		}
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("console: variant created", "tenant_id", tenant, "variant_id", id)
	s.pageDone(w, r, "/t/"+tenant.String()+"/inventory?notice=variant-created")
}

// parseDelta reads the stock form's integer delta.
func parseDelta(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}

// serveStockAdjust handles POST .../variants/{id}/stock: delta + kind
// (REQUIRED — an empty kind is a field error beside that variant's form) +
// the per-render idempotency key.
func (s *Server) serveStockAdjust(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	variantID, ok := idParam(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	deltaRaw := r.FormValue("delta")
	kind := strings.TrimSpace(r.FormValue("kind"))
	key := strings.TrimSpace(r.FormValue("idempotency_key"))
	if key == "" {
		key = freshKey()
	}
	stockErr := func(status int, msg string) {
		name, err := s.probeTenant(r.Context(), tenant)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				s.pageNotFound(w)
				return
			}
			s.fail(w, err)
			return
		}
		s.renderInventory(w, r, tenant, name, status, &invForm{
			StockErrors: map[string]string{variantID.String(): msg},
			Values:      map[string]string{},
		})
	}
	if kind == "" {
		stockErr(http.StatusUnprocessableEntity, "kind is required — pick receive, adjust or return")
		return
	}
	delta, valid := parseDelta(deltaRaw)
	if !valid {
		stockErr(http.StatusUnprocessableEntity, "delta is required and must be an integer")
		return
	}
	tx, ctx, _, ok := s.invWrite(w, r, tenant)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	qty, _, err := inventory.AdjustStock(ctx, tx, tenant, variantID, delta, kind, key,
		inventory.StockParamsHash(variantID, delta, kind))
	if err != nil {
		switch {
		case errors.Is(err, inventory.ErrNotFound):
			s.pageNotFound(w)
		case errors.Is(err, inventory.ErrInvalidKind):
			stockErr(http.StatusUnprocessableEntity, "kind must be one of receive, adjust, return")
		case errors.Is(err, inventory.ErrZeroDelta):
			stockErr(http.StatusUnprocessableEntity, "delta must be nonzero")
		case errors.Is(err, inventory.ErrBelowZero):
			stockErr(http.StatusConflict, "adjustment would take stock below zero")
		case errors.Is(err, inventory.ErrKeyConflict):
			stockErr(http.StatusConflict, "idempotency key already used with different parameters")
		case errors.Is(err, inventory.ErrNoKey), errors.Is(err, inventory.ErrDeltaRange):
			stockErr(http.StatusUnprocessableEntity, "delta is out of range")
		default:
			s.fail(w, err)
		}
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("console: stock adjusted", "tenant_id", tenant, "variant_id", variantID, "qty", qty)
	s.pageDone(w, r, "/t/"+tenant.String()+"/inventory?notice=stock-adjusted")
}

// serveProductUpdate handles POST .../inventory/products/{id} (title,
// description, specs — blank leaves the stored value, the T16 rule).
func (s *Server) serveProductUpdate(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	desc := strings.TrimSpace(r.FormValue("description"))
	specs := json.RawMessage(strings.TrimSpace(r.FormValue("specs")))
	tx, ctx, name, ok := s.invWrite(w, r, tenant)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	if err := inventory.UpdateProduct(ctx, tx, tenant, id, title, desc, specs); err != nil {
		switch {
		case errors.Is(err, inventory.ErrNotFound):
			s.pageNotFound(w)
		case errors.Is(err, inventory.ErrBadSpecs):
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity,
				&invForm{UpdateErr: "specs must be valid JSON", Values: map[string]string{}})
		default:
			s.fail(w, err)
		}
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	s.pageDone(w, r, "/t/"+tenant.String()+"/inventory")
}

// serveVariantUpdate handles POST .../inventory/variants/{id} (attrs, price,
// sale_price — explicit empty sale_price clears it).
func (s *Server) serveVariantUpdate(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	upd := inventory.VariantUpdate{Attrs: json.RawMessage(strings.TrimSpace(r.FormValue("attrs")))}
	if raw := strings.TrimSpace(r.FormValue("price")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			name, perr := s.probeTenant(r.Context(), tenant)
			if perr != nil {
				s.fail(w, perr)
				return
			}
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity,
				&invForm{UpdateErr: "price must be a number", Values: map[string]string{}})
			return
		}
		upd.Price = &v
	}
	if raw := strings.TrimSpace(r.FormValue("sale_price")); raw == "" && r.Form.Has("sale_price") {
		upd.ClearSalePrice = true
	} else if raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			name, perr := s.probeTenant(r.Context(), tenant)
			if perr != nil {
				s.fail(w, perr)
				return
			}
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity,
				&invForm{UpdateErr: "sale_price must be a number", Values: map[string]string{}})
			return
		}
		upd.SalePrice = &v
	}
	tx, ctx, _, ok := s.invWrite(w, r, tenant)
	if !ok {
		return
	}
	defer tx.Rollback(ctx)
	if err := inventory.UpdateVariant(ctx, tx, tenant, id, upd); err != nil {
		switch {
		case errors.Is(err, inventory.ErrNotFound):
			s.pageNotFound(w)
		case errors.Is(err, inventory.ErrBadPrice):
			name, _ := s.probeTenant(r.Context(), tenant)
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity,
				&invForm{UpdateErr: "price must be a finite number ≥ 0 that fits numeric(12,2)", Values: map[string]string{}})
		case errors.Is(err, inventory.ErrBadAttrs):
			name, _ := s.probeTenant(r.Context(), tenant)
			s.renderInventory(w, r, tenant, name, http.StatusUnprocessableEntity,
				&invForm{UpdateErr: "attrs must be a JSON object", Values: map[string]string{}})
		default:
			s.fail(w, err)
		}
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	s.pageDone(w, r, "/t/"+tenant.String()+"/inventory")
}

// serveProductEdit renders the product edit form fragment (HTMX swaps it into
// the row).
func (s *Server) serveProductEdit(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	var row invProductRow
	found := false
	products, err := s.loadInventory(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, p := range products {
		if p.ID == id.String() {
			row = p
			found = true
		}
	}
	if !found {
		s.dbErr(w, pgx.ErrNoRows)
		return
	}
	s.renderFragment(w, "inv-product-edit", map[string]any{"TenantID": tenant.String(), "Product": row})
}

// serveVariantEdit renders the variant edit form fragment.
func (s *Server) serveVariantEdit(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	var row invVariantRow
	found := false
	products, err := s.loadInventory(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	pid := ""
outer:
	for _, p := range products {
		for _, v := range p.Variants {
			if v.ID == id.String() {
				row = v
				pid = p.ID
				found = true
				break outer
			}
		}
	}
	if !found {
		s.dbErr(w, pgx.ErrNoRows)
		return
	}
	s.renderFragment(w, "inv-variant-edit", map[string]any{"TenantID": tenant.String(), "ProductID": pid, "Variant": row})
}

// readUploadFile extracts the "file" part of a multipart upload (the same
// shape the JSON import endpoint takes).
func readUploadFile(r *http.Request) (data []byte, filename string, confirm bool, err error) {
	if v := r.URL.Query().Get("confirm_new_receipt"); v != "" {
		c, cerr := strconv.ParseBool(v)
		if cerr != nil {
			return nil, "", false, fmt.Errorf("confirm_new_receipt must be true or false")
		}
		confirm = c
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, "", false, fmt.Errorf(`request must be multipart with a file field`)
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", false, fmt.Errorf("unreadable multipart body: %w", err)
		}
		switch part.FormName() {
		case "file":
			if data != nil {
				continue
			}
			filename = part.FileName()
			data, err = io.ReadAll(io.LimitReader(part, maxImportBytes+1))
			if err != nil {
				return nil, "", false, err
			}
		case "confirm_new_receipt":
			raw, _ := io.ReadAll(io.LimitReader(part, 16))
			v := strings.TrimSpace(string(raw))
			if v == "" || v == "on" {
				confirm = true
			} else if c, cerr := strconv.ParseBool(v); cerr == nil {
				confirm = confirm || c
			}
		}
	}
	if data == nil {
		return nil, "", false, fmt.Errorf(`multipart body needs a "file" field`)
	}
	if len(data) > maxImportBytes {
		return nil, "", false, fmt.Errorf("file exceeds 5 MiB")
	}
	return data, filename, confirm, nil
}

// serveImportPage handles POST .../inventory/import: 422 re-renders the page
// with the per-row error report (row, column, message); a finished re-upload
// re-renders the "already applied on <date>" message with the
// confirm-as-new-receipt box checked; success shows the import status.
func (s *Server) serveImportPage(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	fail := func(status int, form *invForm) {
		s.renderInventory(w, r, tenant, name, status, form)
	}
	data, filename, confirm, err := readUploadFile(r)
	if err != nil {
		fail(http.StatusBadRequest, &invForm{Error: err.Error(), Values: map[string]string{}})
		return
	}
	res, err := inventory.UploadImport(r.Context(), s.pool, tenant, filename, data, confirm, inventory.ApplyOptions{})
	switch {
	case err == nil:
		notice := "Import " + res.ImportID.String()[:8] + "… applied (" + res.Status + ")."
		s.log.Info("console: import applied", "tenant_id", tenant, "import_id", res.ImportID)
		s.renderInventory(w, r, tenant, name, http.StatusOK, &invForm{
			ImportNotice: notice, Values: map[string]string{},
		})
		return
	default:
		var verr *inventory.ValidationError
		var applied *inventory.AlreadyAppliedError
		switch {
		case errors.Is(err, inventory.ErrUnknownTenant):
			s.pageNotFound(w)
		case errors.As(err, &verr):
			fail(http.StatusUnprocessableEntity, &invForm{
				Error:        "Import validation failed — nothing was written.",
				ImportErrors: verr.Rows, Values: map[string]string{},
			})
		case errors.As(err, &applied):
			msg := "File already applied"
			if !applied.AppliedAt.IsZero() {
				msg += " on " + applied.AppliedAt.Format("2006-01-02")
			}
			msg += " — tick confirm-as-new-receipt and upload again to apply it as a fresh receipt."
			fail(http.StatusConflict, &invForm{
				AlreadyApplied: msg, ConfirmChecked: true, Values: map[string]string{},
			})
		default:
			s.fail(w, err)
		}
	}
}

// --- agent config page ---

// configForm is the template's form model: submitted values (strings, so even
// invalid inputs survive a re-render), per-field errors, the expected/active
// versions and the history list.
type configForm struct {
	V               map[string]string
	PaymentMethods  []map[string]string
	FAQs            []map[string]string
	Keywords        []string
	Banned          []string
	Required        map[string]bool
	ExpectedVersion int
	ActiveVersion   int
	Versions        []versionOut
	Errors          map[string]string
	Conflict        bool
	ConflictVersion int
	Notice          string
}

// Err returns the field's error ("" when the field is clean) for the template.
func (f *configForm) Err(field string) string {
	if f == nil {
		return ""
	}
	return f.Errors[field]
}

// scalarFields is every §7.4 scalar form field by its validation path.
var scalarFields = []string{
	"agent.name", "agent.disclosure", "agent.tone", "agent.emoji", "agent.language",
	"agent.greeting", "agent.max_reply_chars",
	"business.store_name", "business.about", "business.hours", "business.service_area",
	"business.delivery_time",
	"commerce.delivery_charge.flat", "commerce.max_qty_per_order",
	"knowledge.policies.returns", "knowledge.policies.exchange", "knowledge.policies.warranty",
	"handover.message", "handover.quiet_minutes",
	"guardrails.unknown_answer",
}

// formFromConfig builds the form model from a stored config (a GET render).
func formFromConfig(cfg agentcfg.Config, active int, versions []versionOut) *configForm {
	f := &configForm{
		V: map[string]string{}, Required: map[string]bool{},
		ExpectedVersion: active, ActiveVersion: active, Versions: versions,
		Errors: map[string]string{},
	}
	f.V["agent.name"] = cfg.Agent.Name
	f.V["agent.disclosure"] = cfg.Agent.Disclosure
	f.V["agent.tone"] = cfg.Agent.Tone
	f.V["agent.emoji"] = cfg.Agent.Emoji
	f.V["agent.language"] = cfg.Agent.Language
	f.V["agent.greeting"] = cfg.Agent.Greeting
	f.V["agent.max_reply_chars"] = strconv.Itoa(cfg.Agent.MaxReplyChars)
	f.V["business.store_name"] = cfg.Business.StoreName
	f.V["business.about"] = cfg.Business.About
	f.V["business.hours"] = cfg.Business.Hours
	f.V["business.service_area"] = cfg.Business.ServiceArea
	f.V["business.delivery_time"] = cfg.Business.DeliveryTime
	f.V["commerce.delivery_charge.flat"] = strconv.Itoa(cfg.Commerce.DeliveryCharge.Flat)
	f.V["commerce.max_qty_per_order"] = strconv.Itoa(cfg.Commerce.MaxQtyPerOrder)
	f.V["knowledge.policies.returns"] = cfg.Knowledge.Policies.Returns
	f.V["knowledge.policies.exchange"] = cfg.Knowledge.Policies.Exchange
	f.V["knowledge.policies.warranty"] = cfg.Knowledge.Policies.Warranty
	f.V["handover.message"] = cfg.Handover.Message
	f.V["handover.quiet_minutes"] = strconv.Itoa(cfg.Handover.QuietMinutes)
	f.V["guardrails.unknown_answer"] = cfg.Guardrails.UnknownAnswer
	for _, pm := range cfg.Commerce.PaymentMethods {
		f.PaymentMethods = append(f.PaymentMethods, map[string]string{
			"method": pm.Method, "prepay": pm.Prepay, "instructions": pm.Instructions,
		})
	}
	for _, item := range cfg.Knowledge.FAQ {
		f.FAQs = append(f.FAQs, map[string]string{"q": item.Q, "a": item.A})
	}
	f.Keywords = append([]string{}, cfg.Handover.Keywords...)
	f.Banned = append([]string{}, cfg.Guardrails.BannedTopics...)
	for _, req := range cfg.Commerce.RequiredFields {
		f.Required[req] = true
	}
	return f
}

// formFromRequest builds the form model from the submitted form (an error
// re-render keeps every submitted value intact, even the invalid ones).
func formFromRequest(r *http.Request, expected, active int, versions []versionOut) *configForm {
	f := &configForm{
		V: map[string]string{}, Required: map[string]bool{},
		ExpectedVersion: expected, ActiveVersion: active, Versions: versions,
		Errors: map[string]string{},
	}
	for _, field := range scalarFields {
		f.V[field] = strings.TrimSpace(r.FormValue(field))
	}
	// Repeatable payment-method rows: indexed field paths that match the
	// validation errors (commerce.payment_methods[i].method), so each error
	// lands beside its row. The scan tolerates gaps (the merchant may have
	// removed a middle row client-side).
	for i := 0; i <= 64; i++ {
		base := "commerce.payment_methods[" + strconv.Itoa(i) + "]."
		method, prepay, instr := r.FormValue(base+"method"), r.FormValue(base+"prepay"), r.FormValue(base+"instructions")
		if method == "" && prepay == "" && instr == "" {
			continue
		}
		f.PaymentMethods = append(f.PaymentMethods, map[string]string{
			"method": method, "prepay": prepay, "instructions": instr,
		})
	}
	if len(f.PaymentMethods) == 0 {
		// Keep one empty row so the "at least one" error has a row to sit
		// beside.
		f.PaymentMethods = append(f.PaymentMethods, map[string]string{"method": "", "prepay": "", "instructions": ""})
	}
	for i := 0; i <= 64; i++ {
		base := "knowledge.faq[" + strconv.Itoa(i) + "]."
		q, a := r.FormValue(base+"q"), r.FormValue(base+"a")
		if q == "" && a == "" {
			continue
		}
		f.FAQs = append(f.FAQs, map[string]string{"q": q, "a": a})
	}
	for _, kw := range r.Form["handover.keywords"] {
		if strings.TrimSpace(kw) != "" {
			f.Keywords = append(f.Keywords, kw)
		}
	}
	for _, t := range r.Form["guardrails.banned_topics"] {
		if strings.TrimSpace(t) != "" {
			f.Banned = append(f.Banned, t)
		}
	}
	for _, req := range r.Form["commerce.required_fields"] {
		f.Required[req] = true
	}
	return f
}

// configDocFromRequest builds the JSON document from the submitted form. Int
// fields that do not parse become field errors (the value never reaches the
// domain as a wrong number).
func configDocFromRequest(r *http.Request) (json.RawMessage, agentcfg.ValidationErrors) {
	var errs agentcfg.ValidationErrors
	getInt := func(field string) int {
		raw := strings.TrimSpace(r.FormValue(field))
		if raw == "" {
			errs = append(errs, agentcfg.ValidationError{Field: field, Message: "must be an integer"})
			return 0
		}
		n, err := strconv.Atoi(raw)
		if err != nil {
			errs = append(errs, agentcfg.ValidationError{Field: field, Message: "must be an integer"})
			return 0
		}
		return n
	}
	var methods []any
	for i := 0; i <= 64; i++ {
		base := "commerce.payment_methods[" + strconv.Itoa(i) + "]."
		method, prepay, instr := r.FormValue(base+"method"), r.FormValue(base+"prepay"), r.FormValue(base+"instructions")
		if method == "" && prepay == "" && instr == "" {
			continue
		}
		methods = append(methods, map[string]any{"method": method, "prepay": prepay, "instructions": instr})
	}
	if methods == nil {
		methods = []any{}
	}
	var faq []any
	for i := 0; i <= 64; i++ {
		base := "knowledge.faq[" + strconv.Itoa(i) + "]."
		q, a := r.FormValue(base+"q"), r.FormValue(base+"a")
		if q == "" && a == "" {
			continue
		}
		faq = append(faq, map[string]any{"q": q, "a": a})
	}
	if faq == nil {
		faq = []any{}
	}
	filtered := func(vals []string) []any {
		out := []any{}
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				out = append(out, v)
			}
		}
		return out
	}
	required := []any{}
	for _, req := range r.Form["commerce.required_fields"] {
		required = append(required, req)
	}
	doc := map[string]any{
		"schema": 1,
		"agent": map[string]any{
			"name": r.FormValue("agent.name"), "disclosure": r.FormValue("agent.disclosure"),
			"tone": r.FormValue("agent.tone"), "emoji": r.FormValue("agent.emoji"),
			"language": r.FormValue("agent.language"), "greeting": r.FormValue("agent.greeting"),
			"max_reply_chars": getInt("agent.max_reply_chars"),
		},
		"business": map[string]any{
			"store_name": r.FormValue("business.store_name"), "about": r.FormValue("business.about"),
			"hours": r.FormValue("business.hours"), "service_area": r.FormValue("business.service_area"),
			"delivery_time": r.FormValue("business.delivery_time"),
		},
		"commerce": map[string]any{
			"payment_methods":   methods,
			"delivery_charge":   map[string]any{"flat": getInt("commerce.delivery_charge.flat")},
			"max_qty_per_order": getInt("commerce.max_qty_per_order"),
			"required_fields":   required,
		},
		"knowledge": map[string]any{
			"policies": map[string]any{
				"returns":  r.FormValue("knowledge.policies.returns"),
				"exchange": r.FormValue("knowledge.policies.exchange"),
				"warranty": r.FormValue("knowledge.policies.warranty"),
			},
			"faq": faq,
		},
		"handover": map[string]any{
			"keywords":      filtered(r.Form["handover.keywords"]),
			"message":       r.FormValue("handover.message"),
			"quiet_minutes": getInt("handover.quiet_minutes"),
		},
		"guardrails": map[string]any{
			"banned_topics":  filtered(r.Form["guardrails.banned_topics"]),
			"unknown_answer": r.FormValue("guardrails.unknown_answer"),
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		errs = append(errs, agentcfg.ValidationError{Field: "", Message: "could not encode the form: " + err.Error()})
		return nil, errs
	}
	return raw, errs
}

// loadConfigVersions reads the history list (newest first) for the page.
func (s *Server) loadConfigVersions(ctx context.Context, tenant uuid.UUID) ([]versionOut, int32, error) {
	var out []versionOut
	var active int32
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		q := db.New(tx)
		v, err := q.GetActiveConfigVersion(ctx, tenant)
		if err != nil {
			return err
		}
		active = v
		rows, err := q.ListConfigVersions(ctx, tenant)
		if err != nil {
			return err
		}
		for _, row := range rows {
			out = append(out, versionOut{Version: row.Version, CreatedAt: row.CreatedAt.Time, CreatedBy: row.CreatedBy})
		}
		return nil
	})
	return out, active, err
}

// loadActiveConfig reads the tenant's active config document for the page.
func (s *Server) loadActiveConfig(ctx context.Context, tenant uuid.UUID) (agentcfg.Config, int32, error) {
	var cfg agentcfg.Config
	var active int32
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		q := db.New(tx)
		v, err := q.GetActiveConfigVersion(ctx, tenant)
		if err != nil {
			return err
		}
		active = v
		row, err := q.GetConfigVersion(ctx, db.GetConfigVersionParams{TenantID: tenant, Version: v})
		if err != nil {
			return err
		}
		c, verrs, err := agentcfg.Decode(row.Config)
		if err != nil {
			return err
		}
		if len(verrs) > 0 {
			return fmt.Errorf("stored config is invalid: %w", verrs)
		}
		cfg = c
		return nil
	})
	return cfg, active, err
}

// serveConfig renders GET /t/{tenant}/config: the full §7.4 form, the version
// history beside it, and the pin notice.
func (s *Server) serveConfig(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	cfg, _, err := s.loadActiveConfig(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	versions, active, err := s.loadConfigVersions(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	form := formFromConfig(cfg, int(active), versions)
	if n := r.URL.Query().Get("notice"); n == "saved" {
		form.Notice = "Saved as version " + strconv.Itoa(int(active)) + "."
	}
	s.renderPage(w, "page-config", http.StatusOK, map[string]any{
		"TenantID": tenant.String(), "TenantName": name, "Form": form,
	})
}

// renderConfig re-renders the form with errors (422) or the conflict banner
// (409), the submitted values intact.
func (s *Server) renderConfig(w http.ResponseWriter, r *http.Request, tenant uuid.UUID, name string, status int, form *configForm) {
	versions, active, err := s.loadConfigVersions(r.Context(), tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	form.Versions = versions
	form.ActiveVersion = int(active)
	s.renderPage(w, "page-config", status, map[string]any{
		"TenantID": tenant.String(), "TenantName": name, "Form": form,
	})
}

// firstErrors keeps the first message per field (an int parse failure and the
// range rule must not fight over one line).
func firstErrors(errs agentcfg.ValidationErrors) map[string]string {
	out := map[string]string{}
	for _, e := range errs {
		if _, seen := out[e.Field]; !seen {
			out[e.Field] = e.Message
		}
	}
	return out
}

// serveConfigSave handles POST /t/{tenant}/config: 422 re-renders the form
// with the submitted values intact and each error beside its field; 409
// re-renders with the conflict banner ("someone else saved version N — your
// edits are preserved below; save again") and nothing written.
func (s *Server) serveConfigSave(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form body", nil)
		return
	}
	expected, err := strconv.Atoi(strings.TrimSpace(r.FormValue("expected_version")))
	if err != nil || expected < 0 {
		writeErr(w, http.StatusBadRequest, "expected_version must be a non-negative integer", nil)
		return
	}
	versions, active, err := s.loadConfigVersions(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	form := formFromRequest(r, expected, int(active), versions)
	raw, parseErrs := configDocFromRequest(r)
	if len(parseErrs) > 0 {
		form.Errors = firstErrors(parseErrs)
		s.renderConfig(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		return
	}
	cfg, verrs, err := agentcfg.Decode(raw)
	if err != nil {
		form.Errors = map[string]string{"": err.Error()}
		s.renderConfig(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		return
	}
	if len(verrs) > 0 {
		form.Errors = firstErrors(verrs)
		s.renderConfig(w, r, tenant, name, http.StatusUnprocessableEntity, form)
		return
	}
	var newVersion int
	err = pgx.BeginFunc(r.Context(), s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(r.Context(), tx, tenant); err != nil {
			return err
		}
		v, err := agentcfg.Save(r.Context(), tx, tenant, expected, cfg, createdBy(r))
		if err != nil {
			return err
		}
		newVersion = v
		return nil
	})
	if err != nil {
		if errors.Is(err, agentcfg.ErrConflict) {
			form.Conflict = true
			form.ConflictVersion = int(active)
			// Point the hidden field at the new active version: the
			// merchant's edits are preserved above, and saving again lands
			// on the version they just reviewed.
			form.ExpectedVersion = int(active)
			s.renderConfig(w, r, tenant, name, http.StatusConflict, form)
			return
		}
		// A save that fails validation inside Encode cannot happen (Decode
		// already passed), so anything else is a server problem.
		var verrs agentcfg.ValidationErrors
		if errors.As(err, &verrs) {
			form.Errors = firstErrors(verrs)
			s.renderConfig(w, r, tenant, name, http.StatusUnprocessableEntity, form)
			return
		}
		s.fail(w, err)
		return
	}
	s.log.Info("console: config saved", "tenant_id", tenant, "version", newVersion)
	s.pageDone(w, r, "/t/"+tenant.String()+"/config?notice=saved")
}

// serveKWRow renders one blank handover-keyword input (HTMX appends it).
func (s *Server) serveKWRow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	s.renderFragment(w, "config-kw-row", map[string]any{})
}

// serveBannedRow renders one blank banned-topic input (HTMX appends it).
func (s *Server) serveBannedRow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	s.renderFragment(w, "config-banned-row", map[string]any{})
}
func rowIndex(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("index"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// servePMRow renders one blank payment-method row (HTMX appends it).
func (s *Server) servePMRow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	s.renderFragment(w, "config-pm-row", map[string]any{"Index": rowIndex(r)})
}

// serveFAQRow renders one blank FAQ row (HTMX appends it).
func (s *Server) serveFAQRow(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	s.renderFragment(w, "config-faq-row", map[string]any{"Index": rowIndex(r)})
}
