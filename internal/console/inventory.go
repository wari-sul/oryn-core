// Inventory admin API (T16; BUILD-PLAN §8 card T16): product/variant CRUD,
// manual stock adjustments and the CSV import, under /api/tenants/{tenant}/
// with the existing bearer guard, WithTenant scoping and the 404-on-foreign
// rule (an RLS'd empty read is the 404 — a tenant path that finds nothing is
// indistinguishable from a nonexistent tenant, and never leaks).
//
// HTTP shapes (thin over internal/inventory, which owns the guarantees):
//   - GET products → {"products": [{id, title, description, specs,
//     variants: [{id, product_id, sku, attrs, price, sale_price, sale_window,
//     qty}]}]} (products with their variants embedded).
//   - POST products {title, description?, specs?} → 201 {id}.
//   - PUT products/{id} {title?, description?, specs?} — blank/missing leaves
//     the stored value unchanged (never clears, Sprint 1 rule).
//   - POST products/{id}/variants {sku, attrs?, price, sale_price?,
//     sale_window?} → 201 {id} (the stock_levels row starts at 0).
//   - PUT variants/{id} {attrs?, price?, sale_price?, sale_window?...} — a
//     "sku" key in the body is 422 (sku is immutable); explicit null clears
//     sale_price / sale_window, blank/missing leaves them unchanged.
//   - POST variants/{id}/stock {delta, kind, idempotency_key} → {qty,
//     applied}: 409 when the move would go below zero, 409 when the key was
//     already used with different parameters (same key + same params replays
//     with applied:false).
//   - POST inventory/import (multipart, field "file",
//     ?confirm_new_receipt=true) → 200 {id, status, applied_at}; 422 with
//     {errors: [{row, column, message}]} on any bad row (data rows are
//     1-based, the header line is not counted; row 0 is a file-level error);
//     409 "already applied on <date>" on a finished re-upload.
//   - GET inventory/imports/{id} → the import with its row report.
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/inventory"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// maxImportBytes caps one CSV upload (5 MiB — merchant spreadsheets, not bulk
// dumps; over it is a 413, not a truncated read).
const maxImportBytes = 5 << 20

func registerInventoryRoutes(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("GET /api/tenants/{tenant}/products", s.guard(s.listProducts))
	mux.HandleFunc("POST /api/tenants/{tenant}/products", s.guard(s.createProduct))
	mux.HandleFunc("PUT /api/tenants/{tenant}/products/{id}", s.guard(s.updateProduct))
	mux.HandleFunc("POST /api/tenants/{tenant}/products/{id}/variants", s.guard(s.createVariant))
	mux.HandleFunc("PUT /api/tenants/{tenant}/variants/{id}", s.guard(s.updateVariant))
	mux.HandleFunc("POST /api/tenants/{tenant}/variants/{id}/stock", s.guard(s.adjustStock))
	mux.HandleFunc("POST /api/tenants/{tenant}/inventory/import", s.guard(s.uploadImport))
	mux.HandleFunc("GET /api/tenants/{tenant}/inventory/imports/{id}", s.guard(s.getImport))
}

// idParam parses an {id} path value; a malformed uuid is a 400 before any
// query runs.
func idParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path id is not a uuid", nil)
		return uuid.Nil, false
	}
	return id, true
}

