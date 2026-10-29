package inventory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// Row actions recorded in csv_import_rows.
const (
	ActionCreateVariant = "create_variant"
	ActionUpdateVariant = "update_variant"
	ActionAddStock      = "add_stock"
)

// RowError is one file or row failure: Row counts DATA rows 1-based (the
// header line is not counted — the first data row is row 1); Row 0 with
// Column "file" is a file-level failure (bad header, ragged line, empty
// file) that names no data row.
type RowError struct {
	Row     int    `json:"row"`
	Column  string `json:"column"`
	Message string `json:"message"`
}

// ValidationError carries row-level failures; nothing in the catalog or stock
// was written (the import row, if one was created, is marked failed with the
// row errors recorded).
type ValidationError struct {
	Rows []RowError
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("inventory: import validation failed with %d row error(s)", len(e.Rows))
}

// ImportRow is one validated data row. Pointer fields are nil when the cell
// was blank (blank cells leave the stored value unchanged — the CSV never
// clears a value in Sprint 1).
type ImportRow struct {
	Row          int // 1-based data-row number (header not counted)
	ProductTitle string
	Description  string
	SKU          string
	Attrs        []byte // normalized JSON object, nil when blank
	Price        *float64
	SalePrice    *float64
	OpeningStock *int
	Receive      *int
	Specs        []byte // normalized JSON, nil when blank
}

// importColumns is the forced schema (exact SET, any order).
var importColumns = []string{
	"product_title", "description", "sku", "attrs", "price",
	"sale_price", "opening_stock", "receive", "specs",
}

// ParseAndValidate parses and syntax-checks CSV content. It is pure — no DB,
// no writes — so a file with any bad row is rejected before the import
// identity row exists. Header and type errors come back as []RowError;
// DB-dependent checks (title lookups, price-required-for-create) run in
// ValidateImport, and the catalog transaction re-checks everything anyway.
func ParseAndValidate(content []byte) ([]ImportRow, []RowError) {
	if len(bytes.TrimSpace(content)) == 0 {
		return nil, []RowError{{Row: 0, Column: "file", Message: "empty file"}}
	}
	r := csv.NewReader(bytes.NewReader(content))
	r.TrimLeadingSpace = true
	// Merchant files are rarely perfectly quoted (a JSON specs object typed
	// by hand has bare quotes): a stray quote reads literally instead of
	// failing the whole file. Structure errors (ragged lines) still fail.
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		return nil, []RowError{{Row: 0, Column: "file", Message: "unreadable header: " + err.Error()}}
	}
	idx := map[string]int{}
	var errs []RowError
	for i, h := range header {
		h = strings.TrimSpace(h)
		if _, dup := idx[h]; dup {
			errs = append(errs, RowError{Row: 0, Column: h, Message: "duplicate column"})
			continue
		}
		idx[h] = i
	}
	want := map[string]bool{}
	for _, c := range importColumns {
		want[c] = true
	}
	for _, c := range importColumns {
		if _, ok := idx[c]; !ok {
			errs = append(errs, RowError{Row: 0, Column: c, Message: "missing required column"})
		}
	}
	for h := range idx {
		if !want[h] {
			errs = append(errs, RowError{Row: 0, Column: h, Message: "unknown column"})
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	var rows []ImportRow
	dataRow := 0
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		dataRow++
		if err != nil {
			line := dataRow + 1
			var perr *csv.ParseError
			if errors.As(err, &perr) && perr.Line > 0 {
				line = perr.Line
			}
			errs = append(errs, RowError{Row: 0, Column: "file", Message: fmt.Sprintf("line %d: %v", line, err)})
			continue
		}
		if isBlankRecord(rec) {
			continue
		}
		row, rowErrs := parseRow(dataRow, rec, idx)
		errs = append(errs, rowErrs...)
		rows = append(rows, row)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	if len(rows) == 0 {
		return nil, []RowError{{Row: 0, Column: "file", Message: "no data rows"}}
	}
	return rows, nil
}

// isBlankRecord skips whitespace-only lines (a merchant trailing newline is
// not a row).
func isBlankRecord(rec []string) bool {
	for _, f := range rec {
		if strings.TrimSpace(f) != "" {
			return false
		}
	}
	return true
}

func cell(rec []string, idx map[string]int, col string) string {
	i, ok := idx[col]
	if !ok || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}

func parseRow(n int, rec []string, idx map[string]int) (ImportRow, []RowError) {
	row := ImportRow{Row: n}
	var errs []RowError
	fail := func(col, msg string) { errs = append(errs, RowError{Row: n, Column: col, Message: msg}) }

	row.ProductTitle = cell(rec, idx, "product_title")
	row.Description = cell(rec, idx, "description")
	row.SKU = cell(rec, idx, "sku")
	if row.SKU == "" {
		fail("sku", "sku is required")
	}

	if s := cell(rec, idx, "attrs"); s != "" {
		attrs, err := parseAttrs(s)
		if err != nil {
			fail("attrs", err.Error())
		} else {
			row.Attrs = attrs
		}
	}
	if s := cell(rec, idx, "price"); s != "" {
		v, err := parseMoney(s)
		if err != nil {
			fail("price", err.Error())
		} else {
			row.Price = &v
		}
	}
	if s := cell(rec, idx, "sale_price"); s != "" {
		v, err := parseMoney(s)
		if err != nil {
			fail("sale_price", err.Error())
		} else {
			row.SalePrice = &v
		}
	}
	if s := cell(rec, idx, "opening_stock"); s != "" {
		v, err := parseNonNegInt(s)
		if err != nil {
			fail("opening_stock", err.Error())
		} else {
			row.OpeningStock = &v
		}
	}
	if s := cell(rec, idx, "receive"); s != "" {
		v, err := parseNonNegInt(s)
		if err != nil {
			fail("receive", err.Error())
		} else {
			row.Receive = &v
		}
	}
	if s := cell(rec, idx, "specs"); s != "" {
		specs, err := parseSpecs(s)
		if err != nil {
			fail("specs", err.Error())
		} else {
			row.Specs = specs
		}
	}
	return row, errs
}

// parseMoney accepts a finite number >= 0 that fits numeric(12,2).
func parseMoney(s string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%q is not a number", s)
	}
	if err := checkMoney(v); err != nil {
		return 0, fmt.Errorf("%q must be >= 0 and fit numeric(12,2)", s)
	}
	return v, nil
}

