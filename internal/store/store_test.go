package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
	chanA   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	chanB   = uuid.MustParse("b0000000-0000-4000-8000-000000000c01")
	prodA   = uuid.MustParse("a0000000-0000-4000-8000-000000000d01")
	prodB   = uuid.MustParse("b0000000-0000-4000-8000-000000000d01")
	varA    = uuid.MustParse("a0000000-0000-4000-8000-000000000e01")
)

// tenantTables is every tenant-scoped table (§6). All must fail closed.
var tenantTables = []string{
	"tenants", "channel_accounts", "tenant_settings", "customers", "conversations",
	"messages", "jobs", "products", "variants", "stock_levels", "stock_movements",
	"orders", "order_items", "payment_verifications", "pending_news",
}

// frozenStates are the §7.3 state names (10 main path + 5 branch).
var frozenStates = []string{
	"new", "greeting", "product_lookup", "variant_select", "availability",
	"checkout_collect", "payment_route", "awaiting_verification", "order_committed", "confirmed",
	"sold_out", "waitlist_offer", "closed_soldout", "escalated", "closed_timeout",
}

// setup returns a fresh migrated + seeded database: owner conn and app pool.
func setup(t *testing.T) (context.Context, *pgx.Conn, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dsn := storetest.NewDB(t)

	owner, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(context.Background()) })
	f, err := store.LoadFixture("../../fixtures/catalog_seed.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, owner, f); err != nil {
		t.Fatalf("seed: %v", err)
	}

	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, owner, pool
}

// inTenant runs fn in an app-role transaction scoped to tenant, then rolls back.
func inTenant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	return fn(tx)
}