// invErr maps the inventory domain errors to status codes (404/409/422;
// anything else is a logged 500). The message names the resource so a
// merchant can tell which id failed.
func (s *Server) invErr(w http.ResponseWriter, err error, resource string) {
	switch {
	case errors.Is(err, inventory.ErrNotFound):
		writeErr(w, http.StatusNotFound, "no such "+resource, nil)
	case errors.Is(err, inventory.ErrBelowZero):
		writeErr(w, http.StatusConflict, "adjustment would take stock below zero", nil)
	case errors.Is(err, inventory.ErrKeyConflict):
		writeErr(w, http.StatusConflict, "idempotency key already used with different parameters", nil)
	case errors.Is(err, inventory.ErrSKUExists):
		writeErr(w, http.StatusConflict, "sku already exists in this tenant", nil)
	case errors.Is(err, inventory.ErrInvalidKind):
		writeErr(w, http.StatusUnprocessableEntity, "kind must be one of receive, adjust, return", nil)
	case errors.Is(err, inventory.ErrZeroDelta):
		writeErr(w, http.StatusUnprocessableEntity, "delta must be nonzero", nil)
	case errors.Is(err, inventory.ErrNoTitle):
		writeErr(w, http.StatusUnprocessableEntity, "title is required", nil)
	case errors.Is(err, inventory.ErrNoSKU):
		writeErr(w, http.StatusUnprocessableEntity, "sku is required", nil)
	case errors.Is(err, inventory.ErrNoPrice):
		writeErr(w, http.StatusUnprocessableEntity, "price is required and must be >= 0", nil)
	case errors.Is(err, inventory.ErrBadPrice):
		writeErr(w, http.StatusUnprocessableEntity, "price must be a finite number >= 0 that fits numeric(12,2)", nil)
	case errors.Is(err, inventory.ErrBadAttrs):
		writeErr(w, http.StatusUnprocessableEntity, "attrs must be a JSON object", nil)
	case errors.Is(err, inventory.ErrBadSpecs):
		writeErr(w, http.StatusUnprocessableEntity, "specs must be valid JSON", nil)
	case errors.Is(err, inventory.ErrBadSaleRange):
		writeErr(w, http.StatusUnprocessableEntity, "sale window start must be before end", nil)
	case errors.Is(err, inventory.ErrNoKey):
		writeErr(w, http.StatusUnprocessableEntity, "idempotency_key is required", nil)
	case errors.Is(err, inventory.ErrDeltaRange):
		writeErr(w, http.StatusUnprocessableEntity, "delta is out of range", nil)
	default:
		s.fail(w, err)
	}
}

// scoped runs fn in one WithTenant transaction (commit on success) for the
// single-tx CRUD and adjust calls. The tenant itself is probed first (the
// tenant_settings row every tenant has): an unknown tenant is a 404 before
// any write is judged — without the probe, an insert under a bogus tenant
// would die on the FK instead of answering 404.
func (s *Server) scoped(w http.ResponseWriter, r *http.Request, tenant uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) bool {
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.fail(w, err)
		return false
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		s.fail(w, err)
		return false
	}
	if _, err := db.New(tx).GetActiveConfigVersion(ctx, tenant); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "no such tenant", nil)
		} else {
			s.fail(w, err)
		}
		return false
	}
	if err := fn(ctx, tx); err != nil {
		return false
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return false
	}
	return true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body too large", nil)
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeErr(w, http.StatusBadRequest, "request body must be JSON: "+err.Error(), nil)
		return false
	}
	return true
}

// --- JSON views (money as numbers, NULLs as null, sale windows as ranges) ---

type saleWindowOut struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
}

func windowJSON(w *inventory.SaleWindow) *saleWindowOut {
	if w == nil || (w.Start == nil && w.End == nil) {
		return nil
	}
	out := &saleWindowOut{}
	if w.Start != nil {
		s := w.Start.UTC().Format(time.RFC3339)
		out.Start = &s
	}
	if w.End != nil {
		s := w.End.UTC().Format(time.RFC3339)
		out.End = &s
	}
	return out
}

type variantOut struct {
	ID         string          `json:"id"`
	ProductID  string          `json:"product_id"`
	SKU        string          `json:"sku"`
	Attrs      json.RawMessage `json:"attrs"`
	Price      *float64        `json:"price"`
	SalePrice  *float64        `json:"sale_price"`
	SaleWindow *saleWindowOut  `json:"sale_window"`
	Qty        int             `json:"qty"`
}

func variantJSON(v inventory.VariantView) variantOut {
	attrs := v.Attrs
	if len(attrs) == 0 {
		attrs = json.RawMessage("{}")
	}
	return variantOut{
		ID: v.ID.String(), ProductID: v.ProductID.String(), SKU: v.SKU,
		Attrs: attrs, Price: v.Price, SalePrice: v.SalePrice,
		SaleWindow: windowJSON(v.Window), Qty: v.Qty,
	}
}

type productOut struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Specs       json.RawMessage `json:"specs"`
	Variants    []variantOut    `json:"variants"`
}