// parseNonNegInt accepts a base-10 integer >= 0 (floats like "5.0" are
// rejected — stock counts are whole units). Values are capped at maxInt32:
// larger ones would wrap in the int32 stock columns instead of failing.
func parseNonNegInt(s string) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > 2147483647 {
		return 0, fmt.Errorf("%q must be an integer >= 0", s)
	}
	return v, nil
}

// parseAttrs accepts a JSON object or `k=v;k=v` pairs (both documented in the
// card). A JSON value that is not an object, or a pair without '=', is a row
// error.
func parseAttrs(s string) ([]byte, error) {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "{") {
		var v any
		if err := json.Unmarshal([]byte(t), &v); err != nil {
			return nil, fmt.Errorf("%q is not valid JSON: %v", s, err)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("attrs must be a JSON object")
		}
		out, _ := json.Marshal(m)
		return out, nil
	}
	m := map[string]string{}
	for _, pair := range strings.Split(t, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("%q must be k=v pairs separated by ';' or a JSON object", s)
		}
		m[k] = strings.TrimSpace(v)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("%q must be k=v pairs separated by ';' or a JSON object", s)
	}
	out, _ := json.Marshal(m)
	return out, nil
}

// parseSpecs accepts free text or JSON and stores it as-is: valid JSON is
// kept verbatim, anything else becomes a JSON string.
func parseSpecs(s string) ([]byte, error) {
	if json.Valid([]byte(s)) {
		return []byte(s), nil
	}
	out, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("specs unreadable")
	}
	return out, nil
}

// rowPlan is the validated shape of one row: how the catalog phase must apply
// it, decided against the database.
type rowPlan struct {
	row           ImportRow
	exists        bool
	productID     uuid.UUID // resolved (existing or to-create-under)
	createProduct bool
	needsStock    bool
	opening       int
	receive       int
	action        string
}

// The apply machinery (UploadImport, ApplyImport and the phase
// helpers) follows ValidateImport below.

// ValidateImport runs the DB-dependent checks for every row (title lookups,
// price-required-for-create) and returns the per-row plans. It writes nothing;
// the caller turns a non-empty error list into the failed import marking.
func ValidateImport(ctx context.Context, q *db.Queries, tenant uuid.UUID, rows []ImportRow) (map[int]*rowPlan, []RowError) {
	plans := make(map[int]*rowPlan, len(rows))
	var errs []RowError
	for _, row := range rows {
		plan, rowErrs := validateRow(ctx, q, tenant, row)
		if len(rowErrs) > 0 {
			errs = append(errs, rowErrs...)
			continue
		}
		plans[row.Row] = plan
	}
	return plans, errs
}

func validateRow(ctx context.Context, q *db.Queries, tenant uuid.UUID, row ImportRow) (*rowPlan, []RowError) {
	var errs []RowError
	fail := func(col, msg string) { errs = append(errs, RowError{Row: row.Row, Column: col, Message: msg}) }

	var existing *db.Variant
	v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: row.SKU})
	switch {
	case err == nil:
		existing = &v
	case errors.Is(err, pgx.ErrNoRows):
		existing = nil
	default:
		return nil, []RowError{{Row: row.Row, Column: "sku", Message: "lookup failed: " + err.Error()}}
	}

	plan := &rowPlan{row: row}
	if existing != nil {
		// A row for an existing sku never moves the variant to another
		// product: a non-blank title that does not match its product is a
		// row error (blank leaves the product unchanged).
		if row.ProductTitle != "" {
			p, err := q.GetProduct(ctx, db.GetProductParams{TenantID: tenant, ID: v.ProductID})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, []RowError{{Row: row.Row, Column: "product_title", Message: "the variant's product is gone"}}
			}
			if err != nil {
				return nil, []RowError{{Row: row.Row, Column: "product_title", Message: "lookup failed: " + err.Error()}}
			}
			if p.Title != row.ProductTitle {
				fail("product_title", fmt.Sprintf("sku belongs to product %q, not %q", p.Title, row.ProductTitle))
				return nil, errs
			}
			plan.productID = p.ID
		} else {
			plan.productID = v.ProductID
		}
		plan.exists = true
		if row.Receive != nil && *row.Receive > 0 {
			plan.needsStock = true
			plan.receive = *row.Receive
			plan.action = ActionAddStock
		} else {
			plan.action = ActionUpdateVariant
		}
		return plan, nil
	}

	// New sku: the title is required (it names the product to create or reuse)
	// and a title matching several products is ambiguous — a row error.
	if row.ProductTitle == "" {
		fail("product_title", "product_title is required for a new sku")
		return nil, errs
	}
	matches, err := q.FindProductsByExactTitle(ctx, db.FindProductsByExactTitleParams{TenantID: tenant, Title: row.ProductTitle})
	if err != nil {
		return nil, []RowError{{Row: row.Row, Column: "product_title", Message: "lookup failed: " + err.Error()}}
	}
	switch len(matches) {
	case 0:
		plan.createProduct = true
	case 1:
		plan.productID = matches[0].ID
	default:
		fail("product_title", fmt.Sprintf("title matches %d products", len(matches)))
		return nil, errs
	}
	// variants.price is NOT NULL: a create row must price the variant.
	if row.Price == nil {
		fail("price", "price is required for a new sku")
		return nil, errs
	}
	plan.action = ActionCreateVariant
	if row.OpeningStock != nil && *row.OpeningStock > 0 {
		plan.needsStock = true
		plan.opening = *row.OpeningStock
	}
	if row.Receive != nil && *row.Receive > 0 {
		plan.needsStock = true
		plan.receive = *row.Receive
	}
	return plan, nil
}