func count(t *testing.T, ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, table string) int {
	t.Helper()
	var n int
	if err := q.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// schemaSnapshot captures columns, constraints, indexes, policies, RLS flags and grants.
func schemaSnapshot(t *testing.T, ctx context.Context, conn *pgx.Conn) string {
	t.Helper()
	var s string
	err := conn.QueryRow(ctx, `
		SELECT concat_ws(E'\n',
		  (SELECT string_agg(table_name||'.'||column_name||':'||data_type||':'||is_nullable||':'||coalesce(column_default,''), ',' ORDER BY table_name, column_name)
		     FROM information_schema.columns WHERE table_schema = 'public'),
		  (SELECT string_agg(conrelid::regclass||'.'||conname||':'||pg_get_constraintdef(oid), ',' ORDER BY 1)
		     FROM pg_constraint WHERE connamespace = 'public'::regnamespace),
		  (SELECT string_agg(indexdef, ',' ORDER BY indexdef) FROM pg_indexes WHERE schemaname = 'public'),
		  (SELECT string_agg(tablename||'.'||policyname||':'||coalesce(qual,'')||':'||coalesce(with_check,''), ',' ORDER BY 1)
		     FROM pg_policies WHERE schemaname = 'public'),
		  (SELECT string_agg(relname||':'||relrowsecurity||relforcerowsecurity||':'||coalesce(relacl::text,''), ',' ORDER BY relname)
		     FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r','S')),
		  (SELECT count(*)::text FROM goose_db_version))`).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMigrateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dsn := storetest.NewDB(t) // first run
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	before := schemaSnapshot(t, ctx, conn)
	results, err := store.Migrate(ctx, dsn) // second run
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("second migrate applied %d migrations, want 0", len(results))
	}
	if after := schemaSnapshot(t, ctx, conn); after != before {
		t.Fatalf("schema changed on re-run:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestAppPoolIsFenced(t *testing.T) {
	ctx, _, pool := setup(t)
	var current, session string
	var super, bypass bool
	err := pool.QueryRow(ctx, `
		SELECT current_user, session_user, r.rolsuper, r.rolbypassrls
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&current, &session, &super, &bypass)
	if err != nil {
		t.Fatal(err)
	}
	if current != store.AppRole || super || bypass {
		t.Fatalf("app pool runs as %q (super=%v bypassrls=%v), want %s/false/false", current, super, bypass, store.AppRole)
	}
	t.Logf("session_user=%s current_user=%s rolsuper=%v rolbypassrls=%v", session, current, super, bypass)
}

func TestRLSFailsClosedWithoutTenant(t *testing.T) {
	ctx, owner, pool := setup(t)

	// Sanity: the seed is really there (owner is a superuser here and bypasses RLS).
	if n := count(t, ctx, owner, "products"); n != 4 {
		t.Fatalf("owner sees %d products, want 4", n)
	}
	for _, table := range tenantTables {
		if n := count(t, ctx, pool, table); n != 0 {
			t.Errorf("%s: %d rows visible with no tenant set, want 0", table, n)
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO products (tenant_id, title) VALUES ($1, 'x')`, tenantA)
	if code := pgCode(err); code != "42501" { // insufficient_privilege: RLS WITH CHECK
		t.Errorf("insert without tenant: err=%v (code %q), want RLS violation 42501", err, code)
	}

	// The setting is transaction-local: after commit, the same connection is closed again.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithTenant(ctx, tx, tenantA); err != nil {
		t.Fatal(err)
	}
	if n := count(t, ctx, tx, "products"); n != 2 {
		t.Fatalf("tenant A sees %d products in tx, want 2", n)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, ctx, conn, "products"); n != 0 {
		t.Fatalf("after commit the same connection sees %d products, want 0", n)
	}
}

func TestWithTenantRejectsNilTenant(t *testing.T) {
	ctx, _, pool := setup(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, uuid.Nil); err == nil {
		t.Fatal("WithTenant(uuid.Nil) succeeded, want error")
	}
}

func TestTenantIsolation(t *testing.T) {
	ctx, _, pool := setup(t)

	// Tenant B writes a customer, conversation, order and job through the app role.
	var orderB uuid.UUID
	if err := inTenantCommit(t, ctx, pool, tenantB, func(tx pgx.Tx) error {
		var cust, conv uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
			VALUES ($1, $2, 'psid-b-1') RETURNING id`, tenantB, chanB).Scan(&cust); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO conversations (tenant_id, customer_id)
			VALUES ($1, $2) RETURNING id`, tenantB, cust).Scan(&conv); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, conversation_id,
			fulfillment_state, payment_state, payment_method, phone, idempotency_key)
			VALUES ($1, 'B-0001', $2, $3, 'processing', 'awaiting_payment', 'cod', '01712345678', 'idem-b-1')
			RETURNING id`, tenantB, cust, conv).Scan(&orderB); err != nil {
			return err
		}
		// jobs.id is bigserial: this also proves default sequence privileges for the app role.
		_, err := tx.Exec(ctx, `INSERT INTO jobs (tenant_id, kind, dedupe_key) VALUES ($1, 'test', 'iso:b:1')`, tenantB)
		return err
	}); err != nil {
		t.Fatalf("tenant B writes: %v", err)
	}

	err := inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		q := db.New(tx)
		products, err := q.ListProducts(ctx, tenantA)
		if err != nil {
			return err
		}
		for _, p := range products {
			if p.TenantID != tenantA {
				t.Errorf("tenant A sees product %s of tenant %s", p.Title, p.TenantID)
			}
		}
		if len(products) != 2 {
			t.Errorf("tenant A sees %d products, want 2", len(products))
		}
		// Same SKU string exists in both tenants: A must get its own row.
		v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenantA, Sku: "TEE-BLK-M"})
		if err != nil {
			return err
		}
		if v.TenantID != tenantA {
			t.Errorf("GetVariantBySKU returned tenant %s's variant", v.TenantID)
		}
		if _, err := q.GetTenant(ctx, tenantB); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("tenant A reading tenant B: err=%v, want no rows", err)
		}
		for _, table := range []string{"orders", "customers", "conversations", "jobs"} {
			if n := count(t, ctx, tx, table); n != 0 {
				t.Errorf("tenant A sees %d of tenant B's %s", n, table)
			}
		}
		var stockB int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM stock_levels WHERE tenant_id = $1`, tenantB).Scan(&stockB); err != nil {
			return err
		}
		if stockB != 0 {
			t.Errorf("tenant A sees %d of tenant B's stock rows", stockB)
		}
		tag, err := tx.Exec(ctx, `UPDATE orders SET payment_state = 'hijacked' WHERE id = $1`, orderB)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			t.Errorf("tenant A updated tenant B's order")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Writing a row stamped with another tenant's id is rejected by WITH CHECK.
	err = inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO products (tenant_id, title) VALUES ($1, 'smuggled')`, tenantB)
		return err
	})
	if pgCode(err) != "42501" {
		t.Errorf("tenant A inserting tenant B row: err=%v, want RLS violation 42501", err)
	}
	err = inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE products SET tenant_id = $1 WHERE id = $2`, tenantB, prodA)
		return err
	})
	if pgCode(err) != "42501" {
		t.Errorf("tenant A moving its row to tenant B: err=%v, want RLS violation 42501", err)
	}
}

