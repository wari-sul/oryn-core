package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
	chanA   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	chanB   = uuid.MustParse("b0000000-0000-4000-8000-000000000c01")
	prodA   = uuid.MustParse("a0000000-0000-4000-8000-000000000d01")
	prodB   = uuid.MustParse("b0000000-0000-4000-8000-000000000d01")
	varA    = uuid.MustParse("a0000000-0000-4000-8000-000000000e01")
	varB    = uuid.MustParse("b0000000-0000-4000-8000-000000000e01")
)

// tenantTables is every tenant-scoped table (§6). TestEveryTableIsUnderRLS
// requires the catalog to match this list exactly, and populate must give every
// entry rows for both tenants — a new table forces both to be updated.
var tenantTables = []string{
	"tenants", "channel_accounts", "tenant_settings", "customers", "conversations",
	"messages", "jobs", "products", "variants", "stock_levels", "stock_movements",
	"orders", "order_items", "payment_verifications", "pending_news",
	"tenant_config_versions", "agent_turns",
	"stock_idempotency", "csv_imports", "csv_import_rows",
}

// appendOnlyTables have SELECT + INSERT for the app role only (the ledger and
// the two T15 tables, plus T16's idempotency keys — a decided key is never
// rewritten, not even on a refused adjustment): the update loop of
// TestTenantIsolationPerTable skips them and the dedicated append-only tests
// prove the refusal. csv_imports/csv_import_rows are NOT append-only: the API
// must flip import and row statuses (pending → applied/failed, pending →
// applied/skipped) as steps complete, which is what makes resume work —
// DELETE is still revoked (destroying history would break duplicate
// detection), but UPDATE is granted.
var appendOnlyTables = []string{"stock_movements", "tenant_config_versions", "agent_turns", "stock_idempotency"}

// frozenStates are the §7.3 state names (10 main path + 5 branch).
var frozenStates = []string{
	"new", "greeting", "product_lookup", "variant_select", "availability",
	"checkout_collect", "payment_route", "awaiting_verification", "order_committed", "confirmed",
	"sold_out", "waitlist_offer", "closed_soldout", "escalated", "closed_timeout",
}

// tenantCol is the column a table's policy compares with app.tenant_id.
func tenantCol(table string) string {
	if table == "tenants" {
		return "id"
	}
	return "tenant_id"
}

// policyExpr is the exact policy expression Postgres stores for the nullif form.
func policyExpr(col string) string {
	return "(" + col + " = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::uuid)"
}

type env struct {
	ctx   context.Context
	db    storetest.DB
	owner *pgx.Conn     // database owner, no role switch (migrate/seed identity)
	admin *pgx.Conn     // DATABASE_URL user on the same database (superuser: bypasses RLS)
	pool  *pgxpool.Pool // app pool: SET ROLE orphis_app on connect
}

// newEnv returns a fresh migrated + seeded database for one owner model.
func newEnv(t *testing.T, owner storetest.Owner) env {
	t.Helper()
	ctx := context.Background()
	d := storetest.NewDB(t, owner)
	connect := func(url string) *pgx.Conn {
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(context.Background()) })
		return c
	}
	e := env{ctx: ctx, db: d, owner: connect(d.OwnerURL), admin: connect(d.AdminURL)}
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, e.owner, f); err != nil {
		t.Fatalf("seed as %s: %v", d.OwnerUser, err)
	}
	e.pool, err = store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.pool.Close)
	return e
}

// eachOwner runs fn once per owner model (superuser dev/CI, non-superuser prod).
func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// ownerScoped runs fn in an owner transaction with only app.tenant_id set (the
// owner keeps its role), committing on success.
func ownerScoped(e env, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(e.ctx, e.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
			return err
		}
		return fn(tx)
	})
}

// appScoped runs fn in an app transaction under WithTenant, then rolls back.
func appScoped(t *testing.T, e env, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	return fn(tx)
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func count(t *testing.T, ctx context.Context, q querier, query string, args ...any) int {
	t.Helper()
	var n int
	if err := q.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// ownerCount is the owner's count of tenant's rows in table — valid in both
// owner models (the superuser bypasses RLS, the non-superuser is scoped).
func ownerCount(t *testing.T, e env, table string, tenant uuid.UUID) int {
	t.Helper()
	var n int
	err := ownerScoped(e, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE %s = $1", table, tenantCol(table)), tenant).Scan(&n)
	})
	if err != nil {
		t.Fatalf("owner count %s: %v", table, err)
	}
	return n
}

// populate gives every tenant table rows for BOTH tenants, so "0 rows visible"
// assertions cannot pass vacuously. Kept out of catalog_seed.json on purpose.
func populate(t *testing.T, e env) {
	t.Helper()
	for _, s := range []struct{ tenant, channel, variant uuid.UUID }{
		{tenantA, chanA, varA}, {tenantB, chanB, varB},
	} {
		err := ownerScoped(e, s.tenant, func(tx pgx.Tx) error {
			var cust, conv, order uuid.UUID
			tag := s.tenant.String()[:8]
			if err := tx.QueryRow(e.ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
				VALUES ($1, $2, 'psid-'||$3) RETURNING id`, s.tenant, s.channel, tag).Scan(&cust); err != nil {
				return err
			}
			if err := tx.QueryRow(e.ctx, `INSERT INTO conversations (tenant_id, customer_id)
				VALUES ($1, $2) RETURNING id`, s.tenant, cust).Scan(&conv); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO messages (tenant_id, conversation_id, channel_account_id, direction, channel_msg_id, text)
				VALUES ($1, $2, $3, 'in', 'mid-'||$4, 'hi')`, s.tenant, conv, s.channel, tag); err != nil {
				return err
			}
			if err := tx.QueryRow(e.ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, conversation_id,
				fulfillment_state, payment_state, payment_method, phone, idempotency_key)
				VALUES ($1, 'ORD-'||$4, $2, $3, 'processing', 'awaiting_payment', 'cod', '01712345678', 'idem-'||$4)
				RETURNING id`, s.tenant, cust, conv, tag).Scan(&order); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO order_items (tenant_id, order_id, variant_id, qty, unit_price)
				VALUES ($1, $2, $3, 1, 100)`, s.tenant, order, s.variant); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO payment_verifications (tenant_id, order_id, txn_id, amount)
				VALUES ($1, $2, 'TXN-'||$3, 60)`, s.tenant, order, tag); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO pending_news (tenant_id, customer_id, channel_account_id, kind)
				VALUES ($1, $2, $3, 'payment_confirmed')`, s.tenant, cust, s.channel); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO jobs (tenant_id, kind, dedupe_key) VALUES ($1, 'test', 'populate:'||$2)`, s.tenant, tag); err != nil {
				return err
			}
			// The two T15 tables: a config-history row (past the seeded
			// version 1, so the seed's own row is untouched) and one turn row.
			if _, err := tx.Exec(e.ctx, `INSERT INTO tenant_config_versions (tenant_id, version, config, created_by)
				VALUES ($1, 100, '{}', 'test')`, s.tenant); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO agent_turns (tenant_id, conversation_id, config_version, state_before, state_after)
				VALUES ($1, $2, 100, 'new', 'greeting')`, s.tenant, conv); err != nil {
				return err
			}
			// T16's import tracker: one import (pending, so isolation
			// assertions stay meaningful) with one pending row, plus one
			// manual-move idempotency key. csv_import_rows references its
			// import through the composite (tenant_id, import_id) FK, so a
			// cross-tenant link is impossible even for the owner.
			var imp uuid.UUID
			if err := tx.QueryRow(e.ctx, `INSERT INTO csv_imports (tenant_id, file_sha256, filename)
				VALUES ($1, 'populate-'||$2, 'populate.csv') RETURNING id`, s.tenant, tag).Scan(&imp); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO csv_import_rows (import_id, row_no, tenant_id, sku, action)
				VALUES ($1, 1, $2, 'X-1', 'update_variant')`, imp, s.tenant); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO stock_idempotency (tenant_id, key, params_sha256)
				VALUES ($1, 'populate:'||$2, 'populate')`, s.tenant, tag); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatalf("populate tenant %s: %v", s.tenant, err)
		}
	}
	// Self-check the starting point: every table has rows for both tenants.
	for _, table := range tenantTables {
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			if n := ownerCount(t, e, table, tenant); n == 0 {
				t.Fatalf("populate: %s has no rows for tenant %s — isolation assertions would be vacuous", table, tenant)
			}
		}
	}
}