// rowFailure is the persisted form of a row error: csv_import_rows.error
// stores {"column","message"} JSON so the status endpoint can report the
// column without re-parsing.
type rowFailure struct {
	Column  string `json:"column"`
	Message string `json:"message"`
}

func encodeRowError(e RowError) string {
	out, _ := json.Marshal(rowFailure{Column: e.Column, Message: e.Message})
	return string(out)
}

// DecodeRowError parses a stored row error back into column + message (for
// the status endpoint). A missing error decodes to empty strings; a stored
// value that is not our JSON (hand-edited rows) surfaces verbatim as the
// message so nothing is hidden.
func DecodeRowError(stored string) (column, message string) {
	if stored == "" {
		return "", ""
	}
	var rf rowFailure
	if err := json.Unmarshal([]byte(stored), &rf); err != nil {
		return "", stored
	}
	return rf.Column, rf.Message
}

// Beginner opens transactions; *pgxpool.Pool satisfies it. UploadImport and
// ApplyImport own every transaction they run and scope each one with
// store.WithTenant, so the caller passes the pool, not a tx.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ApplyOptions tunes ApplyImport. MaxStockSteps caps how many per-sku stock
// steps run before ApplyImport stops with ErrStopped (0 = no cap): the test
// hook for the interruption acceptance — a stopped import stays pending with
// some rows applied, and a re-run applies only the missing steps. The console
// never sets it.
type ApplyOptions struct {
	MaxStockSteps int
}

// ErrStopped is the injected interruption (see ApplyOptions): not a failure,
// a paused import. Rows already applied stay applied; the rest stay pending.
var ErrStopped = errors.New("inventory: import stopped after the step cap")

// AlreadyAppliedError is returned when an upload's content hash matches an
// already-applied import and the merchant did not confirm a new receipt. The
// console maps it to 409 "already applied on <date>".
type AlreadyAppliedError struct {
	AppliedAt time.Time
}

// ErrUnknownTenant is returned when the path tenant has no tenant_settings
// row (unknown tenant, or a tenant id from another scope leaking in — under
// WithTenant both read as nothing). The console maps it to 404.
var ErrUnknownTenant = errors.New("inventory: no such tenant")

func (e *AlreadyAppliedError) Error() string {
	return "inventory: file already applied on " + e.AppliedAt.Format("2006-01-02")
}

// UploadResult is the outcome of UploadImport.
type UploadResult struct {
	ImportID uuid.UUID
	Status   string // pending (stopped mid-apply), applied, or failed (with *ValidationError)
}

// New-receipt semantics (confirmNewReceipt): the file applies afresh, but a
// row's opening_stock still belongs to the import that created the variant —
// a confirmed re-upload of a file whose skus already exist applies the
// receive deltas only (the "fresh receipt" reading of §8 card T16). A row
// whose sku does not exist yet is created with its opening stock as usual.

// UploadImport is the whole CSV upload: pure-parse the content (no DB — a bad
// file is a 422 with nothing written, not even tracking rows), resolve the
// content-hash identity (duplicate → AlreadyAppliedError unless a new receipt
// is confirmed; interrupted → resume), insert the tracking rows, and apply.
// The only errors that leave an import row behind are failures AFTER an
// identity row exists (catalog conflicts) — and those mark it failed with the
// row errors recorded.
func UploadImport(ctx context.Context, b Beginner, tenant uuid.UUID, filename string, content []byte, confirmNewReceipt bool, opts ApplyOptions) (*UploadResult, error) {
	// The tenant probe comes before the file is judged (T15's rule): an
	// unknown tenant is a 404 whatever the file holds. Inserts under a bogus
	// tenant would FK-fail, so the probe also guards the writes below.
	if err := scopedRead(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		_, err := q.GetActiveConfigVersion(ctx, tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownTenant
		}
		return err
	}); err != nil {
		return nil, err
	}
	rows, errs := ParseAndValidate(content)
	if len(errs) > 0 {
		return nil, &ValidationError{Rows: errs}
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	importID, resume, err := resolveIdentity(ctx, b, tenant, hash, filename, confirmNewReceipt)
	if err != nil {
		return nil, err
	}
	if !resume {
		if err := insertImportRows(ctx, b, tenant, importID, rows); err != nil {
			return nil, err
		}
	}
	if err := ApplyImport(ctx, b, tenant, importID, rows, opts); err != nil {
		if errors.Is(err, ErrStopped) {
			return &UploadResult{ImportID: importID, Status: "pending"}, err
		}
		// The status names the import's actual state: failed only when a
		// *ValidationError marked it so; anything else (a variant deleted
		// mid-apply, a lost connection, the defensive already-applied) left
		// it pending — or applied — and the merchant's retry resumes.
		status := "pending"
		var verr *ValidationError
		var applied *AlreadyAppliedError
		switch {
		case errors.As(err, &verr):
			status = "failed"
		case errors.As(err, &applied):
			status = "applied"
		}
		return &UploadResult{ImportID: importID, Status: status}, err
	}
	return &UploadResult{ImportID: importID, Status: "applied"}, nil
}