func inTenantCommit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	t.Helper()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

func TestCompositeFKBlocksCrossTenantLinks(t *testing.T) {
	ctx, owner, _ := setup(t)
	// The owner bypasses RLS (superuser in dev), yet still cannot link A's variant to B's product.
	_, err := owner.Exec(ctx, `INSERT INTO variants (tenant_id, product_id, sku, price) VALUES ($1, $2, 'X-1', 1)`, tenantA, prodB)
	if code := pgCode(err); code != "23503" { // foreign_key_violation
		t.Fatalf("cross-tenant variant→product link: err=%v (code %q), want 23503", err, code)
	}
	_, err = owner.Exec(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id) VALUES ($1, $2, 'x')`, tenantA, chanB)
	if code := pgCode(err); code != "23503" {
		t.Fatalf("cross-tenant customer→channel link: err=%v (code %q), want 23503", err, code)
	}
	_, err = owner.Exec(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id) VALUES ($1, $2, 'x')`, tenantA, chanA)
	if err != nil {
		t.Fatalf("same-tenant link rejected: %v", err)
	}
}

func TestStockInvariants(t *testing.T) {
	ctx, _, pool := setup(t)

	err := inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE stock_levels SET qty = qty - 1000 WHERE variant_id = $1`, varA)
		return err
	})
	if code := pgCode(err); code != "23514" { // check_violation
		t.Errorf("negative stock: err=%v (code %q), want check violation 23514", err, code)
	}

	for _, stmt := range []string{
		`UPDATE stock_movements SET delta = 0`,
		`DELETE FROM stock_movements`,
	} {
		err := inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		if code := pgCode(err); code != "42501" {
			t.Errorf("%q on append-only ledger: err=%v (code %q), want permission denied 42501", stmt, err, code)
		}
	}
	err = inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO stock_movements (tenant_id, variant_id, delta, reason) VALUES ($1, $2, -1, 'test')`, tenantA, varA)
		return err
	})
	if err != nil {
		t.Errorf("append to ledger: %v", err)
	}
	// The app role cannot create tenants (admin op).
	_, err = pool.Exec(ctx, `INSERT INTO tenants (name) VALUES ('rogue')`)
	if code := pgCode(err); code != "42501" {
		t.Errorf("app role creating tenant: err=%v (code %q), want 42501", err, code)
	}
}

