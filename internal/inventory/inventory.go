// Package inventory is the T16 inventory domain: product/variant CRUD, manual
// stock adjustments and the CSV import pipeline. It has no HTTP in it — the
// console package owns routes and status codes; every function here takes the
// caller's transaction (single-tx ops assume it is already scoped with
// store.WithTenant, following the agentcfg.Save convention) except ApplyImport,
// which opens its own short transactions off a Beginner and scopes each one
// itself.
//
// The guarantees (§8 card T16, CONCEPT §4.2) live here, not in the handlers:
//
//   - Stock is never SET, only moved: AdjustStock and the import's stock steps
//     are single-statement conditional updates (qty + delta >= 0) plus a
//     stock_movements row, in one short transaction. A move that would go
//     below 0 is refused and writes nothing. No transaction holds stock row
//     locks across more than one SKU's step (the catalog phase takes none at
//     all — plain INSERT/UPDATE on products/variants only).
//   - Exactly once: manual moves carry a client idempotency key pinned to the
//     request hash; imports are identified by file content hash with
//     per-row applied/skipped statuses, so a retry, a double click, a
//     re-upload, or a resume after an interruption applies each step once.
//   - Validation first, all-or-nothing: the catalog phase is ONE transaction
//     that re-checks its rows; a conflict that appears between validation and
//     apply aborts it with the row named instead of leaving a partial import.
package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// Movement kinds for manual adjustments (CONCEPT §4.2) — stored as
// stock_movements.reason. Anything else is rejected before any write.
const (
	KindReceive = "receive"
	KindAdjust  = "adjust"
	KindReturn  = "return"
)

// Domain errors. The console maps them: ErrNotFound → 404, ErrBelowZero and
// ErrKeyConflict and ErrSKUExists → 409, the rest → 422.
var (
	ErrNotFound     = errors.New("inventory: not found in this tenant")
	ErrBelowZero    = errors.New("inventory: adjustment would take stock below zero")
	ErrKeyConflict  = errors.New("inventory: idempotency key already used with different parameters")
	ErrSKUExists    = errors.New("inventory: sku already exists in this tenant")
	ErrInvalidKind  = errors.New("inventory: kind must be one of receive, adjust, return")
	ErrZeroDelta    = errors.New("inventory: delta must be nonzero")
	ErrNoTitle      = errors.New("inventory: title is required")
	ErrNoSKU        = errors.New("inventory: sku is required")
	ErrNoPrice      = errors.New("inventory: price is required and must be >= 0")
	ErrBadPrice     = errors.New("inventory: price must be a finite number >= 0 that fits numeric(12,2)")
	ErrBadAttrs     = errors.New("inventory: attrs must be a JSON object")
	ErrBadSpecs     = errors.New("inventory: specs must be valid JSON")
	ErrBadSaleRange = errors.New("inventory: sale window start must be before end")
	ErrNoKey        = errors.New("inventory: idempotency key is required")
	ErrDeltaRange   = errors.New("inventory: delta is out of range")
)

// maxMoney is the largest value numeric(12,2) holds (9999999999.99): anything
// at or above 1e10 would die in Postgres with a 22003 instead of our 422.
const maxMoney = 1e10

// checkMoney validates an API/CSV price: finite, >= 0, fits the column.
func checkMoney(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= maxMoney {
		return ErrBadPrice
	}
	return nil
}

// numToFloat converts a numeric(12,2) column for JSON responses (NULL → nil).
func numToFloat(n pgtype.Numeric) (*float64, error) {
	if !n.Valid {
		return nil, nil
	}
	v, err := n.Float64Value()
	if err != nil {
		return nil, fmt.Errorf("inventory: unreadable price: %w", err)
	}
	f := math.Round(v.Float64*100) / 100
	return &f, nil
}

// numFromFloat encodes a validated money float as numeric(12,2).
func numFromFloat(v float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%.2f", v))
	return n
}

// nullNum is an unset (NULL) money column.
func nullNum() pgtype.Numeric { return pgtype.Numeric{} }

// SaleWindow is an optional sale interval; nil Start/End means that bound is
// open. A nil *SaleWindow leaves the column unchanged; ClearSaleWindow writes
// NULL.
type SaleWindow struct {
	Start *time.Time
	End   *time.Time
}