// resolveIdentity maps a content hash to what the upload must do: confirm a
// new receipt (a distinct receipt per confirmation, bypassing the
// partial-unique index — unless the newest confirmed upload never finished,
// which is resumed), replay an applied file (AlreadyAppliedError), resume an
// interrupted one (its pending/failed row), or create a fresh identity. A lost
// insert race (two uploads of the same file at once — the partial-unique
// violation) re-reads the winner instead of failing: exactly one identity wins.
func resolveIdentity(ctx context.Context, b Beginner, tenant uuid.UUID, hash, filename string, confirm bool) (uuid.UUID, bool, error) {
	if confirm {
		// A confirmation is a distinct receipt — it bypasses the
		// partial-unique index — EXCEPT when the newest confirmed upload of
		// this file never finished (pending/failed): re-confirming resumes
		// it instead of stacking a second receipt for the same goods.
		cands, err := lookupByHash(ctx, b, tenant, hash)
		if err != nil {
			return uuid.Nil, false, err
		}
		for _, c := range cands {
			if c.ConfirmedNewReceipt && c.Status != "applied" {
				return c.ID, true, nil
			}
		}
		id, err := insertImport(ctx, b, tenant, hash, filename, true)
		return id, false, err
	}
	cands, err := lookupByHash(ctx, b, tenant, hash)
	if err != nil {
		return uuid.Nil, false, err
	}
	for _, c := range cands {
		if c.Status == "applied" {
			at := time.Time{}
			if c.AppliedAt.Valid {
				at = c.AppliedAt.Time
			}
			return uuid.Nil, false, &AlreadyAppliedError{AppliedAt: at}
		}
	}
	if len(cands) > 0 {
		return cands[0].ID, true, nil
	}
	id, err := insertImport(ctx, b, tenant, hash, filename, confirm)
	if err != nil {
		if pgCode(err) == "23505" && !confirm {
			// Lost the insert race: the winner owns this content now.
			cands, lerr := lookupByHash(ctx, b, tenant, hash)
			if lerr != nil {
				return uuid.Nil, false, lerr
			}
			for _, c := range cands {
				if c.Status == "applied" {
					at := time.Time{}
					if c.AppliedAt.Valid {
						at = c.AppliedAt.Time
					}
					return uuid.Nil, false, &AlreadyAppliedError{AppliedAt: at}
				}
			}
			if len(cands) > 0 {
				return cands[0].ID, true, nil
			}
		}
		return uuid.Nil, false, fmt.Errorf("inventory: insert import: %w", err)
	}
	return id, false, nil
}

func lookupByHash(ctx context.Context, b Beginner, tenant uuid.UUID, hash string) ([]db.CsvImport, error) {
	var cands []db.CsvImport
	err := scopedRead(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		var err error
		cands, err = q.FindImportsByHash(ctx, db.FindImportsByHashParams{TenantID: tenant, FileSha256: hash})
		return err
	})
	return cands, err
}

func insertImport(ctx context.Context, b Beginner, tenant uuid.UUID, hash, filename string, confirm bool) (uuid.UUID, error) {
	var id uuid.UUID
	err := scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		var err error
		id, err = q.InsertImport(ctx, db.InsertImportParams{
			TenantID: tenant, FileSha256: hash, Filename: filename, ConfirmedNewReceipt: confirm,
		})
		return err
	})
	return id, err
}

// insertImportRows stores the row tracking rows with the actions from a
// validation pass. Nothing in the catalog or stock is written here — the
// actions only decide what the catalog phase will do; ApplyImport
// re-validates (and re-syncs actions) before touching anything.
func insertImportRows(ctx context.Context, b Beginner, tenant, importID uuid.UUID, rows []ImportRow) error {
	var plans map[int]*rowPlan
	if err := scopedRead(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		var errs []RowError
		plans, errs = ValidateImport(ctx, q, tenant, rows)
		if len(errs) > 0 {
			return &ValidationError{Rows: errs}
		}
		return nil
	}); err != nil {
		return err
	}
	return scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		for _, row := range rows {
			plan := plans[row.Row]
			action := ActionUpdateVariant
			if plan != nil {
				action = plan.action
			}
			if err := q.InsertImportRow(ctx, db.InsertImportRowParams{
				ImportID: importID, RowNo: int32(row.Row), TenantID: tenant,
				Sku: row.SKU, Action: action,
			}); err != nil {
				return fmt.Errorf("inventory: insert import row %d: %w", row.Row, err)
			}
		}
		return nil
	})
}

// scopedRead runs fn in one WithTenant read transaction (rolled back).
func scopedRead(ctx context.Context, b Beginner, tenant uuid.UUID, fn func(ctx context.Context, q *db.Queries) error) error {
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("inventory: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		return err
	}
	return fn(ctx, db.New(tx))
}