func pgErr(err error) (code, msg string) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code, pe.Message
	}
	return "", ""
}

func pgCode(err error) string {
	code, _ := pgErr(err)
	return code
}

// schemaSnapshot captures everything a re-run of the migrations could change.
func schemaSnapshot(t *testing.T, ctx context.Context, conn *pgx.Conn) string {
	t.Helper()
	parts := []string{
		`SELECT string_agg(table_name||'.'||column_name||':'||data_type||':'||is_nullable||':'||coalesce(column_default,''), ',' ORDER BY table_name, column_name)
		   FROM information_schema.columns WHERE table_schema = 'public'`,
		`SELECT string_agg(conrelid::regclass||'.'||conname||':'||pg_get_constraintdef(oid), ',' ORDER BY 1)
		   FROM pg_constraint WHERE connamespace = 'public'::regnamespace`,
		`SELECT string_agg(indexdef, ',' ORDER BY indexdef) FROM pg_indexes WHERE schemaname = 'public'`,
		`SELECT string_agg(tablename||'.'||policyname||':'||permissive||':'||roles::text||':'||cmd||':'||coalesce(qual,'')||':'||coalesce(with_check,''), ',' ORDER BY 1)
		   FROM pg_policies WHERE schemaname = 'public'`,
		`SELECT string_agg(relname||':'||relkind::text||':'||relrowsecurity||relforcerowsecurity||':'||coalesce(relacl::text,''), ',' ORDER BY relname)
		   FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r','p','S','v','m')`,
		`SELECT coalesce(string_agg(defaclrole::regrole||':'||defaclnamespace::regnamespace||':'||defaclobjtype::text||':'||defaclacl::text, ',' ORDER BY 1), '')
		   FROM pg_default_acl`,
		`SELECT string_agg(rolname||':'||rolsuper||rolinherit||rolcreaterole||rolcreatedb||rolcanlogin||rolreplication||rolbypassrls, ',' ORDER BY rolname)
		   FROM pg_roles WHERE rolname IN ('orphis_app', 'orphis_system')`,
		`SELECT coalesce(string_agg(p.oid::regprocedure||':'||p.prosecdef||':'||coalesce(p.proconfig::text,'')||':'||coalesce(p.proacl::text,'')||':'||md5(p.prosrc), ',' ORDER BY 1), '')
		   FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace`,
		`SELECT coalesce(string_agg(tgrelid::regclass||':'||pg_get_triggerdef(oid), ',' ORDER BY 1), '')
		   FROM pg_trigger WHERE NOT tgisinternal`,
		`SELECT coalesce(nspacl::text, '') FROM pg_namespace WHERE nspname = 'public'`,
		`SELECT count(*)::text FROM goose_db_version`,
	}
	var out []string
	for _, q := range parts {
		var s string
		if err := conn.QueryRow(ctx, q).Scan(&s); err != nil {
			t.Fatalf("snapshot %q: %v", q, err)
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func TestMigrateIsIdempotent(t *testing.T) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) {
			ctx := context.Background()
			d := storetest.NewDB(t, o) // first run
			conn, err := pgx.Connect(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)

			before := schemaSnapshot(t, ctx, conn)
			results, err := store.Migrate(ctx, d.OwnerURL) // second run
			if err != nil {
				t.Fatalf("second migrate: %v", err)
			}
			if len(results) != 0 {
				t.Fatalf("second migrate applied %d migrations, want 0", len(results))
			}
			if after := schemaSnapshot(t, ctx, conn); after != before {
				t.Fatalf("schema changed on re-run:\nbefore: %s\nafter:  %s", before, after)
			}
		})
	}
}

// TestConcurrentFirstMigrations migrates several databases at once. It is a real
// race only on a cluster where orphis_app does not exist yet (CI's fresh service
// container); the R1 M6 harness proves the race on an isolated cluster.
func TestConcurrentFirstMigrations(t *testing.T) {
	for _, o := range storetest.Owners() {
		for i := range 4 {
			t.Run(fmt.Sprintf("%s/%d", o, i), func(t *testing.T) {
				t.Parallel()
				storetest.NewDB(t, o)
			})
		}
	}
}

func TestAppPoolIsFenced(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		var current, session string
		var super, bypass, login bool
		err := e.pool.QueryRow(e.ctx, `
			SELECT current_user, session_user, r.rolsuper, r.rolbypassrls, r.rolcanlogin
			FROM pg_roles r WHERE r.rolname = current_user`).Scan(&current, &session, &super, &bypass, &login)
		if err != nil {
			t.Fatal(err)
		}
		if current != store.AppRole || super || bypass || login {
			t.Fatalf("app pool runs as %q (super=%v bypassrls=%v login=%v), want %s/false/false/false",
				current, super, bypass, login, store.AppRole)
		}
		if session != e.db.OwnerUser {
			t.Fatalf("app pool session_user = %q, want the DSN owner %q", session, e.db.OwnerUser)
		}
	})
}