// listProducts returns every product with its variants and live stock.
func (s *Server) listProducts(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	var views []inventory.ProductView
	if !s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		views, err = inventory.ListCatalog(ctx, tx, tenant)
		return err
	}) {
		return
	}
	out := make([]productOut, 0, len(views))
	for _, p := range views {
		variants := make([]variantOut, 0, len(p.Variants))
		for _, v := range p.Variants {
			variants = append(variants, variantJSON(v))
		}
		specs := json.RawMessage(p.Specs)
		if len(specs) == 0 {
			specs = json.RawMessage("{}")
		}
		out = append(out, productOut{
			ID: p.ID.String(), Title: p.Title, Description: p.Description,
			Specs: specs, Variants: variants,
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Products []productOut `json:"products"`
	}{out})
}

// createProduct inserts a product ({title, description?, specs?}).
func (s *Server) createProduct(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	var req struct {
		Title       string          `json:"title"`
		Description string          `json:"description"`
		Specs       json.RawMessage `json:"specs"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	var id uuid.UUID
	done := s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = inventory.CreateProduct(ctx, tx, tenant, req.Title, req.Description, req.Specs)
		if err != nil {
			s.invErr(w, err, "product")
			return err
		}
		return nil
	})
	if !done {
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		ID string `json:"id"`
	}{id.String()})
}

// updateProduct rewrites a product; blank/missing fields leave the stored
// value unchanged.
func (s *Server) updateProduct(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var req struct {
		Title       string          `json:"title"`
		Description string          `json:"description"`
		Specs       json.RawMessage `json:"specs"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	done := s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		if err := inventory.UpdateProduct(ctx, tx, tenant, id, req.Title, req.Description, req.Specs); err != nil {
			s.invErr(w, err, "product")
			return err
		}
		return nil
	})
	if !done {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID string `json:"id"`
	}{id.String()})
}

// parseMoneyField reads one JSON number field: missing → (nil, false, ok);
// present but not a number → 422. Range checks stay in the domain (its
// ErrBadPrice maps to 422 with the merchant-readable message).
func parseMoneyField(raw map[string]json.RawMessage, field string) (*float64, bool, error) {
	data, present := raw[field]
	if !present || string(data) == "null" {
		return nil, false, nil
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, true, err
	}
	return &v, true, nil
}