// scopedWrite runs fn in one WithTenant transaction, committing on success.
func scopedWrite(ctx context.Context, b Beginner, tenant uuid.UUID, fn func(ctx context.Context, q *db.Queries) error) error {
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("inventory: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		return err
	}
	if err := fn(ctx, db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ApplyImport validates and applies already-parsed rows for importID:
// phase 1 validates against the DB, phase 2 writes the whole catalog in ONE
// transaction (no stock locks — plain INSERT/UPDATE on products/variants
// only, plus the no-op stock_levels rows for created variants), phase 3 moves
// stock in one short transaction PER SKU. Rows already applied are skipped,
// so re-running an interrupted import applies only the missing steps; when
// nothing is pending the import is finalized (marked applied).
//
// The catalog transaction re-checks every row it touches: a sku created
// between validation and apply aborts the whole transaction with that row
// named — EXCEPT when the existing row is exactly what this import wrote
// (every non-blank field equal, title matching): that is this import's own
// earlier attempt (resume after a committed catalog phase), reconciled as a
// no-op instead of a false conflict. A concurrently created sku with
// different values still aborts. Validation said "exists" but the sku is now
// gone likewise aborts with the row named.
//
// On any validation or catalog failure the import is marked failed with the
// row errors recorded, and a *ValidationError is returned. Nothing in the
// catalog or stock was written by the failed attempt (the tracking rows are
// bookkeeping, not merchant data). Unexpected mid-apply failures (a variant
// deleted between the catalog and stock phases, a lost connection) leave the
// import pending with a plain error — the merchant retries and the resume
// picks up the missing steps.
func ApplyImport(ctx context.Context, b Beginner, tenant, importID uuid.UUID, rows []ImportRow, opts ApplyOptions) error {
	plans, err := validatePhase(ctx, b, tenant, importID, rows)
	if err != nil {
		return err
	}
	if err := catalogPhase(ctx, b, tenant, importID, plans); err != nil {
		return err
	}
	if err := stockPhase(ctx, b, tenant, importID, plans, opts); err != nil {
		return err
	}
	return finalizeImport(ctx, b, tenant, importID)
}

// validatePhase loads the import, refuses an already-applied one, and runs
// ValidateImport over the rows that still need work (pending — applied and
// skipped rows are done and never re-examined; a stored action that no longer
// matches is re-synced). A validation failure marks the import failed with
// the row errors recorded.
func validatePhase(ctx context.Context, b Beginner, tenant, importID uuid.UUID, rows []ImportRow) (map[int]*rowPlan, error) {
	statuses := map[int32]string{}
	var plans map[int]*rowPlan
	err := scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		imp, err := q.GetImport(ctx, db.GetImportParams{TenantID: tenant, ID: importID})
		if err != nil {
			return fmt.Errorf("inventory: import %s not found in this tenant: %w", importID, err)
		}
		if imp.Status == "applied" {
			return &AlreadyAppliedError{AppliedAt: imp.AppliedAt.Time}
		}
		stored, err := q.ListImportRows(ctx, db.ListImportRowsParams{TenantID: tenant, ImportID: importID})
		if err != nil {
			return fmt.Errorf("inventory: list import rows: %w", err)
		}
		for _, r := range stored {
			statuses[r.RowNo] = r.Status
		}
		// A status the code never writes fails closed: refuse rather than
		// guess what it means.
		for _, s := range statuses {
			switch s {
			case "pending", "applied", "skipped":
			default:
				return fmt.Errorf("inventory: import has an unknown row status %q", s)
			}
		}
		var pending []ImportRow
		storedByRow := map[int32]db.CsvImportRow{}
		for _, r := range stored {
			storedByRow[r.RowNo] = r
		}
		for _, row := range rows {
			if s := statuses[int32(row.Row)]; s == "" || s == "pending" {
				pending = append(pending, row)
			}
		}
		var errs []RowError
		plans, errs = ValidateImport(ctx, q, tenant, pending)
		if len(errs) > 0 {
			return &ValidationError{Rows: errs}
		}
		// Create-intent reconciliation: a row stored as create_variant whose
		// sku now exists was created by this import's earlier attempt (resume
		// after a committed catalog phase) — verify the fingerprint and keep
		// the opening stock attributed to this import. Anything else wearing
		// the name is someone else's row: abort with the row named. (A row
		// stored as update/add_stock whose sku is now gone was deleted
		// between attempts: likewise a row error, never a silent re-create.)
		for _, plan := range plans {
			st, ok := storedByRow[int32(plan.row.Row)]
			if !ok {
				return fmt.Errorf("inventory: row %d has no tracking row", plan.row.Row)
			}
			if st.Action == ActionCreateVariant && plan.exists {
				v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: plan.row.SKU})
				if err != nil || !matchesImport(ctx, q, tenant, &v, plan) {
					return &ValidationError{Rows: []RowError{{Row: plan.row.Row, Column: "sku",
						Message: fmt.Sprintf("sku %q was created while validating (re-upload to retry)", plan.row.SKU)}}}
				}
				if plan.row.OpeningStock != nil && *plan.row.OpeningStock > 0 {
					plan.opening = *plan.row.OpeningStock
					plan.needsStock = true
				}
				plan.action = ActionCreateVariant
			}
			if st.Action != ActionCreateVariant && !plan.exists {
				return &ValidationError{Rows: []RowError{{Row: plan.row.Row, Column: "sku",
					Message: fmt.Sprintf("sku %q disappeared after validation (re-upload to retry)", plan.row.SKU)}}}
			}
		}
		// Re-sync stored actions with the latest validation (a sku created
		// elsewhere between attempts flips create_variant to update_variant).
		for _, row := range pending {
			plan := plans[row.Row]
			if plan == nil {
				continue
			}
			if _, err := q.SetImportRowAction(ctx, db.SetImportRowActionParams{
				TenantID: tenant, ImportID: importID, RowNo: int32(row.Row), Action: plan.action,
			}); err != nil {
				return fmt.Errorf("inventory: sync row %d action: %w", row.Row, err)
			}
		}
		return nil
	})
	if verr, ok := err.(*ValidationError); ok {
		if ferr := markFailed(ctx, b, tenant, importID, verr.Rows); ferr != nil {
			return nil, fmt.Errorf("inventory: mark failed: %v (validation: %w)", ferr, verr)
		}
		return nil, verr
	}
	return plans, err
}

