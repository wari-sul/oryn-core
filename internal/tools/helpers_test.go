package tools_test

// Test harness for the T8 tools package: every test runs on a throwaway,
// migrated database under BOTH owner models (superuser / non-superuser, same
// as internal/store/storetest), seeded with the 2-tenant catalog fixture. All
// writes run through store.WithTenant so RLS exercises the same queries the
// orchestrator's turn transactions run.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// The fixture ids the tools tests ride on (fixtures/catalog_seed.json): tenant
// A, its mock channel account, the Flash Sale Panjabi product (d01) and its M
// variant (e01 — sale 1290 / regular 1850, stock 20).
var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	chanA   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	varMM   = uuid.MustParse("a0000000-0000-4000-8000-000000000e01")
)

// env is a seeded throwaway database plus a pool that connects as the owner.
type env struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	owner string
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
	return env{ctx: ctx, pool: pool, owner: string(d.OwnerUser)}
}

// eachOwner runs the test once per owner model — RLS must behave identically
// when the database owner cannot bypass it.
func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	t.Helper()
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// scopedTx opens a tenant-scoped transaction for direct SQL in tests. The
// caller owns COMMIT/ROLLBACK (see mustTx for the rollback-on-exit variant).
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

// mustTx is scopedTx that rolls back on exit: for tests whose writes only
// feed the row they are called from (never read back through a different
// transaction). Tests that read back what they wrote commit explicitly.
func mustTx(t *testing.T, e env, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	t.Cleanup(func() { _ = tx.Rollback(e.ctx) })
	return tx
}

// seedConversation inserts one customer + one conversation (state_name
// 'product_lookup') with the given state blob under the tenant, in ONE
// committed transaction, and returns both ids. The external id is suffixed so
// the UNIQUE (tenant, channel, external_id) index never trips across calls.
func seedConversation(t *testing.T, e env, tenant, channel uuid.UUID, external string, state map[string]any) (uuid.UUID, uuid.UUID) {
	t.Helper()
	blob, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	tx := scopedTx(t, e, tenant)
	var custID, convID uuid.UUID
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO customers (tenant_id, channel_account_id, external_id)
		VALUES ($1, $2, $3) RETURNING id`,
		tenant, channel, external+"-"+uuid.NewString()[:8]).Scan(&custID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO conversations (tenant_id, customer_id, state_name, state, last_msg_at)
		VALUES ($1, $2, 'product_lookup', $3, now()) RETURNING id`,
		tenant, custID, blob).Scan(&convID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	return convID, custID
}

// convState reads conversations.state back through a fresh scoped tx (the
// tool's own writes have committed by then).
func convState(t *testing.T, e env, tenant, conv uuid.UUID) map[string]any {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer func() { _ = tx.Rollback(e.ctx) }()
	var blob []byte
	if err := tx.QueryRow(e.ctx, `
		SELECT state FROM conversations WHERE tenant_id = $1 AND id = $2`,
		tenant, conv).Scan(&blob); err != nil {
		t.Fatalf("read conversation state: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(blob, &m); err != nil {
		t.Fatalf("conversation state unreadable: %v", err)
	}
	return m
}

// setState replaces conversations.state wholesale (quote-math tests patch a
// conversation pinned to another config version first).
func setState(t *testing.T, e env, tenant, conv uuid.UUID, stateJSON string) {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	if _, err := tx.Exec(e.ctx, `
		UPDATE conversations SET state = $2::jsonb WHERE tenant_id = $1 AND id = $3`,
		tenant, stateJSON, conv); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
}

// scalar[T] runs one single-value query in a fresh scoped tx.
func scalar[T any](t *testing.T, e env, tenant uuid.UUID, sql string, args ...any) T {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer func() { _ = tx.Rollback(e.ctx) }()
	var out T
	if err := tx.QueryRow(e.ctx, sql, args...).Scan(&out); err != nil {
		t.Fatalf("scalar %s: %v", sql, err)
	}
	return out
}

// run invokes one registered tool inside its own tenant-scoped transaction
// (the §7.2 way: the tool never commits — the CALLER does). commit makes the
// successful call's writes real; a call that returns an error rolls back by
// construction (the transaction carries whatever partial writes the tool made
// — the sold-out envelope beside ErrSoldOut is one of those).
func run(t *testing.T, e env, tenant, conv uuid.UUID, name, args string, commit bool) (string, error) {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer func() { _ = tx.Rollback(e.ctx) }()
	res, err := tools.NewRegistry().Execute(e.ctx, tx, tenant, conv, name, json.RawMessage(args))
	if err == nil && commit {
		if err = tx.Commit(e.ctx); err != nil {
			return "", err
		}
	}
	return res, err
}

// orderArgs is the §7.2 order_commit request the results/flow tests commit
// with: prices NEVER ride along — only ids, qty, contact and method.
func orderArgs(conv, variant uuid.UUID, qty int) string {
	return fmt.Sprintf(`{"conversation_id":%q,"variant_id":%q,"qty":%d,`+
		`"contact":{"name":"Karim","phone":"01712345678","address":"Dhanmondi, Dhaka"},`+
		`"payment_method":"cod"}`, conv, variant, qty)
}

// snapshotJSON is the A3-6 conversations.state.price_snapshot the seeding
// helpers pin: ONE variant (e01) at the given regular / sale prices, which is
// the shape ONE prior catalog_lookup would have left.
func snapshotJSON(regular, sale string) map[string]any {
	price, _ := json.Number(regular).Float64()
	salePrice, _ := json.Number(sale).Float64()
	return map[string]any{
		"price_snapshot": map[string]any{
			varMM.String(): map[string]any{"price": price, "sale_price": salePrice},
		},
	}
}