// parseWindowField reads one sale_window field: missing → (nil, false, ok);
// explicit null → (nil, true, ok) meaning clear; an object with RFC3339
// start/end bounds → (*SaleWindow, true, ok).
func parseWindowField(raw map[string]json.RawMessage, field string) (*inventory.SaleWindow, bool, error) {
	data, present := raw[field]
	if !present {
		return nil, false, nil
	}
	if string(data) == "null" {
		return nil, true, nil
	}
	var obj struct {
		Start *string `json:"start"`
		End   *string `json:"end"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return nil, true, err
	}
	if obj.Start == nil && obj.End == nil {
		return nil, true, errors.New("sale_window needs at least a start or an end")
	}
	w := &inventory.SaleWindow{}
	if obj.Start != nil && *obj.Start != "" {
		t, err := time.Parse(time.RFC3339, *obj.Start)
		if err != nil {
			return nil, true, errors.New("sale_window.start must be RFC3339")
		}
		w.Start = &t
	}
	if obj.End != nil && *obj.End != "" {
		t, err := time.Parse(time.RFC3339, *obj.End)
		if err != nil {
			return nil, true, errors.New("sale_window.end must be RFC3339")
		}
		w.End = &t
	}
	return w, true, nil
}

// createVariant inserts a variant under a product ({sku, attrs?, price,
// sale_price?, sale_window?}) with its stock_levels row at 0. The product
// must belong to the tenant (else 404); a duplicate sku is 409.
func (s *Server) createVariant(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	productID, ok := idParam(w, r)
	if !ok {
		return
	}
	var raw map[string]json.RawMessage
	if !decodeBody(w, r, &raw) {
		return
	}
	var sku string
	if data, present := raw["sku"]; present {
		_ = json.Unmarshal(data, &sku)
	}
	price, present, err := parseMoneyField(raw, "price")
	if err != nil || !present || price == nil {
		writeErr(w, http.StatusUnprocessableEntity, "price is required and must be a number", nil)
		return
	}
	sale, _, err := parseMoneyField(raw, "sale_price")
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "sale_price must be a number", nil)
		return
	}
	window, _, err := parseWindowField(raw, "sale_window")
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error(), nil)
		return
	}
	var id uuid.UUID
	done := s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = inventory.CreateVariant(ctx, tx, tenant, productID, sku, raw["attrs"], *price, sale, window)
		if err != nil {
			s.invErr(w, err, "product")
			return err
		}
		return nil
	})
	if !done {
		return
	}
	// A variant id that belongs to another tenant is a 404, not a 409: the
	// product probe above answers it, but a 23503 from the composite FK is
	// the same shape — map it while the probe cannot (deleted mid-flight).
	writeJSON(w, http.StatusCreated, struct {
		ID string `json:"id"`
	}{id.String()})
}

// updateVariant applies {attrs?, price?, sale_price?, sale_window?...}: a
// "sku" key is 422 (sku is immutable); explicit null clears sale_price /
// sale_window; blank/missing leaves the stored value unchanged.
func (s *Server) updateVariant(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var raw map[string]json.RawMessage
	if !decodeBody(w, r, &raw) {
		return
	}
	if _, present := raw["sku"]; present {
		writeErr(w, http.StatusUnprocessableEntity, "sku is immutable", nil)
		return
	}
	upd := inventory.VariantUpdate{Attrs: raw["attrs"]}
	if price, present, err := parseMoneyField(raw, "price"); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "price must be a number", nil)
		return
	} else if present {
		upd.Price = price
	}
	if data, present := raw["sale_price"]; present && string(data) == "null" {
		upd.ClearSalePrice = true
	} else if sale, present, err := parseMoneyField(raw, "sale_price"); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "sale_price must be a number", nil)
		return
	} else if present {
		upd.SalePrice = sale
	}
	if window, present, err := parseWindowField(raw, "sale_window"); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error(), nil)
		return
	} else if present {
		if window == nil {
			upd.ClearSaleWindow = true
		} else {
			upd.SaleWindow = window
		}
	}
	done := s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		if err := inventory.UpdateVariant(ctx, tx, tenant, id, upd); err != nil {
			s.invErr(w, err, "variant")
			return err
		}
		return nil
	})
	if !done {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID string `json:"id"`
	}{id.String()})
}

// adjustStock moves stock ({delta, kind, idempotency_key}): 200 {qty,
// applied} on a move or an idempotent replay (applied:false), 409 when the
// move would go below zero or the key was used with different parameters.
func (s *Server) adjustStock(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var req struct {
		Delta *int   `json:"delta"`
		Kind  string `json:"kind"`
		Key   string `json:"idempotency_key"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "request body must be JSON: "+err.Error(), nil)
		return
	}
	if req.Delta == nil {
		writeErr(w, http.StatusUnprocessableEntity, "delta is required and must be an integer", nil)
		return
	}
	var qty int
	var applied bool
	done := s.scoped(w, r, tenant, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		qty, applied, err = inventory.AdjustStock(ctx, tx, tenant, id, *req.Delta, req.Kind, req.Key,
			inventory.StockParamsHash(id, *req.Delta, req.Kind))
		if err != nil {
			s.invErr(w, err, "variant")
			return err
		}
		return nil
	})
	if !done {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Qty     int  `json:"qty"`
		Applied bool `json:"applied"`
	}{qty, applied})
}