// markFailed records the import failure: status failed, the bad rows' errors
// stored (JSON {"column","message"}), every other row's error cleared. Row
// statuses stay pending — the work remains, resumable.
func markFailed(ctx context.Context, b Beginner, tenant, importID uuid.UUID, errs []RowError) error {
	bad := map[int]RowError{}
	for _, e := range errs {
		if _, ok := bad[e.Row]; !ok {
			bad[e.Row] = e
		}
	}
	return scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		n, err := q.UpdateImportStatus(ctx, db.UpdateImportStatusParams{
			TenantID: tenant, ID: importID, Status: "failed",
		})
		if err != nil || n == 0 {
			return fmt.Errorf("inventory: mark import failed: %w", err)
		}
		stored, err := q.ListImportRows(ctx, db.ListImportRowsParams{TenantID: tenant, ImportID: importID})
		if err != nil {
			return err
		}
		for _, r := range stored {
			var emsg pgtype.Text
			if e, ok := bad[int(r.RowNo)]; ok {
				emsg = pgtype.Text{String: encodeRowError(e), Valid: true}
			}
			if _, err := q.UpdateImportRowStatus(ctx, db.UpdateImportRowStatusParams{
				TenantID: tenant, ImportID: importID, RowNo: r.RowNo,
				Status: "pending", Error: emsg,
			}); err != nil {
				return fmt.Errorf("inventory: record row error: %w", err)
			}
		}
		return nil
	})
}

// catalogPhase writes every pending row's catalog effect in ONE transaction:
// product/variant INSERT/UPDATE plus the 0-qty stock_levels rows for created
// variants — and no stock row lock (no UPDATE on stock_levels at all). Rows
// whose effect is fully written are marked applied (or skipped when the row
// is valid but changes nothing); rows with a stock step stay pending for the
// stock phase. A re-check failure aborts the whole transaction with the row
// named: the import is marked failed and nothing is written.
func catalogPhase(ctx context.Context, b Beginner, tenant, importID uuid.UUID, plans map[int]*rowPlan) error {
	if len(plans) == 0 {
		return nil
	}
	ordered := orderPlans(plans)
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("inventory: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		return err
	}
	q := db.New(tx)
	for _, plan := range ordered {
		if err := applyCatalogRow(ctx, tx, q, tenant, importID, plan); err != nil {
			if verr, ok := err.(*ValidationError); ok {
				if rerr := tx.Rollback(ctx); rerr != nil {
					return fmt.Errorf("inventory: rollback catalog: %v (row: %w)", rerr, verr)
				}
				if ferr := markFailed(ctx, b, tenant, importID, verr.Rows); ferr != nil {
					return fmt.Errorf("inventory: mark failed: %v (catalog: %w)", ferr, verr)
				}
				return verr
			}
			return err
		}
	}
	return tx.Commit(ctx)
}

func orderPlans(plans map[int]*rowPlan) []*rowPlan {
	ordered := make([]*rowPlan, 0, len(plans))
	for _, p := range plans {
		ordered = append(ordered, p)
	}
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && ordered[j].row.Row < ordered[j-1].row.Row; j-- {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
		}
	}
	return ordered
}

// applyCatalogRow re-checks one row inside the catalog transaction and
// applies it. A *ValidationError aborts the whole import (the transaction
// rolls back); anything else is an unexpected failure that also rolls back.
func applyCatalogRow(ctx context.Context, tx pgx.Tx, q *db.Queries, tenant, importID uuid.UUID, plan *rowPlan) error {
	row := plan.row
	fail := func(col, msg string) *ValidationError {
		return &ValidationError{Rows: []RowError{{Row: row.Row, Column: col, Message: msg}}}
	}
	v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: row.SKU})
	nowExists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("inventory: re-check sku %q: %w", row.SKU, err)
	}
	if !plan.exists && nowExists {
		// The sku appeared between validation and apply: a concurrent
		// creation aborts with the row named — unless it is exactly what
		// this import wrote (resume after a committed catalog phase),
		// reconciled as a no-op instead of a false conflict.
		if !matchesImport(ctx, q, tenant, &v, plan) {
			return fail("sku", fmt.Sprintf("sku %q was created while validating (re-upload to retry)", row.SKU))
		}
		plan.productID = v.ProductID
		plan.exists = true
	}
	if plan.exists && !nowExists {
		return fail("sku", fmt.Sprintf("sku %q disappeared after validation (re-upload to retry)", row.SKU))
	}
	if !plan.exists {
		if verr := createCatalogRow(ctx, tx, q, tenant, plan); verr != nil {
			return verr
		}
	} else {
		changed, verr := updateCatalogRow(ctx, tx, q, tenant, plan)
		if verr != nil {
			return verr
		}
		if !changed && !plan.needsStock && rowIsBlank(row) {
			// Valid but effect-free: examined, nothing to apply.
			return setRowStatus(ctx, q, tenant, importID, row, "skipped")
		}
	}
	if plan.needsStock {
		return nil // stock phase marks it applied
	}
	return setRowStatus(ctx, q, tenant, importID, row, "applied")
}