// toRange encodes the window as a tstzrange ([start, end) — the half-open
// form the seed and tools use for sale windows).
func (w SaleWindow) toRange() (pgtype.Range[pgtype.Timestamptz], error) {
	var r pgtype.Range[pgtype.Timestamptz]
	if w.Start != nil && w.End != nil && !w.Start.Before(*w.End) {
		return r, ErrBadSaleRange
	}
	r.Valid = true
	if w.Start == nil {
		r.LowerType = pgtype.Unbounded
	} else {
		r.LowerType = pgtype.Inclusive
		r.Lower = pgtype.Timestamptz{Time: *w.Start, Valid: true}
	}
	if w.End == nil {
		r.UpperType = pgtype.Unbounded
	} else {
		r.UpperType = pgtype.Exclusive
		r.Upper = pgtype.Timestamptz{Time: *w.End, Valid: true}
	}
	return r, nil
}

// nullRange is an unset (NULL) sale_window column.
func nullRange() pgtype.Range[pgtype.Timestamptz] { return pgtype.Range[pgtype.Timestamptz]{} }

// rangeToWindow decodes a sale_window column for JSON responses (NULL → nil).
func rangeToWindow(r pgtype.Range[pgtype.Timestamptz]) *SaleWindow {
	if !r.Valid || (r.LowerType == pgtype.Unbounded && r.UpperType == pgtype.Unbounded) {
		// An empty-but-valid range is not something we ever write; treat it
		// as unset rather than surfacing a shape the API cannot name.
		if !r.Valid {
			return nil
		}
	}
	w := &SaleWindow{}
	switch r.LowerType {
	case pgtype.Inclusive, pgtype.Exclusive:
		if r.Lower.Valid {
			t := r.Lower.Time
			w.Start = &t
		}
	}
	switch r.UpperType {
	case pgtype.Inclusive, pgtype.Exclusive:
		if r.Upper.Valid {
			t := r.Upper.Time
			w.End = &t
		}
	}
	return w
}

// emptyJSON is the default document for attrs/specs when nothing is given.
var emptyJSON = []byte("{}")

// normalizeDoc validates raw JSON (nil/blank → the empty object).
func normalizeDoc(raw json.RawMessage, emptyAsNull bool) ([]byte, error) {
	if len(raw) == 0 {
		if emptyAsNull {
			return nil, nil
		}
		return emptyJSON, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, ErrBadSpecs
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, ErrBadSpecs
	}
	return out, nil
}

// normalizeAttrs validates attrs (nil/blank → the empty object; otherwise it
// must decode to a JSON object — arrays and scalars are rejected so a typo
// cannot smuggle a non-object into the jsonb column).
func normalizeAttrs(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return emptyJSON, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, ErrBadAttrs
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, ErrBadAttrs
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, ErrBadAttrs
	}
	return out, nil
}

// CreateProduct inserts a product in the caller's (scoped) tx. An empty
// description becomes NULL (the seed convention); empty specs become '{}'.
func CreateProduct(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, title, description string, specs json.RawMessage) (uuid.UUID, error) {
	if title == "" {
		return uuid.Nil, ErrNoTitle
	}
	doc, err := normalizeDoc(specs, false)
	if err != nil {
		return uuid.Nil, err
	}
	var desc pgtype.Text
	if description != "" {
		desc = pgtype.Text{String: description, Valid: true}
	}
	return db.New(tx).InsertProduct(ctx, db.InsertProductParams{
		TenantID: tenant, Title: title, Description: desc, Specs: doc,
	})
}