// uploadImport runs the CSV import (multipart field "file",
// ?confirm_new_receipt=true for the new-receipt path): 200 {id, status,
// applied_at}; 422 with the row errors on any bad row (nothing in the catalog
// or stock is written); 409 "already applied on <date>" on a finished
// re-upload.
func (s *Server) uploadImport(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	confirm := false
	if v := r.URL.Query().Get("confirm_new_receipt"); v != "" {
		c, err := strconv.ParseBool(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "confirm_new_receipt must be true or false", nil)
			return
		}
		confirm = c
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "request must be multipart with a file field", nil)
		return
	}
	var data []byte
	var filename string
	gotFile := false
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "unreadable multipart body: "+err.Error(), nil)
			return
		}
		if part.FormName() != "file" {
			continue
		}
		filename = part.FileName()
		gotFile = true
		data, err = io.ReadAll(io.LimitReader(part, maxImportBytes+1))
		if err != nil {
			s.fail(w, err)
			return
		}
		break
	}
	if !gotFile {
		writeErr(w, http.StatusBadRequest, `multipart body needs a "file" field`, nil)
		return
	}
	if len(data) > maxImportBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "file exceeds 5 MiB", nil)
		return
	}
	res, err := inventory.UploadImport(r.Context(), s.pool, tenant, filename, data, confirm, inventory.ApplyOptions{})
	switch {
	case err == nil:
	default:
		var verr *inventory.ValidationError
		var applied *inventory.AlreadyAppliedError
		switch {
		case errors.Is(err, inventory.ErrUnknownTenant):
			writeErr(w, http.StatusNotFound, "no such tenant", nil)
		case errors.As(err, &verr):
			writeImportErrors(w, verr)
		case errors.As(err, &applied):
			msg := "file already applied"
			if !applied.AppliedAt.IsZero() {
				msg += " on " + applied.AppliedAt.Format("2006-01-02")
			}
			body := struct {
				Error     string `json:"error"`
				AppliedAt string `json:"applied_at,omitempty"`
			}{Error: msg}
			if !applied.AppliedAt.IsZero() {
				body.AppliedAt = applied.AppliedAt.UTC().Format(time.RFC3339)
			}
			writeJSON(w, http.StatusConflict, body)
		default:
			s.fail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}{res.ImportID.String(), res.Status})
}

// writeImportErrors renders a *ValidationError as the 422 row report.
func writeImportErrors(w http.ResponseWriter, verr *inventory.ValidationError) {
	type rowOut struct {
		Row     int    `json:"row"`
		Column  string `json:"column"`
		Message string `json:"message"`
	}
	out := make([]rowOut, 0, len(verr.Rows))
	for _, e := range verr.Rows {
		out = append(out, rowOut{Row: e.Row, Column: e.Column, Message: e.Message})
	}
	body := struct {
		Error  string   `json:"error"`
		Errors []rowOut `json:"errors"`
	}{Error: "import validation failed", Errors: out}
	writeJSON(w, http.StatusUnprocessableEntity, body)
}

// getImport returns the import with its row report: each row names its
// number, sku, action, status and — when it failed — column and message.
func (s *Server) getImport(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		s.fail(w, err)
		return
	}
	q := db.New(tx)
	imp, err := q.GetImport(ctx, db.GetImportParams{TenantID: tenant, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "no such import", nil)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	stored, err := q.ListImportRows(ctx, db.ListImportRowsParams{TenantID: tenant, ImportID: id})
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.fail(w, err)
		return
	}
	type rowOut struct {
		RowNo   int    `json:"row_no"`
		SKU     string `json:"sku"`
		Action  string `json:"action"`
		Status  string `json:"status"`
		Column  string `json:"column,omitempty"`
		Message string `json:"message,omitempty"`
	}
	rows := make([]rowOut, 0, len(stored))
	for _, row := range stored {
		col, msg := "", ""
		if row.Error.Valid {
			col, msg = inventory.DecodeRowError(row.Error.String)
		}
		rows = append(rows, rowOut{
			RowNo: int(row.RowNo), SKU: row.Sku, Action: row.Action,
			Status: row.Status, Column: col, Message: msg,
		})
	}
	appliedAt := ""
	if imp.AppliedAt.Valid {
		appliedAt = imp.AppliedAt.Time.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, struct {
		ID                  string   `json:"id"`
		FileSHA256          string   `json:"file_sha256"`
		Filename            string   `json:"filename"`
		Status              string   `json:"status"`
		ConfirmedNewReceipt bool     `json:"confirmed_new_receipt"`
		AppliedAt           string   `json:"applied_at,omitempty"`
		Rows                []rowOut `json:"rows"`
	}{
		ID: imp.ID.String(), FileSHA256: imp.FileSha256, Filename: imp.Filename,
		Status: imp.Status, ConfirmedNewReceipt: imp.ConfirmedNewReceipt,
		AppliedAt: appliedAt, Rows: rows,
	})
}