// rowIsBlank reports a row with no merchant effect beyond its sku (blank
// cells leave everything unchanged and no stock step is requested).
func rowIsBlank(row ImportRow) bool {
	return row.ProductTitle == "" && row.Description == "" && row.Attrs == nil &&
		row.Price == nil && row.SalePrice == nil && row.Specs == nil
}

// matchesImport reports whether the variant now in the database is exactly
// what this import row describes (every non-blank field equal, title
// matching) — the resume fingerprint. Anything else is someone else's row.
func matchesImport(ctx context.Context, q *db.Queries, tenant uuid.UUID, v *db.Variant, plan *rowPlan) bool {
	row := plan.row
	p, err := q.GetProduct(ctx, db.GetProductParams{TenantID: tenant, ID: v.ProductID})
	if err != nil {
		return false
	}
	if row.ProductTitle != "" && p.Title != row.ProductTitle {
		return false
	}
	if row.Description != "" {
		got := ""
		if p.Description.Valid {
			got = p.Description.String
		}
		if got != row.Description {
			return false
		}
	}
	if row.Attrs != nil && !jsonEqual(v.Attrs, row.Attrs) {
		return false
	}
	if row.Price != nil && !moneyEqual(*row.Price, v.Price) {
		return false
	}
	if row.SalePrice != nil {
		if !v.SalePrice.Valid || !moneyEqual(*row.SalePrice, v.SalePrice) {
			return false
		}
	}
	if row.Specs != nil && !jsonEqual(p.Specs, row.Specs) {
		return false
	}
	return true
}

// moneyEqual compares a CSV price with a stored numeric(12,2) at the column's
// resolution (the column rounds on write — 18.555 stores as 18.56 — so the
// comparison rounds the same way instead of false-conflicting on resume).
func moneyEqual(csvPrice float64, stored pgtype.Numeric) bool {
	f, err := numToFloat(stored)
	if err != nil || f == nil {
		return false
	}
	const eps = 0.0001
	got := math.Round(csvPrice*100) / 100
	return math.Abs(got-*f) < eps
}

// jsonEqual compares two JSON documents canonically (key order and spacing do
// not matter; a blank document is the empty object).
func jsonEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(nullIfEmpty(a), &va); err != nil {
		return false
	}
	if err := json.Unmarshal(nullIfEmpty(b), &vb); err != nil {
		return false
	}
	ca, _ := json.Marshal(va)
	cb, _ := json.Marshal(vb)
	return string(ca) == string(cb)
}

func nullIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return emptyJSON
	}
	return b
}

// createCatalogRow resolves the product (create or reuse) and inserts the
// variant plus its 0-qty stock_levels row. The sku race against a concurrent
// creation maps to the row-named abort (the transaction rolls back).
func createCatalogRow(ctx context.Context, tx pgx.Tx, q *db.Queries, tenant uuid.UUID, plan *rowPlan) error {
	row := plan.row
	productID := plan.productID
	if plan.createProduct {
		var desc pgtype.Text
		if row.Description != "" {
			desc = pgtype.Text{String: row.Description, Valid: true}
		}
		id, err := q.InsertProduct(ctx, db.InsertProductParams{
			TenantID: tenant, Title: row.ProductTitle, Description: desc, Specs: nullIfEmpty(row.Specs),
		})
		if err != nil {
			return &ValidationError{Rows: []RowError{{Row: row.Row, Column: "product_title", Message: "could not create product: " + err.Error()}}}
		}
		productID = id
		plan.productID = id
	}
	price := 0.0
	if row.Price != nil {
		price = *row.Price
	}
	id, err := CreateVariant(ctx, tx, tenant, productID, row.SKU, row.Attrs, price, row.SalePrice, nil)
	if err != nil {
		if errors.Is(err, ErrSKUExists) {
			return &ValidationError{Rows: []RowError{{Row: row.Row, Column: "sku", Message: fmt.Sprintf("sku %q was created while validating (re-upload to retry)", row.SKU)}}}
		}
		return &ValidationError{Rows: []RowError{{Row: row.Row, Column: "sku", Message: err.Error()}}}
	}
	_ = id
	return nil
}