// TestEveryTableIsUnderRLS is driven by the catalog, not by tenantTables: it is
// the only check that can see a missing FORCE under a superuser owner (FORCE
// binds the table owner; orphis_app is not the owner) and the only one that sees
// a table nobody listed.
func TestEveryTableIsUnderRLS(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		rows, err := e.owner.Query(e.ctx, `
			SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
			FROM pg_class c
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
			  AND c.relname <> 'goose_db_version'
			ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for rows.Next() {
			var name string
			var rls, force bool
			if err := rows.Scan(&name, &rls, &force); err != nil {
				t.Fatal(err)
			}
			found = append(found, name)
			if !rls || !force {
				t.Errorf("%s: relrowsecurity=%v relforcerowsecurity=%v, want both true", name, rls, force)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := slices.Sorted(slices.Values(tenantTables))
		if !slices.Equal(found, want) {
			t.Fatalf("tables in public = %v\nwant (tenantTables) = %v\nnew table? give it RLS + a policy, add it to tenantTables and populate", found, want)
		}

		for _, table := range tenantTables {
			type policy struct{ name, permissive, roles, cmd, qual, check string }
			var ps []policy
			rows, err := e.owner.Query(e.ctx, `
				SELECT policyname, permissive, roles::text, cmd, coalesce(qual, ''), coalesce(with_check, '')
				FROM pg_policies WHERE schemaname = 'public' AND tablename = $1`, table)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var p policy
				if err := rows.Scan(&p.name, &p.permissive, &p.roles, &p.cmd, &p.qual, &p.check); err != nil {
					t.Fatal(err)
				}
				ps = append(ps, p)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			// Exactly one: permissive policies are OR-ed, so any extra one widens access.
			if len(ps) != 1 {
				t.Errorf("%s: %d policies %v, want exactly 1", table, len(ps), ps)
				continue
			}
			want := policy{"tenant_isolation", "PERMISSIVE", "{public}", "ALL", policyExpr(tenantCol(table)), policyExpr(tenantCol(table))}
			if ps[0] != want {
				t.Errorf("%s: policy %+v\nwant %+v", table, ps[0], want)
			}

			var typ, nullable string
			if err := e.owner.QueryRow(e.ctx, `
				SELECT data_type, is_nullable FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`,
				table, tenantCol(table)).Scan(&typ, &nullable); err != nil {
				t.Errorf("%s: no %s column: %v", table, tenantCol(table), err)
			} else if typ != "uuid" || nullable != "NO" {
				t.Errorf("%s.%s is %s nullable=%s, want uuid NOT NULL", table, tenantCol(table), typ, nullable)
			}
		}

		// Every relation the app role can touch must be one of the RLS'd tables;
		// every sequence it can use must belong to one of them.
		var exposed []string
		rows, err = e.owner.Query(e.ctx, `
			SELECT c.relname FROM pg_class c
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind NOT IN ('i', 'I', 'S', 't', 'c')
			  AND has_table_privilege('orphis_app', c.oid, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
			  AND NOT c.relname = ANY($1)
			UNION ALL
			SELECT s.relname FROM pg_class s
			WHERE s.relnamespace = 'public'::regnamespace AND s.relkind = 'S'
			  AND CASE WHEN s.relkind = 'S' THEN has_sequence_privilege('orphis_app', s.oid, 'USAGE,SELECT,UPDATE') END
			  AND NOT EXISTS (SELECT 1 FROM pg_depend d JOIN pg_class tb ON tb.oid = d.refobjid
			                  WHERE d.objid = s.oid AND d.deptype IN ('a', 'i') AND tb.relname = ANY($1))`,
			tenantTables)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			exposed = append(exposed, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(exposed) != 0 {
			t.Errorf("orphis_app has privileges on relations outside the RLS'd set: %v", exposed)
		}
	})
}

func TestRLSFailsClosedWithoutTenant(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		populate(t, e)
		for _, table := range tenantTables {
			if n := count(t, e.ctx, e.pool, "SELECT count(*) FROM "+table); n != 0 {
				t.Errorf("%s: app sees %d rows with no tenant set, want 0", table, n)
			}
			// The non-superuser owner is bound by FORCE as well.
			if e.db.Owner == storetest.NonSuperuserOwner {
				if n := count(t, e.ctx, e.owner, "SELECT count(*) FROM "+table); n != 0 {
					t.Errorf("%s: non-superuser owner sees %d rows with no tenant set, want 0 (FORCE)", table, n)
				}
			}
		}
		_, err := e.pool.Exec(e.ctx, `INSERT INTO products (tenant_id, title) VALUES ($1, 'x')`, tenantA)
		if code, msg := pgErr(err); code != "42501" || !strings.Contains(msg, "row-level security") {
			t.Errorf("insert without tenant: err=%v, want RLS violation", err)
		}

		// The setting is transaction-local: after commit, the same connection is closed again.
		conn, err := e.pool.Acquire(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		tx, err := conn.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		if n := count(t, e.ctx, tx, "SELECT count(*) FROM products"); n != 2 {
			t.Fatalf("tenant A sees %d products in tx, want 2", n)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if n := count(t, e.ctx, conn, "SELECT count(*) FROM products"); n != 0 {
			t.Fatalf("after commit the same connection sees %d products, want 0", n)
		}
	})
}

func TestTenantIsolationPerTable(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		populate(t, e)
		for _, table := range tenantTables {
			col := tenantCol(table)
			wantA := ownerCount(t, e, table, tenantA)

			err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
				if n := count(t, e.ctx, tx, "SELECT count(*) FROM "+table); n != wantA {
					t.Errorf("%s: tenant A sees %d rows, owner counts %d of A's", table, n, wantA)
				}
				if n := count(t, e.ctx, tx, fmt.Sprintf("SELECT count(*) FROM %s WHERE %s <> $1", table, col), tenantA); n != 0 {
					t.Errorf("%s: tenant A sees %d rows of other tenants", table, n)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			// Re-insert one of B's real rows while scoped to A: RLS must reject it
			// before any unique/FK check could.
			var rowB []byte
			if err := ownerScoped(e, tenantB, func(tx pgx.Tx) error {
				return tx.QueryRow(e.ctx, fmt.Sprintf("SELECT to_jsonb(x) FROM %s x WHERE %s = $1 LIMIT 1", table, col), tenantB).Scan(&rowB)
			}); err != nil {
				t.Fatal(err)
			}
			err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
				_, err := tx.Exec(e.ctx, fmt.Sprintf("INSERT INTO %[1]s SELECT * FROM jsonb_populate_record(NULL::%[1]s, $1)", table), json.RawMessage(rowB))
				return err
			})
			code, msg := pgErr(err)
			switch {
			case table == "tenants": // the app role has no INSERT on tenants at all
				if code != "42501" || !strings.Contains(msg, "permission denied") {
					t.Errorf("%s: app inserting tenant B: err=%v, want permission denied", table, err)
				}
			case code != "42501" || !strings.Contains(msg, "row-level security"):
				t.Errorf("%s: tenant A inserting tenant B's row: err=%v, want RLS violation", table, err)
			}

			if table == "tenants" || slices.Contains(appendOnlyTables, table) { // no UPDATE grant
				continue
			}
			err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
				tag, err := tx.Exec(e.ctx, fmt.Sprintf("UPDATE %s SET %s = %s", table, col, col))
				if err == nil && tag.RowsAffected() != int64(wantA) {
					t.Errorf("%s: unscoped UPDATE as tenant A touched %d rows, want %d (A's only)", table, tag.RowsAffected(), wantA)
				}
				return err
			})
			if err != nil {
				t.Errorf("%s: update: %v", table, err)
			}
		}

		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			q := db.New(tx)
			if _, err := q.GetTenant(e.ctx, tenantB); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("tenant A reading tenant B: err=%v, want no rows", err)
			}
			// Even asking for B explicitly, RLS returns nothing.
			if products, err := q.ListProducts(e.ctx, tenantB); err != nil || len(products) != 0 {
				t.Errorf("tenant A listing tenant B's products: %d rows, err=%v", len(products), err)
			}
			_, err := tx.Exec(e.ctx, `UPDATE products SET tenant_id = $1 WHERE id = $2`, tenantB, prodA)
			if code := pgCode(err); code != "42501" {
				t.Errorf("tenant A moving its row to tenant B: err=%v, want RLS violation 42501", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestWithTenantRejectsNilTenant(t *testing.T) {
	e := newEnv(t, storetest.SuperuserOwner)
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if err := store.WithTenant(e.ctx, tx, uuid.Nil); err == nil {
		t.Fatal("WithTenant(uuid.Nil) succeeded, want error")
	}
}

func TestCompositeFKBlocksCrossTenantLinks(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Scoped to A, RLS lets the row through; only the composite FK stops it.
		for _, c := range []struct{ name, sql string }{
			{"variant→product", `INSERT INTO variants (tenant_id, product_id, sku, price) VALUES ($1, '` + prodB.String() + `', 'X-1', 1)`},
			{"customer→channel", `INSERT INTO customers (tenant_id, channel_account_id, external_id) VALUES ($1, '` + chanB.String() + `', 'x')`},
		} {
			err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
				_, err := tx.Exec(e.ctx, c.sql, tenantA)
				return err
			})
			if code := pgCode(err); code != "23503" {
				t.Errorf("cross-tenant %s link: err=%v (code %q), want foreign_key_violation 23503", c.name, err, code)
			}
		}
		err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id) VALUES ($1, $2, 'x')`, tenantA, chanA)
			return err
		})
		if err != nil {
			t.Fatalf("same-tenant link rejected: %v", err)
		}
	})
}

func TestStockInvariants(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `UPDATE stock_levels SET qty = qty - 1000 WHERE variant_id = $1`, varA)
			return err
		})
		if code := pgCode(err); code != "23514" {
			t.Errorf("negative stock: err=%v (code %q), want check violation 23514", err, code)
		}
		for _, stmt := range []string{`UPDATE stock_movements SET delta = 0`, `DELETE FROM stock_movements`} {
			err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
				_, err := tx.Exec(e.ctx, stmt)
				return err
			})
			if code := pgCode(err); code != "42501" {
				t.Errorf("%q on append-only ledger: err=%v (code %q), want permission denied 42501", stmt, err, code)
			}
		}
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `INSERT INTO stock_movements (tenant_id, variant_id, delta, reason) VALUES ($1, $2, -1, 'test')`, tenantA, varA)
			return err
		})
		if err != nil {
			t.Errorf("append to ledger: %v", err)
		}
		_, err = e.pool.Exec(e.ctx, `INSERT INTO tenants (name) VALUES ('rogue')`)
		if code := pgCode(err); code != "42501" {
			t.Errorf("app role creating tenant: err=%v (code %q), want 42501", err, code)
		}
	})
}