func TestSeedIsIdempotent(t *testing.T) {
	ctx, owner, _ := setup(t) // seeded once
	tables := []string{"tenants", "tenant_settings", "channel_accounts", "products", "variants", "stock_levels", "stock_movements"}
	before := map[string]int{}
	for _, table := range tables {
		before[table] = count(t, ctx, owner, table)
	}
	f, err := store.LoadFixture("../../fixtures/catalog_seed.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, owner, f); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	for _, table := range tables {
		if n := count(t, ctx, owner, table); n != before[table] {
			t.Errorf("%s: %d rows after re-seed, want %d", table, n, before[table])
		}
	}
	if before["tenants"] != 2 || before["stock_movements"] != before["stock_levels"] {
		t.Errorf("seed shape: %v", before)
	}
	// Ledger matches stock: one opening movement per stock row.
	var mismatched int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM stock_levels s
		WHERE s.qty <> (SELECT coalesce(sum(delta), 0) FROM stock_movements m WHERE m.variant_id = s.variant_id)`).Scan(&mismatched); err != nil {
		t.Fatal(err)
	}
	if mismatched != 0 {
		t.Errorf("%d stock rows disagree with the ledger", mismatched)
	}
}

func TestStateNameIsFrozen(t *testing.T) {
	ctx, _, pool := setup(t)
	if len(frozenStates) != 15 {
		t.Fatalf("frozen state list has %d names, §7.3 has 15", len(frozenStates))
	}
	err := inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		var cust uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
			VALUES ($1, $2, 'psid-a-1') RETURNING id`, tenantA, chanA).Scan(&cust); err != nil {
			return err
		}
		for _, s := range frozenStates {
			if _, err := tx.Exec(ctx, `INSERT INTO conversations (tenant_id, customer_id, state_name) VALUES ($1, $2, $3)`, tenantA, cust, s); err != nil {
				t.Errorf("state %q rejected: %v", s, err)
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversations (tenant_id, customer_id, state_name) VALUES ($1, $2, 'shipped')`, tenantA, cust)
		if code := pgCode(err); code != "23514" {
			t.Errorf("unknown state accepted: err=%v (code %q), want 23514", err, code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOrderStatesAreChecked(t *testing.T) {
	ctx, _, pool := setup(t)
	fulfillment := []string{"processing", "approved", "packaging", "shipped", "delivered", "cancelled", "returned", "failed"}
	payment := []string{"awaiting_payment", "awaiting_verification", "payment_confirmed", "cancelled", "returned", "failed"}
	err := inTenant(t, ctx, pool, tenantA, func(tx pgx.Tx) error {
		var cust uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
			VALUES ($1, $2, 'psid-a-ord') RETURNING id`, tenantA, chanA).Scan(&cust); err != nil {
			return err
		}
		insert := func(f, p string) error {
			_, err := tx.Exec(ctx, `SAVEPOINT s`)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, fulfillment_state, payment_state,
				payment_method, phone, idempotency_key) VALUES ($1, $2, $3, $4, $5, 'cod', '01712345678', $2)`,
				tenantA, "A-"+uuid.NewString(), cust, f, p)
			if err != nil {
				_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT s`)
			}
			return err
		}
		for _, f := range fulfillment {
			if err := insert(f, "awaiting_payment"); err != nil {
				t.Errorf("fulfillment_state %q rejected: %v", f, err)
			}
		}
		for _, p := range payment {
			if err := insert("processing", p); err != nil {
				t.Errorf("payment_state %q rejected: %v", p, err)
			}
		}
		for _, bad := range [][2]string{{"pending", "awaiting_payment"}, {"processing", "pending"}} {
			if code := pgCode(insert(bad[0], bad[1])); code != "23514" {
				t.Errorf("orders state %v accepted or wrong error (code %q), want 23514", bad, code)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A3-5: queries name their tenant even where RLS does not apply (the superuser
// owner bypasses it), so a natural-key lookup can never return another tenant's row.
func TestQueriesAreTenantExplicit(t *testing.T) {
	ctx, owner, _ := setup(t)
	q := db.New(owner)
	for _, tenant := range []uuid.UUID{tenantA, tenantB} {
		v, err := q.GetVariantBySKU(ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: "TEE-BLK-M"})
		if err != nil {
			t.Fatal(err)
		}
		if v.TenantID != tenant {
			t.Errorf("GetVariantBySKU(%s) returned tenant %s's row", tenant, v.TenantID)
		}
		products, err := q.ListProducts(ctx, tenant)
		if err != nil {
			t.Fatal(err)
		}
		if len(products) != 2 {
			t.Errorf("ListProducts(%s) = %d rows, want 2", tenant, len(products))
		}
		s, err := q.GetStockLevel(ctx, db.GetStockLevelParams{TenantID: tenant, VariantID: v.ID})
		if err != nil || s.TenantID != tenant {
			t.Errorf("GetStockLevel(%s): %+v, %v", tenant, s, err)
		}
	}
	if _, err := q.GetStockLevel(ctx, db.GetStockLevelParams{TenantID: tenantB, VariantID: varA}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetStockLevel(tenant B, A's variant): err=%v, want no rows", err)
	}
}

// A3-5: WithTenant re-asserts the app role per transaction, so a session whose
// role was reset (DISCARD ALL from a pooler) is still fenced inside tenant work.
func TestWithTenantSurvivesDiscardAll(t *testing.T) {
	ctx, _, pool := setup(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "DISCARD ALL"); err != nil {
		t.Fatal(err)
	}
	var role string
	if err := conn.QueryRow(ctx, "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role == store.AppRole {
		t.Fatalf("DISCARD ALL did not reset the session role; test premise broken")
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := store.WithTenant(ctx, tx, tenantA); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != store.AppRole {
		t.Fatalf("inside WithTenant current_user = %q, want %s", role, store.AppRole)
	}
	var foreign int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM products WHERE tenant_id <> $1", tenantA).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	if foreign != 0 {
		t.Fatalf("after DISCARD ALL, tenant A tx sees %d foreign products", foreign)
	}
}