// updateCatalogRow applies the row's non-blank fields to an existing variant
// and its product, and reports whether anything changed. Blank cells leave
// the stored value unchanged; the sku and product_id are never touched.
func updateCatalogRow(ctx context.Context, tx pgx.Tx, q *db.Queries, tenant uuid.UUID, plan *rowPlan) (bool, error) {
	row := plan.row
	changed := false
	v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: row.SKU})
	if err != nil {
		return false, &ValidationError{Rows: []RowError{{Row: row.Row, Column: "sku", Message: "the variant is gone"}}}
	}
	if row.Description != "" || row.Specs != nil {
		p, err := q.GetProduct(ctx, db.GetProductParams{TenantID: tenant, ID: v.ProductID})
		if err != nil {
			return false, &ValidationError{Rows: []RowError{{Row: row.Row, Column: "product_title", Message: "the variant's product is gone"}}}
		}
		title := p.Title
		curDesc := ""
		if p.Description.Valid {
			curDesc = p.Description.String
		}
		if row.Description != "" && row.Description != curDesc {
			changed = true
		}
		if row.Specs != nil && !jsonEqual(p.Specs, row.Specs) {
			changed = true
		}
		if changed {
			// UpdateProduct resolves blank-leaves-unchanged itself; pass
			// through only the fields this row touches.
			descArg, specsArg := "", json.RawMessage(nil)
			if row.Description != "" && row.Description != p.Description.String {
				descArg = row.Description
			} else if p.Description.Valid {
				descArg = p.Description.String
			}
			if row.Specs != nil {
				specsArg = row.Specs
			} else {
				specsArg = json.RawMessage(p.Specs)
			}
			if err := UpdateProduct(ctx, tx, tenant, p.ID, title, descArg, specsArg); err != nil {
				return false, err
			}
		}
	}
	upd := VariantUpdate{}
	if row.Attrs != nil && !jsonEqual(v.Attrs, row.Attrs) {
		upd.Attrs = row.Attrs
		changed = true
	}
	if row.Price != nil && !moneyEqual(*row.Price, v.Price) {
		upd.Price = row.Price
		changed = true
	}
	if row.SalePrice != nil && (!v.SalePrice.Valid || !moneyEqual(*row.SalePrice, v.SalePrice)) {
		upd.SalePrice = row.SalePrice
		changed = true
	}
	if changed {
		if err := UpdateVariant(ctx, tx, tenant, v.ID, upd); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func setRowStatus(ctx context.Context, q *db.Queries, tenant, importID uuid.UUID, row ImportRow, status string) error {
	n, err := q.UpdateImportRowStatus(ctx, db.UpdateImportRowStatusParams{
		TenantID: tenant, ImportID: importID, RowNo: int32(row.Row), Status: status,
	})
	if err != nil || n == 0 {
		return fmt.Errorf("inventory: record row %d status: %w", row.Row, err)
	}
	return nil
}

// stockPhase moves stock in one short transaction PER SKU (never holding two
// SKUs' locks at once — CONCEPT §8.2): the atomic conditional update plus
// one 'receive' movement per nonzero component (opening_stock, receive),
// then the row's applied mark — all in the same transaction, so a step is
// never half-recorded. Rows without a stock step, and rows already applied,
// are skipped. MaxStockSteps (the interruption hook) stops between steps
// with ErrStopped, leaving the import pending.
func stockPhase(ctx context.Context, b Beginner, tenant, importID uuid.UUID, plans map[int]*rowPlan, opts ApplyOptions) error {
	steps := 0
	for _, plan := range orderPlans(plans) {
		if !plan.needsStock {
			continue
		}
		if plan.opening <= 0 && plan.receive <= 0 {
			continue
		}
		row := plan.row
		err := scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
			v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: row.SKU})
			if err != nil {
				return fmt.Errorf("inventory: stock step for row %d: variant %q gone: %w", row.Row, row.SKU, err)
			}
			// One conditional update per nonzero component (each fits int32
			// by validation, so no Go-side wraparound; a Postgres-side
			// overflow aborts the step with the import pending — never a
			// silent wrap), then that component's 'receive' movement, then
			// the row's applied mark — all in this one transaction.
			for _, part := range []int{plan.opening, plan.receive} {
				if part <= 0 {
					continue
				}
				moved, err := q.AdjustStockLevel(ctx, db.AdjustStockLevelParams{
					TenantID: tenant, VariantID: v.ID, Qty: int32(part),
				})
				if err != nil {
					return fmt.Errorf("inventory: stock step for row %d: %w", row.Row, err)
				}
				if moved == 0 {
					return fmt.Errorf("inventory: stock step for row %d: variant %q gone", row.Row, row.SKU)
				}
				if err := q.InsertStockMovement(ctx, db.InsertStockMovementParams{
					TenantID: tenant, VariantID: v.ID, Delta: int32(part), Reason: KindReceive,
				}); err != nil {
					return fmt.Errorf("inventory: stock step for row %d: %w", row.Row, err)
				}
			}
			return setRowStatus(ctx, q, tenant, importID, row, "applied")
		})
		if err != nil {
			return err
		}
		steps++
		if opts.MaxStockSteps > 0 && steps >= opts.MaxStockSteps {
			return ErrStopped
		}
	}
	return nil
}

// finalizeImport marks the import applied once no pending row remains. (A
// resume that finds every row already applied lands here with nothing to do —
// the duplicate 409 upstream is what a merchant normally sees instead.)
func finalizeImport(ctx context.Context, b Beginner, tenant, importID uuid.UUID) error {
	return scopedWrite(ctx, b, tenant, func(ctx context.Context, q *db.Queries) error {
		stored, err := q.ListImportRows(ctx, db.ListImportRowsParams{TenantID: tenant, ImportID: importID})
		if err != nil {
			return err
		}
		for _, r := range stored {
			if r.Status == "pending" {
				return fmt.Errorf("inventory: row %d still pending at finalize", r.RowNo)
			}
		}
		var appliedAt pgtype.Timestamptz
		if err := appliedAt.Scan(time.Now()); err != nil {
			return err
		}
		n, err := q.UpdateImportStatus(ctx, db.UpdateImportStatusParams{
			TenantID: tenant, ID: importID, Status: "applied", AppliedAt: appliedAt,
		})
		if err != nil || n == 0 {
			return fmt.Errorf("inventory: mark import applied: %w", err)
		}
		return nil
	})
}
