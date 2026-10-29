package inventory_test

// T16 domain tests: product/variant CRUD, manual adjustments with idempotency,
// CSV parsing, and the import pipeline (apply, resume, duplicate detection,
// failure atomicity). Every test runs on a throwaway migrated + seeded
// database under BOTH owner models, through store.WithTenant — the same
// scoping the console uses.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/inventory"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

// Fixture ids (fixtures/catalog_seed.json): tenant A (Dhaka Threads) with the
// Flash Sale Panjabi product (d01) and its M variant (e01, stock 20).
var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
	prodA   = uuid.MustParse("a0000000-0000-4000-8000-000000000d01")
	varMM   = uuid.MustParse("a0000000-0000-4000-8000-000000000e01")
)

type env struct {
	ctx  context.Context
	pool *pgxpool.Pool
}

func newEnv(t *testing.T, owner storetest.Owner) env {
	t.Helper()
	ctx := context.Background()
	d := storetest.NewDB(t, owner)
	conn, err := pgx.Connect(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, conn, f); err != nil {
		t.Fatalf("seed as %s: %v", d.OwnerUser, err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return env{ctx: ctx, pool: pool}
}

func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	t.Helper()
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// scopedTx opens a tenant-scoped transaction; the caller owns COMMIT/ROLLBACK.
func scopedTx(t *testing.T, e env, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	return tx
}

func qtyOf(t *testing.T, e env, tenant, variant uuid.UUID) int {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer tx.Rollback(e.ctx)
	qty, err := db.New(tx).GetStockQty(e.ctx, db.GetStockQtyParams{TenantID: tenant, VariantID: variant})
	if err != nil {
		t.Fatalf("read stock: %v", err)
	}
	return int(qty)
}

func movements(t *testing.T, e env, tenant, variant uuid.UUID, reason string) int {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer tx.Rollback(e.ctx)
	var n int
	if err := tx.QueryRow(e.ctx, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = $3`,
		tenant, variant, reason).Scan(&n); err != nil {
		t.Fatalf("count movements: %v", err)
	}
	return n
}

// TestProductVariantCRUD is the domain round-trip: create product → create
// variant (stock 0, no movement) → update price → adjust +5 → qty 5.
func TestProductVariantCRUD(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		tx := scopedTx(t, e, tenantA)
		pid, err := inventory.CreateProduct(e.ctx, tx, tenantA, "Test Kurta", "A test kurta.", jsonRaw(`{"fabric":"cotton"}`))
		if err != nil {
			t.Fatalf("create product: %v", err)
		}
		vid, err := inventory.CreateVariant(e.ctx, tx, tenantA, pid, "KUR-RED-M", jsonRaw(`{"color":"red"}`), 999, nil, nil)
		if err != nil {
			t.Fatalf("create variant: %v", err)
		}
		price := 899.0
		if err := inventory.UpdateVariant(e.ctx, tx, tenantA, vid, inventory.VariantUpdate{Price: &price}); err != nil {
			t.Fatalf("update variant: %v", err)
		}
		qty, applied, err := inventory.AdjustStock(e.ctx, tx, tenantA, vid, 5, inventory.KindReceive, "k1",
			inventory.StockParamsHash(vid, 5, inventory.KindReceive))
		if err != nil || !applied || qty != 5 {
			t.Fatalf("adjust: qty=%d applied=%v err=%v, want 5/true/nil", qty, applied, err)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if got := qtyOf(t, e, tenantA, vid); got != 5 {
			t.Errorf("qty = %d, want 5", got)
		}
		if n := movements(t, e, tenantA, vid, "receive"); n != 1 {
			t.Errorf("receive movements = %d, want 1", n)
		}
		// The 0-opening wrote no movement row.
		if n := movements(t, e, tenantA, vid, "seed"); n != 0 {
			t.Errorf("opening wrote %d movements, want 0", n)
		}
	})
}

// TestAdjustBelowZero: a negative move past 0 is refused, writes nothing (no
// movement row), and keeps the idempotency key (a retry refuses too).
func TestAdjustBelowZero(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		before := qtyOf(t, e, tenantA, varMM)
		tx := scopedTx(t, e, tenantA)
		_, _, err := inventory.AdjustStock(e.ctx, tx, tenantA, varMM, -(before + 1), inventory.KindAdjust, "below-zero",
			inventory.StockParamsHash(varMM, -(before+1), inventory.KindAdjust))
		if !errors.Is(err, inventory.ErrBelowZero) {
			t.Fatalf("adjust past zero: err=%v, want ErrBelowZero", err)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before {
			t.Errorf("qty = %d, want unchanged %d", got, before)
		}
		if n := movements(t, e, tenantA, varMM, "adjust"); n != 0 {
			t.Errorf("refused adjust wrote %d movements, want 0", n)
		}
		// The key was kept: the same retry refuses again instead of applying.
		tx2 := scopedTx(t, e, tenantA)
		_, _, err = inventory.AdjustStock(e.ctx, tx2, tenantA, varMM, -(before + 1), inventory.KindAdjust, "below-zero",
			inventory.StockParamsHash(varMM, -(before+1), inventory.KindAdjust))
		_ = tx2.Rollback(e.ctx)
		if !errors.Is(err, inventory.ErrBelowZero) {
			t.Errorf("retry of a refused key: err=%v, want ErrBelowZero", err)
		}
	})
}

// TestAdjustIdempotency: the same key + same params moves stock once (the
// replay reports the current qty with applied=false); the same key with
// different params is a 409-style conflict.
func TestAdjustIdempotency(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		before := qtyOf(t, e, tenantA, varMM)
		adjust := func(delta int, key string) (int, bool, error) {
			tx := scopedTx(t, e, tenantA)
			defer tx.Rollback(e.ctx)
			qty, applied, err := inventory.AdjustStock(e.ctx, tx, tenantA, varMM, delta, inventory.KindReceive, key,
				inventory.StockParamsHash(varMM, delta, inventory.KindReceive))
			if err == nil {
				if err := tx.Commit(e.ctx); err != nil {
					t.Fatal(err)
				}
			}
			return qty, applied, err
		}
		qty, applied, err := adjust(3, "dup-key")
		if err != nil || !applied || qty != before+3 {
			t.Fatalf("first move: qty=%d applied=%v err=%v", qty, applied, err)
		}
		qty, applied, err = adjust(3, "dup-key")
		if err != nil || applied || qty != before+3 {
			t.Fatalf("replay: qty=%d applied=%v err=%v, want %d/false/nil", qty, applied, err, before+3)
		}
		if _, _, err := adjust(4, "dup-key"); !errors.Is(err, inventory.ErrKeyConflict) {
			t.Fatalf("key reuse with different params: err=%v, want ErrKeyConflict", err)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before+3 {
			t.Errorf("qty = %d, want %d (moved once)", got, before+3)
		}
	})
}

// TestParseCSV covers the pure parser: the forced schema (exact set, any
// order), both attrs forms, specs as-is, and row numbering (data rows are
// 1-based; the header is not counted; row 0 is file-level).
func TestParseCSV(t *testing.T) {
	header := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs"
	rows, errs := inventory.ParseAndValidate([]byte(header + "\n" +
		"Kurta,A kurta,KUR-1,color=red;size=M,999,,10,5,{\"fabric\":\"cotton\"}\n" +
		"Kurta,,KUR-2,{\"color\":\"blue\"},899,799,,,\n"))
	if len(errs) != 0 {
		t.Fatalf("valid csv: %v", errs)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].Row != 1 || rows[1].Row != 2 {
		t.Fatalf("row numbers %d/%d, want 1/2", rows[0].Row, rows[1].Row)
	}
	if rows[0].OpeningStock == nil || *rows[0].OpeningStock != 10 || rows[0].Receive == nil || *rows[0].Receive != 5 {
		t.Fatalf("row 1 stock fields: %+v", rows[0])
	}
	if string(rows[0].Attrs) != `{"color":"red","size":"M"}` {
		t.Fatalf("k=v attrs: %s", rows[0].Attrs)
	}
	if string(rows[1].Attrs) != `{"color":"blue"}` {
		t.Fatalf("json attrs: %s", rows[1].Attrs)
	}

	// Unknown + missing columns are file-level errors naming the column.
	_, errs = inventory.ParseAndValidate([]byte("product_title,sku,bogus\nA,S,1\n"))
	if len(errs) == 0 {
		t.Fatal("bad header accepted")
	}
	seen := map[string]bool{}
	for _, e := range errs {
		if e.Row != 0 {
			t.Errorf("header error on row %d, want file-level (0)", e.Row)
		}
		seen[e.Column] = true
	}
	for _, col := range []string{"description", "bogus"} {
		if !seen[col] {
			t.Errorf("header errors %v do not name %q", errs, col)
		}
	}

	// A bad price on the 4th data row is a 422 naming row 4 + column.
	_, errs = inventory.ParseAndValidate([]byte(header + "\n" +
		"A,,S-1,,10,,0,0,\nA,,S-2,,10,,0,0,\nA,,S-3,,10,,0,0,\nA,,S-4,,lots,,0,0,\n"))
	if len(errs) != 1 || errs[0].Row != 4 || errs[0].Column != "price" {
		t.Fatalf("bad price errors = %+v, want one error on row 4 column price", errs)
	}

	// Bad attrs, negative stock, non-integer receive.
	_, errs = inventory.ParseAndValidate([]byte(header + "\n" +
		"A,,S-1,notpairs,10,,0,0,\n" +
		"A,,S-2,,10,,-1,0,\n" +
		"A,,S-3,,10,,,1.5,\n"))
	if len(errs) != 3 {
		t.Fatalf("errors = %+v, want 3", errs)
	}
	byRow := map[int]string{}
	for _, e := range errs {
		byRow[e.Row] = e.Column
	}
	if byRow[1] != "attrs" || byRow[2] != "opening_stock" || byRow[3] != "receive" {
		t.Fatalf("columns by row = %v", byRow)
	}
}

// TestImportApplyResumeAndDuplicates walks the whole pipeline: apply (creates
// + updates + receive), interruption (ErrStopped) + resume, re-upload 409,
// and confirmed new receipt. Final stock is exact.
func TestImportApplyResumeAndDuplicates(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		file := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs\n" +
			"Flash Sale Panjabi,,PJB-BLU-M,,1900,,0,7,\n" +
			"New Kurta,A new kurta,KUR-NEW-1,color=green,1200,,4,3,\n"
		before := qtyOf(t, e, tenantA, varMM)

		// Interrupted apply: one stock step, then the injected stop.
		res, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "f.csv", []byte(file), false,
			inventory.ApplyOptions{MaxStockSteps: 1})
		if !errors.Is(err, inventory.ErrStopped) {
			t.Fatalf("interrupted upload: res=%+v err=%v, want ErrStopped", res, err)
		}
		if res == nil || res.Status != "pending" {
			t.Fatalf("interrupted upload result = %+v, want pending", res)
		}

		// Resume finishes only the missing steps: row 1 (+7) then row 2
		// (create + opening 4 + receive 3).
		res, err = inventory.UploadImport(e.ctx, e.pool, tenantA, "f.csv", []byte(file), false, inventory.ApplyOptions{})
		if err != nil || res.Status != "applied" {
			t.Fatalf("resume: res=%+v err=%v", res, err)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before+7 {
			t.Errorf("PJB-BLU-M qty = %d, want %d", got, before+7)
		}
		var newID uuid.UUID
		tx := scopedTx(t, e, tenantA)
		if err := tx.QueryRow(e.ctx, `SELECT id FROM variants WHERE tenant_id = $1 AND sku = 'KUR-NEW-1'`,
			tenantA).Scan(&newID); err != nil {
			t.Fatalf("created variant: %v", err)
		}
		_ = tx.Rollback(e.ctx)
		if got := qtyOf(t, e, tenantA, newID); got != 7 {
			t.Errorf("new variant qty = %d, want 4 + 3", got)
		}

		// A fully applied file re-uploaded is refused with AlreadyApplied.
		_, err = inventory.UploadImport(e.ctx, e.pool, tenantA, "f.csv", []byte(file), false, inventory.ApplyOptions{})
		var applied *inventory.AlreadyAppliedError
		if !errors.As(err, &applied) {
			t.Fatalf("re-upload: err=%v, want AlreadyAppliedError", err)
		}
		if !strings.Contains(applied.Error(), "already applied on") {
			t.Fatalf("re-upload message %q does not name the date", applied.Error())
		}

		// Confirmed as a new receipt, the same file applies again (new id,
		// receive deltas only: the opening stock belonged to the import that
		// created the variant, so row 2 adds 3, not 4+3).
		res, err = inventory.UploadImport(e.ctx, e.pool, tenantA, "f.csv", []byte(file), true, inventory.ApplyOptions{})
		if err != nil || res.Status != "applied" {
			t.Fatalf("new receipt: res=%+v err=%v", res, err)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before+14 {
			t.Errorf("PJB-BLU-M qty after new receipt = %d, want %d", got, before+14)
		}
		if got := qtyOf(t, e, tenantA, newID); got != 10 {
			t.Errorf("new variant qty after new receipt = %d, want 10 (receive only)", got)
		}
	})
}

// TestImportBadRowWritesNothing: a bad row (price on row 2) fails validation
// with the row + column named and leaves the catalog and stock untouched.
func TestImportBadRowWritesNothing(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		before := qtyOf(t, e, tenantA, varMM)
		file := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs\n" +
			"Flash Sale Panjabi,,PJB-BLU-M,,1900,,0,7,\n" +
			"New Kurta,,KUR-BAD-1,,oops,,5,0,\n"
		_, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "bad.csv", []byte(file), false, inventory.ApplyOptions{})
		var verr *inventory.ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("bad import: err=%v, want ValidationError", err)
		}
		if len(verr.Rows) != 1 || verr.Rows[0].Row != 2 || verr.Rows[0].Column != "price" {
			t.Fatalf("errors = %+v, want one error on row 2 column price", verr.Rows)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before {
			t.Errorf("qty moved to %d, want unchanged %d", got, before)
		}
		tx := scopedTx(t, e, tenantA)
		defer tx.Rollback(e.ctx)
		var n int
		if err := tx.QueryRow(e.ctx, `SELECT count(*) FROM variants WHERE tenant_id = $1 AND sku = 'KUR-BAD-1'`, tenantA).Scan(&n); err != nil || n != 0 {
			t.Errorf("bad import created the variant (n=%d err=%v)", n, err)
		}
		if err := tx.QueryRow(e.ctx, `SELECT count(*) FROM csv_imports WHERE tenant_id = $1 AND file_sha256 = $2`,
			tenantA, "x").Scan(&n); err != nil {
			t.Fatal(err)
		}
	})
}

// TestImportValidationRules: an existing sku under a different product title,
// a title matching several products, and blank-cells-leave-unchanged.
func TestImportValidationRules(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Two products sharing one title.
		mkProduct := func(title string) {
			tx := scopedTx(t, e, tenantA)
			if _, err := inventory.CreateProduct(e.ctx, tx, tenantA, title, "", nil); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		mkProduct("Shared Title")
		mkProduct("Shared Title")

		header := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs\n"
		// A row for an existing sku under a different product title.
		_, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "w.csv",
			[]byte(header+"Basic T-Shirt,,PJB-BLU-M,,1900,,0,0,\n"), false, inventory.ApplyOptions{})
		var verr *inventory.ValidationError
		if !errors.As(err, &verr) || len(verr.Rows) != 1 || verr.Rows[0].Column != "product_title" {
			t.Fatalf("title-mismatch: err=%v", err)
		}
		// A title matching two products.
		_, err = inventory.UploadImport(e.ctx, e.pool, tenantA, "s.csv",
			[]byte(header+"Shared Title,,KUR-SHARED-1,,100,,0,0,\n"), false, inventory.ApplyOptions{})
		if !errors.As(err, &verr) || len(verr.Rows) != 1 || verr.Rows[0].Column != "product_title" {
			t.Fatalf("shared title: err=%v", err)
		}
		// Blank cells leave the stored price alone; the non-blank receive
		// still applies.
		before := qtyOf(t, e, tenantA, varMM)
		res, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "b.csv",
			[]byte(header+",,PJB-BLU-M,,,,,2,\n"), false, inventory.ApplyOptions{})
		if err != nil || res.Status != "applied" {
			t.Fatalf("blank update: res=%+v err=%v", res, err)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != before+2 {
			t.Fatalf("qty = %d, want %d", got, before+2)
		}
		tx := scopedTx(t, e, tenantA)
		defer tx.Rollback(e.ctx)
		var price string
		if err := tx.QueryRow(e.ctx, `SELECT price::text FROM variants WHERE tenant_id = $1 AND id = $2`,
			tenantA, varMM).Scan(&price); err != nil {
			t.Fatal(err)
		}
		if price != "1850.00" {
			t.Errorf("blank price cell overwrote the price: %s", price)
		}
	})
}

// TestConcurrentAdjustmentsLoseNothing: 50 parallel +2 manual moves, 50
// parallel order-style -1 decrements and one import receive (+30) racing on
// the same variant land exactly (no lost updates — every step is one atomic
// statement).
func TestConcurrentAdjustmentsLoseNothing(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		before := qtyOf(t, e, tenantA, varMM)
		var wg sync.WaitGroup
		errs := make(chan error, 200)
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				tx, err := e.pool.Begin(e.ctx)
				if err != nil {
					errs <- err
					return
				}
				defer tx.Rollback(context.Background())
				if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
					errs <- err
					return
				}
				key := fmt.Sprintf("race-%d", i)
				_, _, err = inventory.AdjustStock(e.ctx, tx, tenantA, varMM, 2, inventory.KindAdjust, key,
					inventory.StockParamsHash(varMM, 2, inventory.KindAdjust))
				if err != nil {
					errs <- err
					return
				}
				errs <- tx.Commit(e.ctx)
			}(i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				tx, err := e.pool.Begin(e.ctx)
				if err != nil {
					errs <- err
					return
				}
				defer tx.Rollback(context.Background())
				if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
					errs <- err
					return
				}
				// The T8 order_commit decrement shape: one conditional update.
				tag, err := tx.Exec(e.ctx, `UPDATE stock_levels SET qty = qty - 1
					WHERE tenant_id = $1 AND variant_id = $2 AND qty >= 1`, tenantA, varMM)
				if err != nil || tag.RowsAffected() != 1 {
					errs <- fmt.Errorf("decrement: %v tag %v", err, tag)
					return
				}
				errs <- tx.Commit(e.ctx)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			file := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs\n" +
				"Flash Sale Panjabi,,PJB-BLU-M,,,,,30,\n"
			_, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "race.csv", []byte(file), false, inventory.ApplyOptions{})
			errs <- err
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent step: %v", err)
			}
		}
		want := before + 50*2 - 50 + 30
		if got := qtyOf(t, e, tenantA, varMM); got != want {
			t.Errorf("qty = %d, want exactly %d", got, want)
		}
	})
}

// TestConfirmedResume: an interrupted CONFIRMED upload re-confirmed resumes
// the same receipt instead of stacking a second one.
func TestConfirmedResume(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		file := "product_title,description,sku,attrs,price,sale_price,opening_stock,receive,specs\n" +
			"Flash Sale Panjabi,,PJB-BLU-M,,,,,7,\n" +
			"Flash Sale Panjabi,,PJB-BLU-L,,,,,5,\n"
		beforeM := qtyOf(t, e, tenantA, varMM)
		var varL uuid.UUID
		tx := scopedTx(t, e, tenantA)
		if err := tx.QueryRow(e.ctx, `SELECT id FROM variants WHERE tenant_id = $1 AND sku = 'PJB-BLU-L'`,
			tenantA).Scan(&varL); err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback(e.ctx)
		beforeL := qtyOf(t, e, tenantA, varL)

		first, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "c.csv", []byte(file), true,
			inventory.ApplyOptions{MaxStockSteps: 1})
		if !errors.Is(err, inventory.ErrStopped) || first.Status != "pending" {
			t.Fatalf("interrupted confirm: res=%+v err=%v", first, err)
		}
		second, err := inventory.UploadImport(e.ctx, e.pool, tenantA, "c.csv", []byte(file), true, inventory.ApplyOptions{})
		if err != nil || second.Status != "applied" {
			t.Fatalf("re-confirm: res=%+v err=%v", second, err)
		}
		if second.ImportID != first.ImportID {
			t.Errorf("re-confirm created %s, want resume of %s", second.ImportID, first.ImportID)
		}
		if got := qtyOf(t, e, tenantA, varMM); got != beforeM+7 {
			t.Errorf("M qty = %d, want %d", got, beforeM+7)
		}
		if got := qtyOf(t, e, tenantA, varL); got != beforeL+5 {
			t.Errorf("L qty = %d, want %d", got, beforeL+5)
		}
	})
}

func jsonRaw(s string) []byte { return []byte(s) }