// UpdateProduct rewrites a product in the caller's (scoped) tx. Blank title /
// description and empty specs leave the stored value unchanged (the CSV never
// clears a value in Sprint 1, and the API follows the same rule); a missing
// product is ErrNotFound.
func UpdateProduct(ctx context.Context, tx pgx.Tx, tenant, productID uuid.UUID, title, description string, specs json.RawMessage) error {
	q := db.New(tx)
	cur, err := q.GetProduct(ctx, db.GetProductParams{TenantID: tenant, ID: productID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("inventory: read product: %w", err)
	}
	finalTitle := cur.Title
	if title != "" {
		finalTitle = title
	}
	finalDesc := cur.Description
	if description != "" {
		finalDesc = pgtype.Text{String: description, Valid: true}
	}
	finalSpecs := cur.Specs
	if len(specs) != 0 {
		doc, err := normalizeDoc(specs, false)
		if err != nil {
			return err
		}
		finalSpecs = doc
	}
	n, err := q.UpdateProduct(ctx, db.UpdateProductParams{
		TenantID: tenant, ID: productID,
		Title: finalTitle, Description: finalDesc, Specs: finalSpecs,
	})
	if err != nil {
		return fmt.Errorf("inventory: update product: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// VariantUpdate is the set of mutable variant fields: nil (or empty attrs)
// leaves the stored value unchanged; sku is immutable by construction — it is
// not a member, so no update path can move a variant to another sku.
// ClearSalePrice / ClearSaleWindow write NULL (they win over a set value).
type VariantUpdate struct {
	Attrs           json.RawMessage
	Price           *float64
	SalePrice       *float64
	ClearSalePrice  bool
	SaleWindow      *SaleWindow
	ClearSaleWindow bool
}

// CreateVariant inserts a variant plus its stock_levels row at qty 0 in the
// caller's (scoped) tx — one transaction, no movement row for the 0 opening
// (the ledger only records moves). The product must belong to the tenant; a
// duplicate sku is ErrSKUExists.
func CreateVariant(ctx context.Context, tx pgx.Tx, tenant, productID uuid.UUID, sku string, attrs json.RawMessage, price float64, salePrice *float64, window *SaleWindow) (uuid.UUID, error) {
	if sku == "" {
		return uuid.Nil, ErrNoSKU
	}
	if err := checkMoney(price); err != nil {
		return uuid.Nil, ErrNoPrice
	}
	adoc, err := normalizeAttrs(attrs)
	if err != nil {
		return uuid.Nil, err
	}
	sale := nullNum()
	if salePrice != nil {
		if err := checkMoney(*salePrice); err != nil {
			return uuid.Nil, err
		}
		sale = numFromFloat(*salePrice)
	}
	rng := nullRange()
	if window != nil {
		rng, err = window.toRange()
		if err != nil {
			return uuid.Nil, err
		}
	}
	q := db.New(tx)
	if _, err := q.GetProduct(ctx, db.GetProductParams{TenantID: tenant, ID: productID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrNotFound
		}
		return uuid.Nil, fmt.Errorf("inventory: read product: %w", err)
	}
	id, err := q.InsertVariant(ctx, db.InsertVariantParams{
		TenantID: tenant, ProductID: productID, Sku: sku,
		Attrs: adoc, Price: numFromFloat(price), SalePrice: sale, SaleWindow: rng,
	})
	if err != nil {
		if pgCode(err) == "23505" {
			return uuid.Nil, ErrSKUExists
		}
		return uuid.Nil, fmt.Errorf("inventory: insert variant: %w", err)
	}
	if err := q.InsertStockLevel(ctx, db.InsertStockLevelParams{VariantID: id, TenantID: tenant, Qty: 0}); err != nil {
		return uuid.Nil, fmt.Errorf("inventory: insert stock level: %w", err)
	}
	return id, nil
}

// UpdateVariant applies a VariantUpdate in the caller's (scoped) tx. It never
// moves stock and never changes product_id (a row for an existing sku is
// looked up by variant id only).
func UpdateVariant(ctx context.Context, tx pgx.Tx, tenant, variantID uuid.UUID, upd VariantUpdate) error {
	q := db.New(tx)
	cur, err := q.GetVariant(ctx, db.GetVariantParams{TenantID: tenant, ID: variantID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("inventory: read variant: %w", err)
	}
	attrs := cur.Attrs
	if len(upd.Attrs) != 0 {
		adoc, err := normalizeAttrs(upd.Attrs)
		if err != nil {
			return err
		}
		attrs = adoc
	}
	price := cur.Price
	if upd.Price != nil {
		if err := checkMoney(*upd.Price); err != nil {
			return err
		}
		price = numFromFloat(*upd.Price)
	}
	sale := cur.SalePrice
	switch {
	case upd.ClearSalePrice:
		sale = nullNum()
	case upd.SalePrice != nil:
		if err := checkMoney(*upd.SalePrice); err != nil {
			return err
		}
		sale = numFromFloat(*upd.SalePrice)
	}
	rng := cur.SaleWindow
	switch {
	case upd.ClearSaleWindow:
		rng = nullRange()
	case upd.SaleWindow != nil:
		rng, err = upd.SaleWindow.toRange()
		if err != nil {
			return err
		}
	}
	n, err := q.UpdateVariant(ctx, db.UpdateVariantParams{
		TenantID: tenant, ID: variantID,
		Attrs: attrs, Price: price, SalePrice: sale, SaleWindow: rng,
	})
	if err != nil {
		return fmt.Errorf("inventory: update variant: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// StockParamsHash pins the parameters an idempotency key was first seen with:
// the same key + same hash replays, the same key + a different hash is a 409.
func StockParamsHash(variantID uuid.UUID, delta int, kind string) string {
	sum := sha256.Sum256([]byte(variantID.String() + "|" + itoa(delta) + "|" + kind))
	return hex.EncodeToString(sum[:])
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

// AdjustStock moves stock by delta (negative allowed) in the caller's tx and
// returns the new qty. applied is false on an idempotent replay (same key +
// same params: the movement happened before, stock untouched).
//
// Order of operations (the exactly-once contract):
//  1. kind and delta are validated (else nothing is written).
//  2. The variant must belong to the tenant (else ErrNotFound, key unused).
//  3. Idempotency FIRST: INSERT the key ON CONFLICT DO NOTHING. On conflict
//     the stored params hash decides: same hash → replay (current qty,
//     applied=false); different hash → ErrKeyConflict.
//  4. The conditional UPDATE (qty + delta >= 0): 0 rows → ErrBelowZero (the
//     key is KEPT — a refused change was still decided, so a retry with the
//     same key also refuses instead of applying).
//  5. The stock_movements row {delta, reason: kind}.
func AdjustStock(ctx context.Context, tx pgx.Tx, tenant, variantID uuid.UUID, delta int, kind, key, paramsHash string) (qty int, applied bool, err error) {
	switch kind {
	case KindReceive, KindAdjust, KindReturn:
	default:
		return 0, false, ErrInvalidKind
	}
	if delta == 0 {
		return 0, false, ErrZeroDelta
	}
	if int64(delta) != int64(int32(delta)) {
		return 0, false, ErrDeltaRange
	}
	if key == "" {
		return 0, false, ErrNoKey
	}
	q := db.New(tx)
	if _, err := q.GetVariant(ctx, db.GetVariantParams{TenantID: tenant, ID: variantID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		return 0, false, fmt.Errorf("inventory: read variant: %w", err)
	}
	n, err := q.InsertIdempotencyKey(ctx, db.InsertIdempotencyKeyParams{
		TenantID: tenant, Key: key, ParamsSha256: paramsHash,
	})
	if err != nil {
		return 0, false, fmt.Errorf("inventory: record idempotency key: %w", err)
	}
	if n == 0 {
		stored, err := q.GetIdempotencyParams(ctx, db.GetIdempotencyParamsParams{TenantID: tenant, Key: key})
		if err != nil {
			return 0, false, fmt.Errorf("inventory: read idempotency key: %w", err)
		}
		if stored != paramsHash {
			return 0, false, ErrKeyConflict
		}
		current, err := q.GetStockQty(ctx, db.GetStockQtyParams{TenantID: tenant, VariantID: variantID})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, ErrNotFound
		}
		if err != nil {
			return 0, false, fmt.Errorf("inventory: read stock: %w", err)
		}
		// The key was kept even for a refused change ("this change was
		// decided"): a replay re-decides the same way instead of applying.
		if int64(current)+int64(delta) < 0 {
			return 0, false, ErrBelowZero
		}
		return int(current), false, nil
	}
	moved, err := q.AdjustStockLevel(ctx, db.AdjustStockLevelParams{
		TenantID: tenant, VariantID: variantID, Qty: int32(delta),
	})
	if err != nil {
		return 0, false, fmt.Errorf("inventory: adjust stock: %w", err)
	}
	if moved == 0 {
		// 0 rows is either below-zero or a concurrently deleted variant —
		// tell them apart so a 404 never becomes a 409. The key stays either
		// way: this change was decided.
		if _, err := q.GetVariant(ctx, db.GetVariantParams{TenantID: tenant, ID: variantID}); errors.Is(err, pgx.ErrNoRows) {
			return 0, false, ErrNotFound
		} else if err != nil {
			return 0, false, fmt.Errorf("inventory: re-read variant: %w", err)
		}
		return 0, false, ErrBelowZero
	}
	if err := q.InsertStockMovement(ctx, db.InsertStockMovementParams{
		TenantID: tenant, VariantID: variantID, Delta: int32(delta), Reason: kind,
	}); err != nil {
		return 0, false, fmt.Errorf("inventory: insert stock movement: %w", err)
	}
	current, err := q.GetStockQty(ctx, db.GetStockQtyParams{TenantID: tenant, VariantID: variantID})
	if err != nil {
		return 0, false, fmt.Errorf("inventory: read stock: %w", err)
	}
	return int(current), true, nil
}

// pgCode extracts the Postgres SQLSTATE for constraint mapping (23505 =
// unique violation on the sku races the catalog transaction loses).
func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}