// TestSeedIsIdempotent also proves seeding under forced RLS: in the
// non-superuser model the owner is bound by FORCE and must scope each tenant.
func TestSeedIsIdempotent(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) { // seeded once by newEnv
		tables := []string{"tenants", "tenant_settings", "tenant_config_versions", "channel_accounts", "products", "variants", "stock_levels", "stock_movements"}
		snapshot := func() map[string]int {
			m := map[string]int{}
			for _, table := range tables {
				for _, tenant := range []uuid.UUID{tenantA, tenantB} {
					m[table+"/"+tenant.String()[:1]] = ownerCount(t, e, table, tenant)
				}
			}
			return m
		}
		before := snapshot()
		if before["tenants/a"] != 1 || before["tenants/b"] != 1 || before["products/a"] != 2 || before["products/b"] != 2 {
			t.Fatalf("seed shape as %s: %v", e.db.OwnerUser, before)
		}
		f, err := store.ParseFixture(fixtures.CatalogSeed)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Seed(e.ctx, e.owner, f); err != nil {
			t.Fatalf("second seed: %v", err)
		}
		if after := snapshot(); !maps.Equal(before, after) {
			t.Errorf("re-seed changed counts:\nbefore %v\nafter  %v", before, after)
		}
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			k := tenant.String()[:1]
			if before["stock_movements/"+k] != before["stock_levels/"+k] {
				t.Errorf("tenant %s: want one opening movement per stock row: %v", tenant, before)
			}
			var mismatched int
			err := ownerScoped(e, tenant, func(tx pgx.Tx) error {
				return tx.QueryRow(e.ctx, `
					SELECT count(*) FROM stock_levels s WHERE s.tenant_id = $1
					AND s.qty <> (SELECT coalesce(sum(delta), 0) FROM stock_movements m WHERE m.variant_id = s.variant_id)`, tenant).Scan(&mismatched)
			})
			if err != nil {
				t.Fatal(err)
			}
			if mismatched != 0 {
				t.Errorf("tenant %s: %d stock rows disagree with the ledger", tenant, mismatched)
			}
		}
	})
}

func TestStateNameIsFrozen(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		if len(frozenStates) != 15 {
			t.Fatalf("frozen state list has %d names, §7.3 has 15", len(frozenStates))
		}
		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			var cust uuid.UUID
			if err := tx.QueryRow(e.ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
				VALUES ($1, $2, 'psid-a-1') RETURNING id`, tenantA, chanA).Scan(&cust); err != nil {
				return err
			}
			for _, s := range frozenStates {
				if _, err := tx.Exec(e.ctx, `INSERT INTO conversations (tenant_id, customer_id, state_name) VALUES ($1, $2, $3)`, tenantA, cust, s); err != nil {
					t.Errorf("state %q rejected: %v", s, err)
				}
			}
			_, err := tx.Exec(e.ctx, `INSERT INTO conversations (tenant_id, customer_id, state_name) VALUES ($1, $2, 'shipped')`, tenantA, cust)
			if code := pgCode(err); code != "23514" {
				t.Errorf("unknown state accepted: err=%v (code %q), want 23514", err, code)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestOrderStatesAreChecked(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		fulfillment := events.FulfillmentStates // the one shared list (internal/events)
		payment := []string{"awaiting_payment", "awaiting_verification", "payment_confirmed", "cancelled", "returned", "failed"}
		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			var cust uuid.UUID
			if err := tx.QueryRow(e.ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
				VALUES ($1, $2, 'psid-a-ord') RETURNING id`, tenantA, chanA).Scan(&cust); err != nil {
				return err
			}
			insert := func(f, p string) error {
				if _, err := tx.Exec(e.ctx, `SAVEPOINT s`); err != nil {
					return err
				}
				_, err := tx.Exec(e.ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, fulfillment_state, payment_state,
					payment_method, phone, idempotency_key) VALUES ($1, $2, $3, $4, $5, 'cod', '01712345678', $2)`,
					tenantA, "A-"+uuid.NewString(), cust, f, p)
				if err != nil {
					_, _ = tx.Exec(e.ctx, `ROLLBACK TO SAVEPOINT s`)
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
	})
}

// A3-5: queries name their tenant even where RLS does not apply (the admin
// connection is a superuser and bypasses it), so a natural-key lookup can never
// return another tenant's row.
func TestQueriesAreTenantExplicit(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		q := db.New(e.admin)
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			v, err := q.GetVariantBySKU(e.ctx, db.GetVariantBySKUParams{TenantID: tenant, Sku: "TEE-BLK-M"})
			if err != nil {
				t.Fatal(err)
			}
			if v.TenantID != tenant {
				t.Errorf("GetVariantBySKU(%s) returned tenant %s's row", tenant, v.TenantID)
			}
			products, err := q.ListProducts(e.ctx, tenant)
			if err != nil {
				t.Fatal(err)
			}
			if len(products) != 2 {
				t.Errorf("ListProducts(%s) = %d rows, want 2", tenant, len(products))
			}
			s, err := q.GetStockLevel(e.ctx, db.GetStockLevelParams{TenantID: tenant, VariantID: v.ID})
			if err != nil || s.TenantID != tenant {
				t.Errorf("GetStockLevel(%s): %+v, %v", tenant, s, err)
			}
		}
		if _, err := q.GetStockLevel(e.ctx, db.GetStockLevelParams{TenantID: tenantB, VariantID: varA}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("GetStockLevel(tenant B, A's variant): err=%v, want no rows", err)
		}
	})
}

// A3-5: WithTenant re-asserts the app role per transaction, so a session whose
// role was reset (DISCARD ALL from a pooler) is still fenced inside tenant work.
func TestWithTenantSurvivesDiscardAll(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		populate(t, e)
		conn, err := e.pool.Acquire(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(e.ctx, "DISCARD ALL"); err != nil {
			t.Fatal(err)
		}
		var role string
		if err := conn.QueryRow(e.ctx, "SELECT current_user").Scan(&role); err != nil {
			t.Fatal(err)
		}
		if role != e.db.OwnerUser {
			t.Fatalf("after DISCARD ALL current_user = %q, want the session owner %q; test premise broken", role, e.db.OwnerUser)
		}
		tx, err := conn.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(e.ctx, "SELECT current_user").Scan(&role); err != nil {
			t.Fatal(err)
		}
		if role != store.AppRole {
			t.Fatalf("inside WithTenant current_user = %q, want %s", role, store.AppRole)
		}
		for _, table := range tenantTables {
			if n := count(t, e.ctx, tx, fmt.Sprintf("SELECT count(*) FROM %s WHERE %s <> $1", table, tenantCol(table)), tenantA); n != 0 {
				t.Errorf("after DISCARD ALL, tenant A tx sees %d foreign rows in %s", n, table)
			}
		}
	})
}

// definerFunctions is every SECURITY DEFINER function (§6 A3-4). The test
// requires the catalog to match it exactly, so a new one forces a review here.
var definerFunctions = []string{
	"orphis_claim_jobs(text,text,integer,interval)",
	"orphis_list_tenant_ids()",
	"orphis_resolve_channel_account(text,text)",
}

// TestSecurityDefinerFunctions enforces the A3-4 spec on the only cross-tenant
// path: owner orphis_system (NOLOGIN NOSUPERUSER BYPASSRLS), pinned search_path,
// not executable by PUBLIC, executable by orphis_app.
func TestSecurityDefinerFunctions(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		var login, super, bypass bool
		if err := e.owner.QueryRow(e.ctx, `SELECT rolcanlogin, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'orphis_system'`).
			Scan(&login, &super, &bypass); err != nil {
			t.Fatalf("orphis_system: %v", err)
		}
		if login || super || !bypass {
			t.Errorf("orphis_system login=%v super=%v bypassrls=%v, want false/false/true", login, super, bypass)
		}

		rows, err := e.owner.Query(e.ctx, `
			SELECT replace(p.oid::regprocedure::text, ' ', ''), p.proowner::regrole::text, coalesce(array_to_string(p.proconfig, ';'), ''),
			       coalesce(p.proacl::text, '<default: PUBLIC>'),
			       has_function_privilege('orphis_app', p.oid, 'EXECUTE')
			FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE p.prosecdef
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
			ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for rows.Next() {
			var sig, owner, config, acl string
			var appExec bool
			if err := rows.Scan(&sig, &owner, &config, &acl, &appExec); err != nil {
				t.Fatal(err)
			}
			found = append(found, sig)
			if owner != "orphis_system" {
				t.Errorf("%s: owner %s, want orphis_system", sig, owner)
			}
			if config != "search_path=pg_catalog, pg_temp" {
				t.Errorf("%s: proconfig %q, want search_path=pg_catalog, pg_temp", sig, config)
			}
			// PUBLIC appears in an ACL as an entry with an empty grantee ("=X/...");
			// a NULL ACL means the default, which includes PUBLIC EXECUTE.
			if strings.HasPrefix(acl, "<default") || strings.Contains(acl, "{=") || strings.Contains(acl, ",=") {
				t.Errorf("%s: executable by PUBLIC (acl %s)", sig, acl)
			}
			if !appExec {
				t.Errorf("%s: orphis_app cannot execute it", sig)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(found, definerFunctions) {
			t.Errorf("SECURITY DEFINER functions = %v, want %v", found, definerFunctions)
		}

		// No other function in public may be SECURITY DEFINER-adjacent: any
		// function executable by PUBLIC must not be a definer (checked above), and
		// the app role must not be able to execute anything else in public.
		var others []string
		rows, err = e.owner.Query(e.ctx, `
			SELECT replace(p.oid::regprocedure::text, ' ', '') FROM pg_proc p
			WHERE p.pronamespace = 'public'::regnamespace AND NOT p.prosecdef
			  AND has_function_privilege('orphis_app', p.oid, 'EXECUTE')`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var sig string
			if err := rows.Scan(&sig); err != nil {
				t.Fatal(err)
			}
			others = append(others, sig)
		}
		if len(others) != 0 {
			t.Errorf("orphis_app can execute non-definer functions in public: %v", others)
		}

		// The default-privileges safety net (0003): a function the owner creates
		// later, without any explicit REVOKE, is still not executable by PUBLIC.
		if _, err := e.owner.Exec(e.ctx, `CREATE FUNCTION public.probe_default_acl() RETURNS int LANGUAGE sql AS 'SELECT 1'`); err != nil {
			t.Fatal(err)
		}
		defer e.owner.Exec(e.ctx, `DROP FUNCTION public.probe_default_acl()`)
		var acl string
		if err := e.owner.QueryRow(e.ctx, `SELECT coalesce(proacl::text, '<default: PUBLIC>') FROM pg_proc WHERE proname = 'probe_default_acl'`).Scan(&acl); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(acl, "<default") || strings.Contains(acl, "{=") || strings.Contains(acl, ",=") {
			t.Errorf("a new owner-created function is executable by PUBLIC (acl %s): default-privileges revoke is not in effect", acl)
		}
	})
}

// 0003 backfills lease_until for jobs already running under 0002 semantics, so
// the migration succeeds and those jobs are reclaimable. (The tenants are set
// up by hand: the seed targets the latest schema — since T15 it writes config
// history rows the 0005 table holds — and a version-2 database has neither.)
func TestMigration0003BackfillsRunningJobs(t *testing.T) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) {
			ctx := context.Background()
			d := storetest.NewDBAt(t, o, 2)
			conn, err := pgx.Connect(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String()); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Dhaka Threads')`, tenantA); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO jobs (tenant_id, kind, status, locked_by, locked_at, attempts)
					VALUES ($1, 'work', 'running', 'old-worker', now() - interval '10 minutes', 1),
					       ($1, 'work', 'running', 'busy-worker', now() - interval '1 minute', 1)`, tenantA)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("0003 over a running job: %v", err)
			}
			var claimed int
			pool, err := store.NewPool(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM orphis_claim_jobs('work', 'new-worker', 10, '1 minute')`).Scan(&claimed); err != nil || claimed != 1 {
				t.Fatalf("backfill: claimed=%d err=%v, want exactly the 10-minute-old job (the 1-minute-old one is within its 5-minute grace)", claimed, err)
			}
		})
	}
}

// 0003 down refuses with a clear error (and changes nothing) when tenants share
// a dedupe key; otherwise down and up round-trip cleanly.
func TestMigration0003Down(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			if err := ownerScoped(e, tenant, func(tx pgx.Tx) error {
				_, err := tx.Exec(e.ctx, `INSERT INTO jobs (tenant_id, kind, dedupe_key) VALUES ($1, 'work', 'shared')`, tenant)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		err := storetest.MigrateTo(e.ctx, e.db.OwnerURL, 2)
		if err == nil || !strings.Contains(err.Error(), "tenants share dedupe keys") {
			t.Fatalf("down to 2 with a shared dedupe key: err=%v, want the guard's error", err)
		}
		var fn int
		if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'orphis_claim_jobs'`).Scan(&fn); err != nil || fn != 1 {
			t.Fatalf("failed down left a partial state (claim function count %d, err %v)", fn, err)
		}
		if err := ownerScoped(e, tenantB, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `DELETE FROM jobs WHERE tenant_id = $1 AND dedupe_key = 'shared'`, tenantB)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.MigrateTo(e.ctx, e.db.OwnerURL, 2); err != nil {
			t.Fatalf("down to 2: %v", err)
		}
		if _, err := store.Migrate(e.ctx, e.db.OwnerURL); err != nil {
			t.Fatalf("up again: %v", err)
		}
	})
}

// 0007 clears locked_by/locked_at on already-done rows (CompleteJob clears
// them from now on) and its down/up round-trips the claim function.
func TestMigration0007ClearsDoneLocks(t *testing.T) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) {
			ctx := context.Background()
			d := storetest.NewDBAt(t, o, 6)
			conn, err := pgx.Connect(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			var doneID, runningID int64
			if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String()); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Dhaka Threads')`, tenantA); err != nil {
					return err
				}
				if err := tx.QueryRow(ctx, `INSERT INTO jobs (tenant_id, kind, status, locked_by, locked_at, attempts)
					VALUES ($1, 'work', 'done', 'old-worker', now() - interval '10 minutes', 1) RETURNING id`, tenantA).Scan(&doneID); err != nil {
					return err
				}
				return tx.QueryRow(ctx, `INSERT INTO jobs (tenant_id, kind, status, locked_by, locked_at, attempts, lease_until)
					VALUES ($1, 'work', 'running', 'busy-worker', now() - interval '1 minute', 1, now() + interval '1 hour') RETURNING id`, tenantA).Scan(&runningID)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("0007 over a done job: %v", err)
			}
			locks := func(id int64) (by *string, at *time.Time) {
				t.Helper()
				err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String()); err != nil {
						return err
					}
					return tx.QueryRow(ctx, `SELECT locked_by, locked_at FROM jobs WHERE tenant_id = $1 AND id = $2`, tenantA, id).Scan(&by, &at)
				})
				if err != nil {
					t.Fatal(err)
				}
				return by, at
			}
			if by, at := locks(doneID); by != nil || at != nil {
				t.Fatalf("done job after 0007: locked_by=%v locked_at=%v, want both cleared", by, at)
			}
			if by, _ := locks(runningID); by == nil || *by != "busy-worker" {
				t.Fatalf("running job after 0007: locked_by=%v, want untouched", by)
			}
			if err := storetest.MigrateTo(ctx, d.OwnerURL, 6); err != nil {
				t.Fatalf("down to 6: %v", err)
			}
			var fn int
			if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'orphis_claim_jobs'`).Scan(&fn); err != nil || fn != 1 {
				t.Fatalf("after down: claim function count %d, err %v, want 1 (0003's restored)", fn, err)
			}
			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("up again: %v", err)
			}
		})
	}
}

func TestMigrateToIsANoOpAtTheCurrentVersion(t *testing.T) {
	d := storetest.NewDBAt(t, storetest.SuperuserOwner, 0) // empty: MigrateTo(0) on a fresh database
	if err := storetest.MigrateTo(context.Background(), d.OwnerURL, 0); err != nil {
		t.Fatalf("MigrateTo(0) on an empty database: %v", err)
	}
	if err := storetest.MigrateTo(context.Background(), d.OwnerURL, 3); err != nil {
		t.Fatal(err)
	}
	if err := storetest.MigrateTo(context.Background(), d.OwnerURL, 3); err != nil {
		t.Fatalf("MigrateTo(current): %v", err)
	}
}

// A positive sub-millisecond lock timeout must not become "0ms" (which disables
// lock_timeout) — round 18.
func TestWithTenantLockTimeoutRoundsUp(t *testing.T) {
	e := newEnv(t, storetest.SuperuserOwner)
	err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenantLockTimeout(e.ctx, tx, tenantA, 500*time.Microsecond); err != nil {
			return err
		}
		var v string
		if err := tx.QueryRow(e.ctx, `SHOW lock_timeout`).Scan(&v); err != nil {
			return err
		}
		if v != "1ms" {
			t.Errorf("lock_timeout = %q, want 1ms", v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// orphis_resolve_channel_account (0004) is the gateway's only cross-tenant
// read: the app role, with no tenant set, resolves an account to its tenant
// and secret reference — and nothing else, while channel_accounts stays
// fenced. (0005's orphis_list_tenant_ids is exercised in T15's console tests.)
func TestResolveChannelAccount(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		resolve := func(channel, external string) (acct, tenant uuid.UUID, ref string, found bool) {
			t.Helper()
			err := e.pool.QueryRow(e.ctx, `SELECT channel_account_id, tenant_id, secret_ref FROM orphis_resolve_channel_account($1, $2)`, channel, external).
				Scan(&acct, &tenant, &ref)
			if errors.Is(err, pgx.ErrNoRows) {
				return acct, tenant, ref, false
			}
			if err != nil {
				t.Fatalf("resolve %s/%s: %v", channel, external, err)
			}
			return acct, tenant, ref, true
		}
		for _, tc := range []struct {
			external     string
			acct, tenant uuid.UUID
		}{
			{"page-dhaka-threads", chanA, tenantA},
			{"page-ctg-gadgets", chanB, tenantB},
		} {
			acct, tenant, ref, found := resolve("mock", tc.external)
			if !found || acct != tc.acct || tenant != tc.tenant || ref != "env:HMAC_MOCK_SECRET" {
				t.Errorf("resolve mock/%s = %v %v %q found=%v, want %v %v env:HMAC_MOCK_SECRET", tc.external, acct, tenant, ref, found, tc.acct, tc.tenant)
			}
		}
		if _, _, _, found := resolve("mock", "no-such-page"); found {
			t.Error("unknown account resolved")
		}
		if _, _, _, found := resolve("whatsapp", "page-dhaka-threads"); found {
			t.Error("account resolved under the wrong channel")
		}
		if n := count(t, e.ctx, e.pool, `SELECT count(*) FROM channel_accounts`); n != 0 {
			t.Errorf("app role without a tenant sees %d channel_accounts rows, want 0", n)
		}
	})
}

// The two T15 tables are append-only for the app role (0005's REVOKE): UPDATE
// and DELETE are refused, INSERT is allowed — the config history and the turn
// record are never rewritten.
func TestConfigTablesAreAppendOnly(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		for _, table := range appendOnlyTables {
			for _, stmt := range []string{
				`UPDATE ` + table + ` SET tenant_id = tenant_id`,
				`DELETE FROM ` + table,
			} {
				err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
					_, err := tx.Exec(e.ctx, stmt)
					return err
				})
				if code, msg := pgErr(err); code != "42501" || !strings.Contains(msg, "permission denied") {
					t.Errorf("%s on %s: err=%v (code %q), want permission denied 42501", stmt, table, err, code)
				}
			}
		}
		// INSERT still works: append-only, not read-only.
		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			if _, err := tx.Exec(e.ctx, `INSERT INTO tenant_config_versions (tenant_id, version, config)
				VALUES ($1, 200, '{}')`, tenantA); err != nil {
				return err
			}
			_, err := tx.Exec(e.ctx, `INSERT INTO agent_turns (tenant_id, conversation_id)
				SELECT tenant_id, id FROM conversations WHERE tenant_id = $1 LIMIT 1`, tenantA)
			return err
		})
		if err != nil {
			t.Errorf("append refused: %v", err)
		}
		// stock_idempotency takes inserts too (keys are never rewritten).
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `INSERT INTO stock_idempotency (tenant_id, key, params_sha256)
				VALUES ($1, 'test-key', 'test-params')`, tenantA)
			return err
		})
		if err != nil {
			t.Errorf("idempotency append refused: %v", err)
		}
	})
}

// TestImportTablesGrantsAndUniqueness pins 0006's two deliberate deviations:
// csv_imports/csv_import_rows allow UPDATE (the API's status transitions for
// resume) but not DELETE (history is what makes duplicate detection work),
// and the content-hash identity is UNIQUE per tenant except for rows confirmed
// as new receipts (the partial unique index).
func TestImportTablesGrantsAndUniqueness(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// The setup commits (unlike appScoped, which rolls back): the
		// uniqueness probe below must see this row.
		var imp uuid.UUID
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			if err := tx.QueryRow(e.ctx, `INSERT INTO csv_imports (tenant_id, file_sha256, filename)
				VALUES ($1, 'uniqueness-probe', 'probe.csv') RETURNING id`, tenantA).Scan(&imp); err != nil {
				return err
			}
			if _, err := tx.Exec(e.ctx, `INSERT INTO csv_import_rows (import_id, row_no, tenant_id, sku, action)
				VALUES ($1, 1, $2, 'X-1', 'update_variant')`, imp, tenantA); err != nil {
				return err
			}
			// Status transitions work: pending → failed with a row applied.
			if tag, err := tx.Exec(e.ctx, `UPDATE csv_imports SET status = 'failed' WHERE tenant_id = $1 AND id = $2`, tenantA, imp); err != nil || tag.RowsAffected() != 1 {
				return fmt.Errorf("import status transition: %v (tag %v)", err, tag)
			}
			if tag, err := tx.Exec(e.ctx, `UPDATE csv_import_rows SET status = 'applied' WHERE tenant_id = $1 AND import_id = $2 AND row_no = 1`, tenantA, imp); err != nil || tag.RowsAffected() != 1 {
				return fmt.Errorf("row status transition: %v (tag %v)", err, tag)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("status transitions refused: %v", err)
		}
		// The same content hash twice is one identity: the second plain
		// insert conflicts, while a confirmed new receipt gets its own row.
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `INSERT INTO csv_imports (tenant_id, file_sha256) VALUES ($1, 'uniqueness-probe')`, tenantA)
			return err
		})
		if code := pgCode(err); code != "23505" {
			t.Errorf("duplicate content hash: err=%v (code %q), want unique_violation 23505", err, code)
		}
		var confirmed uuid.UUID
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `INSERT INTO csv_imports (tenant_id, file_sha256, confirmed_new_receipt)
				VALUES ($1, 'uniqueness-probe', true) RETURNING id`, tenantA).Scan(&confirmed)
		})
		if err != nil {
			t.Fatalf("confirmed new receipt refused: %v", err)
		}
		if confirmed == imp {
			t.Error("confirmed receipt reused the first import's id")
		}
		// History is never deleted through the app role.
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `DELETE FROM csv_import_rows WHERE tenant_id = $1`, tenantA)
			return err
		})
		if code, msg := pgErr(err); code != "42501" || !strings.Contains(msg, "permission denied") {
			t.Errorf("DELETE on csv_import_rows: err=%v (code %q), want permission denied 42501", err, code)
		}
		err = appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `DELETE FROM csv_imports WHERE tenant_id = $1`, tenantA)
			return err
		})
		if code, msg := pgErr(err); code != "42501" || !strings.Contains(msg, "permission denied") {
			t.Errorf("DELETE on csv_imports: err=%v (code %q), want permission denied 42501", err, code)
		}
	})
}

// orphis_list_tenant_ids (0005) is the console's tenant picker: the app role,
// with no tenant set, gets every tenant id — and nothing else from tenants.
func TestListTenantIds(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		rows, err := e.pool.Query(e.ctx, `SELECT tenant_id FROM public.orphis_list_tenant_ids()`)
		if err != nil {
			t.Fatalf("orphis_list_tenant_ids: %v", err)
		}
		var got []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := []uuid.UUID{tenantA, tenantB}
		slices.SortFunc(got, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(got, want) {
			t.Errorf("orphis_list_tenant_ids = %v, want %v", got, want)
		}
		// The app role itself must not read tenants without a tenant: the
		// definer is the cross-tenant path, the table never is.
		if n := count(t, e.ctx, e.pool, `SELECT count(*) FROM tenants`); n != 0 {
			t.Errorf("app role without a tenant sees %d tenants rows, want 0", n)
		}
	})
}

// TestSeedWritesConfigHistory (T15 acceptance): on a fresh database the seed
// leaves every tenant with an active version and a matching history row, and
// the two tenant configs are visibly different v1 personas.
func TestSeedWritesConfigHistory(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			if got := ownerCount(t, e, "tenant_config_versions", tenant); got != 1 {
				t.Fatalf("tenant %s: %d history rows after seed, want 1", tenant, got)
			}
		}
		err := appScoped(t, e, tenantA, func(tx pgx.Tx) error {
			q := db.New(tx)
			version, err := q.GetActiveConfigVersion(e.ctx, tenantA)
			if err != nil || version != 1 {
				t.Errorf("tenant A active version = %d, %v, want 1", version, err)
			}
			cfg, err := agentcfg.Load(e.ctx, tx, tenantA, 0)
			if err != nil {
				t.Errorf("load tenant A active config: %v", err)
			} else if cfg.Agent.Name != "Rina" {
				t.Errorf("tenant A agent.name %q, want Rina", cfg.Agent.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = appScoped(t, e, tenantB, func(tx pgx.Tx) error {
			cfg, err := agentcfg.Load(e.ctx, tx, tenantB, 0)
			if err != nil {
				t.Errorf("load tenant B active config: %v", err)
			} else if cfg.Agent.Name != "Samir" {
				t.Errorf("tenant B agent.name %q, want Samir", cfg.Agent.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// Both stored documents are strictly valid v1, with the two personas
		// visibly different.
		for _, tc := range []struct {
			tenant uuid.UUID
			key    string
			want   string
		}{
			{tenantA, "name", "Rina"},
			{tenantB, "name", "Samir"},
			{tenantA, "disclosure", "ami Dhaka Threads er AI assistant"},
		} {
			var config []byte
			if err := ownerScoped(e, tc.tenant, func(tx pgx.Tx) error {
				return tx.QueryRow(e.ctx, `SELECT config FROM tenant_settings WHERE tenant_id = $1`, tc.tenant).Scan(&config)
			}); err != nil {
				t.Fatal(err)
			}
			var raw map[string]any
			if err := json.Unmarshal(config, &raw); err != nil {
				t.Fatal(err)
			}
			if agent, _ := raw["agent"].(map[string]any); agent == nil || agent[tc.key] != tc.want {
				t.Errorf("tenant %s: config.agent.%s = %v, want %q", tc.tenant, tc.key, agent[tc.key], tc.want)
			}
			if _, errs, err := agentcfg.Decode(config); err != nil || len(errs) > 0 {
				t.Errorf("tenant %s: seeded config fails v1 decode: err=%v errs=%v", tc.tenant, err, errs)
			}
		}
	})
}

// TestAgentConfigSaveAndHistory (T15 acceptance): one save = exactly one new
// history row + the settings bump, in one transaction; a stale
// expected_version is ErrConflict with nothing written.
func TestAgentConfigSaveAndHistory(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Current state: seeded version 1, one history row.
		cfg := agentcfg.DefaultConfig()
		cfg.Agent.Name = "Renamed Agent"

		// Save with the active expected version.
		var newVersion int
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			var err error
			newVersion, err = agentcfg.Save(e.ctx, tx, tenantA, 1, cfg, "test")
			return err
		})
		if err != nil {
			t.Fatalf("save: %v", err)
		}
		if newVersion != 2 {
			t.Fatalf("save returned version %d, want 2", newVersion)
		}

		// Exactly one history row added; the document is the normalized config.
		if got := ownerCount(t, e, "tenant_config_versions", tenantA); got != 2 {
			t.Errorf("history rows after save = %d, want 2", got)
		}
		err = pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			loaded, err := agentcfg.Load(e.ctx, tx, tenantA, 0)
			if err != nil {
				t.Fatalf("load active: %v", err)
			}
			if loaded.Agent.Name != "Renamed Agent" {
				t.Errorf("load(active): agent.name %q, want the saved value", loaded.Agent.Name)
			}
			old, err := agentcfg.Load(e.ctx, tx, tenantA, 1)
			if err != nil {
				t.Fatalf("load version 1: %v", err)
			}
			if old.Agent.Name == "Renamed Agent" {
				t.Error("version 1 shows the new name: the pin kept its oldconfig must be immutable")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		// A stale save (expected 1, active is 2) is ErrConflict and the rolled
		// back transaction writes nothing.
		err = pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			if _, err := agentcfg.Save(e.ctx, tx, tenantA, 1, cfg, "test"); !errors.Is(err, agentcfg.ErrConflict) {
				t.Errorf("stale save: err=%v, want ErrConflict", err)
			}
			return errors.New("rollback")
		})
		if err == nil || err.Error() != "rollback" {
			t.Fatalf("conflict tx outcome: %v", err)
		}
		if got := ownerCount(t, e, "tenant_config_versions", tenantA); got != 2 {
			t.Errorf("history rows after conflict + rollback = %d, want 2", got)
		}
		err = pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			q := db.New(tx)
			version, err := q.GetActiveConfigVersion(e.ctx, tenantA)
			if err != nil || version != 2 {
				t.Errorf("active version after conflict = %d, %v, want 2", version, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestMigration0005ConvertsPrev1Config (T15 acceptance): a pre-v1
// tenant_settings.config survives to version 4 directly, then 0005 converts it
// to a strictly valid v1 document and writes the matching history row.
func TestMigration0005ConvertsPrev1Config(t *testing.T) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) {
			d := storetest.NewDBAt(t, o, 4)
			ctx := context.Background()
			conn, err := pgx.Connect(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)

			prev1 := map[string]any{
				"persona_tone":    "formal",
				"language":        "en",
				"payment_methods": []any{"bkash", "nagad"},
				"delivery_charge": map[string]any{"inside_dhaka": 80, "outside_dhaka": 150},
				"required_fields": []any{"name", "phone", "address"},
			}
			doc, err := json.Marshal(prev1)
			if err != nil {
				t.Fatal(err)
			}
			tenant := uuid.MustParse("c0000000-0000-4000-8000-000000000003")
			if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Pre-v1 Store')`, tenant); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, config) VALUES ($1, $2)`, tenant, doc)
				return err
			}); err != nil {
				t.Fatalf("insert pre-v1 row (owner %s): %v", d.OwnerUser, err)
			}

			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("migrate 0005 over a pre-v1 row: %v", err)
			}

			pool, err := store.NewPool(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if err := store.WithTenant(ctx, tx, tenant); err != nil {
					return err
				}
				cfg, err := agentcfg.Load(ctx, tx, tenant, 0)
				if err != nil {
					t.Fatalf("load migrated config: %v", err)
				}
				if cfg.Agent.Disclosure != "ami AI assistant" {
					t.Errorf("disclosure %q, want the platform default copy", cfg.Agent.Disclosure)
				}
				if cfg.Agent.Tone != "formal" {
					t.Errorf("tone %q, want formal (pre-v1 persona_tone kept)", cfg.Agent.Tone)
				}
				if cfg.Agent.Language != "en" {
					t.Errorf("language %q, want en (already a v1 value)", cfg.Agent.Language)
				}
				if len(cfg.Commerce.PaymentMethods) != 2 || cfg.Commerce.PaymentMethods[0].Method != "bkash" ||
					cfg.Commerce.PaymentMethods[0].Prepay != "full" || cfg.Commerce.PaymentMethods[1].Method != "nagad" {
					t.Errorf("payment methods: %+v", cfg.Commerce.PaymentMethods)
				}
				if cfg.Commerce.DeliveryCharge.Flat != 80 {
					t.Errorf("delivery_charge.flat %d, want 80 (inside_dhaka)", cfg.Commerce.DeliveryCharge.Flat)
				}
				if !slices.Equal(cfg.Commerce.RequiredFields, []string{"name", "phone", "address"}) {
					t.Errorf("required_fields %v", cfg.Commerce.RequiredFields)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			// Every active version has history.
			var history int
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if err := store.WithTenant(ctx, tx, tenant); err != nil {
					return err
				}
				return tx.QueryRow(ctx, `SELECT count(*) FROM tenant_config_versions WHERE tenant_id = $1`, tenant).Scan(&history)
			}); err != nil {
				t.Fatal(err)
			}
			if history != 1 {
				t.Errorf("history rows after migration = %d, want 1", history)
			}
		})
	}
}

// 0008 (T10): the partial txn-id unique index plus the order.followup
// cleanup. Up over queued/done/running followup rows deletes every one of
// them (other kinds stay), duplicate non-NULL txn ids in one tenant are
// refused while another tenant's same id and NULL ids pass; down drops
// only the index and up re-creates it.
func TestMigration0008PaymentVerification(t *testing.T) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) {
			ctx := context.Background()
			d := storetest.NewDBAt(t, o, 7)
			conn, err := pgx.Connect(ctx, d.OwnerURL)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)

			scoped := func(tenant uuid.UUID, fn func(pgx.Tx) error) error {
				return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
						return err
					}
					return fn(tx)
				})
			}
			countScoped := func(tenant uuid.UUID, query string, args ...any) int {
				t.Helper()
				var n int
				err := scoped(tenant, func(tx pgx.Tx) error {
					return tx.QueryRow(ctx, query, args...).Scan(&n)
				})
				if err != nil {
					t.Fatalf("scoped count: %v", err)
				}
				return n
			}

			// Minimal tenant chains (tenant, channel account, customer,
			// conversation, order) for A and B.
			orderOf := map[uuid.UUID]uuid.UUID{}
			for _, s := range []struct{ tenant, channel uuid.UUID }{{tenantA, chanA}, {tenantB, chanB}} {
				err := scoped(s.tenant, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name) VALUES ($1, $2)`, s.tenant, "t-"+s.tenant.String()[:1]); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO channel_accounts (id, tenant_id, channel, external_id, secret_ref)
						VALUES ($1, $2, 'mock', $3, 'env:HMAC_MOCK_SECRET')`, s.channel, s.tenant, "page-"+s.tenant.String()[:1]); err != nil {
						return err
					}
					var cust, conv, order uuid.UUID
					if err := tx.QueryRow(ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
						VALUES ($1, $2, 'psid-x') RETURNING id`, s.tenant, s.channel).Scan(&cust); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `INSERT INTO conversations (tenant_id, customer_id)
						VALUES ($1, $2) RETURNING id`, s.tenant, cust).Scan(&conv); err != nil {
						return err
					}
					err := tx.QueryRow(ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, conversation_id,
						fulfillment_state, payment_state, payment_method, phone, idempotency_key)
						VALUES ($1, 'ORD-T10', $2, $3, 'processing', 'awaiting_verification', 'bkash', '01712345678', 'idem-t10')
						RETURNING id`, s.tenant, cust, conv).Scan(&order)
					orderOf[s.tenant] = order
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			// Followup rows in every status, both tenants, plus one keeper.
			for _, j := range []struct {
				tenant uuid.UUID
				kind   string
				status string
			}{
				{tenantA, "order.followup", "queued"},
				{tenantA, "order.followup", "done"},
				{tenantB, "order.followup", "running"},
				{tenantA, "message.in", "queued"},
			} {
				err := scoped(j.tenant, func(tx pgx.Tx) error {
					// A running row must carry a lease (the 0002 CHECK).
					_, err := tx.Exec(ctx, `INSERT INTO jobs (tenant_id, kind, status, lease_until)
						VALUES ($1, $2, $3, CASE WHEN $3 = 'running' THEN now() + interval '1 hour' END)`, j.tenant, j.kind, j.status)
					return err
				})
				if err != nil {
					t.Fatalf("insert %s job: %v", j.kind, err)
				}
			}

			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("0008 up: %v", err)
			}
			for _, tenant := range []uuid.UUID{tenantA, tenantB} {
				if n := countScoped(tenant, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'order.followup'`, tenant); n != 0 {
					t.Errorf("order.followup rows for tenant %s after 0008 = %d, want 0 (deleted)", tenant, n)
				}
			}
			if n := countScoped(tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'message.in'`, tenantA); n != 1 {
				t.Errorf("message.in jobs after 0008 = %d, want 1 (cleanup deletes only followups)", n)
			}

			insertVer := func(tenant, order uuid.UUID, txn any) error {
				return scoped(tenant, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `INSERT INTO payment_verifications (tenant_id, order_id, txn_id, amount)
						VALUES ($1, $2, $3, 100)`, tenant, order, txn)
					return err
				})
			}
			if err := insertVer(tenantA, orderOf[tenantA], "TXN-DUP"); err != nil {
				t.Fatalf("first TXN-DUP: %v", err)
			}
			if err := insertVer(tenantA, orderOf[tenantA], "TXN-DUP"); pgCode(err) != "23505" {
				t.Errorf("duplicate txn in one tenant: err=%v, want unique_violation 23505", err)
			}
			if err := insertVer(tenantB, orderOf[tenantB], "TXN-DUP"); err != nil {
				t.Errorf("same txn in another tenant: %v, want accepted", err)
			}
			for range 2 {
				if err := insertVer(tenantA, orderOf[tenantA], nil); err != nil {
					t.Errorf("NULL txn: %v, want accepted (partial index)", err)
				}
			}

			indexExists := func() bool {
				var n int
				if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'payment_verifications_tenant_txn_uidx'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n == 1
			}
			if !indexExists() {
				t.Fatal("txn unique index missing after 0008 up")
			}
			if err := storetest.MigrateTo(ctx, d.OwnerURL, 7); err != nil {
				t.Fatalf("down to 7: %v", err)
			}
			if indexExists() {
				t.Error("txn unique index still present after 0008 down")
			}
			if err := insertVer(tenantA, orderOf[tenantA], "TXN-DUP"); err != nil {
				t.Errorf("duplicate txn after down: %v, want accepted (index dropped)", err)
			}
			// Clear duplicates so the index can be re-created, then prove
			// the round-trip.
			if err := scoped(tenantA, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `DELETE FROM payment_verifications WHERE tenant_id = $1 AND txn_id = 'TXN-DUP' AND ctid NOT IN (
					SELECT min(ctid) FROM payment_verifications WHERE tenant_id = $1 AND txn_id = 'TXN-DUP')`, tenantA)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Migrate(ctx, d.OwnerURL); err != nil {
				t.Fatalf("up again: %v", err)
			}
			if !indexExists() {
				t.Error("txn unique index missing after re-up")
			}
		})
	}
}
