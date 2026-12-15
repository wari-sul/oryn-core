package queue_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type env struct {
	ctx   context.Context
	owner *pgx.Conn
	pool  *pgxpool.Pool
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
		t.Fatal(err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return env{ctx: ctx, owner: conn, pool: pool}
}

func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// enqueue commits one job for tenant through the app pool.
func enqueue(t *testing.T, e env, tenant uuid.UUID, kind, dedupe string, runAt time.Time) (int64, bool) {
	t.Helper()
	var id int64
	var inserted bool
	err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		var err error
		id, inserted, err = queue.Enqueue(e.ctx, tx, tenant, kind, json.RawMessage(`{"n":1}`), dedupe, runAt)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id, inserted
}

type jobRow struct {
	status   string
	attempts int32
	lockedBy *string
	lockedAt *time.Time
}

// ownerJob reads a job as the owner (scoped, so it works under forced RLS too).
func ownerJob(t *testing.T, e env, tenant uuid.UUID, id int64) jobRow {
	t.Helper()
	var r jobRow
	err := ownerScoped(e, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT status, attempts, locked_by, locked_at FROM jobs WHERE tenant_id = $1 AND id = $2`, tenant, id).
			Scan(&r.status, &r.attempts, &r.lockedBy, &r.lockedAt)
	})
	if err != nil {
		t.Fatalf("job %d: %v", id, err)
	}
	return r
}

func ownerScoped(e env, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(e.ctx, e.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
			return err
		}
		return fn(tx)
	})
}

func ownerCount(t *testing.T, e env, tenant uuid.UUID, query string, args ...any) int {
	t.Helper()
	var n int
	if err := ownerScoped(e, tenant, func(tx pgx.Tx) error { return tx.QueryRow(e.ctx, query, args...).Scan(&n) }); err != nil {
		t.Fatal(err)
	}
	return n
}

func consumer(t *testing.T, e env, cfg queue.Config) *queue.Consumer {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = quiet
	}
	c, err := queue.NewConsumer(e.pool, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEnqueueDedupeAndScope(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, inserted := enqueue(t, e, tenantA, "work", "dup:1", time.Time{})
		if !inserted || id == 0 {
			t.Fatalf("first enqueue: id=%d inserted=%v", id, inserted)
		}
		if id2, inserted := enqueue(t, e, tenantA, "work", "dup:1", time.Time{}); inserted || id2 != 0 {
			t.Fatalf("duplicate dedupe_key: id=%d inserted=%v, want 0/false", id2, inserted)
		}
		if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND dedupe_key = 'dup:1'`, tenantA); n != 1 {
			t.Fatalf("dedupe_key dup:1 has %d rows, want 1", n)
		}
		// No dedupe key: never deduplicated.
		enqueue(t, e, tenantA, "work", "", time.Time{})
		enqueue(t, e, tenantA, "work", "", time.Time{})
		if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND dedupe_key IS NULL`, tenantA); n != 2 {
			t.Fatalf("jobs without dedupe key: %d, want 2", n)
		}
		// The job belongs to the transaction's tenant.
		idB, _ := enqueue(t, e, tenantB, "work", "b:1", time.Time{})
		if r := ownerJob(t, e, tenantB, idB); r.status != "queued" {
			t.Fatalf("tenant B job: %+v", r)
		}
		// Outside a tenant scope Enqueue fails instead of guessing a tenant.
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			_, _, err := queue.Enqueue(e.ctx, tx, tenantA, "work", nil, "", time.Time{})
			return err
		})
		if err == nil {
			t.Fatal("Enqueue without WithTenant succeeded")
		}
		// Naming a tenant other than the transaction's scope is rejected by RLS.
		err = pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			_, _, err := queue.Enqueue(e.ctx, tx, tenantB, "work", nil, "", time.Time{})
			return err
		})
		if err == nil {
			t.Fatal("Enqueue for tenant B inside tenant A's scope succeeded")
		}
	})
}

// TestExactlyOnce is the T3 acceptance: 1000 jobs, 8 concurrent consumers,
// every job handled exactly once, and its effects committed exactly once.
func TestExactlyOnce(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		const total = 1000
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			for i := range total {
				tenant := tenantA
				if i%2 == 1 {
					tenant = tenantB
				}
				if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
					return err
				}
				if _, _, err := queue.Enqueue(e.ctx, tx, tenant, "work", json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)), fmt.Sprintf("work:%d", i), time.Time{}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		calls := map[int64]int{}
		var scopeErrors atomic.Int32
		handler := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			var scoped string
			if err := tx.QueryRow(ctx, `SELECT current_setting('app.tenant_id')`).Scan(&scoped); err != nil || scoped != j.TenantID.String() {
				scopeErrors.Add(1)
			}
			mu.Lock()
			calls[j.ID]++
			mu.Unlock()
			// A real DB effect, committed only together with the job's completion.
			_, _, err := queue.Enqueue(ctx, tx, j.TenantID, "effect", j.Payload, "", time.Time{})
			return err
		}

		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Minute)
		defer cancel()
		var wg sync.WaitGroup
		for w := range 8 {
			c := consumer(t, e, queue.Config{Worker: fmt.Sprintf("w%d", w), BatchSize: 10, Poll: 5 * time.Millisecond})
			wg.Add(1)
			go func() { defer wg.Done(); _ = c.Consume(ctx, "work", handler) }()
		}
		for {
			// Always filter by tenant: the superuser owner bypasses RLS.
			done := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'work' AND status = 'done'`, tenantA) +
				ownerCount(t, e, tenantB, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'work' AND status = 'done'`, tenantB)
			if done == total {
				break
			}
			if ctx.Err() != nil {
				t.Fatalf("timed out with %d/%d jobs done", done, total)
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		wg.Wait()

		if len(calls) != total {
			t.Errorf("%d distinct jobs handled, want %d", len(calls), total)
		}
		for id, n := range calls {
			if n != 1 {
				t.Errorf("job %d handled %d times", id, n)
			}
		}
		if n := scopeErrors.Load(); n != 0 {
			t.Errorf("%d handler transactions were not scoped to the job's tenant", n)
		}
		// Every job was claimed exactly once: a job stranded by a spurious "lease
		// lost" (and reclaimed after its lease) would show attempts = 2.
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			if n := ownerCount(t, e, tenant, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'work' AND attempts <> 1`, tenant); n != 0 {
				t.Errorf("tenant %s: %d jobs needed more than one claim", tenant, n)
			}
		}
		for _, tenant := range []uuid.UUID{tenantA, tenantB} {
			if n := ownerCount(t, e, tenant, `SELECT count(*) FROM jobs WHERE kind = 'effect' AND tenant_id = $1`, tenant); n != total/2 {
				t.Errorf("tenant %s: %d committed effects, want %d", tenant, n, total/2)
			}
		}
	})
}

// TestCrashedConsumerIsRetried: a consumer that claimed a job and died without
// completing it does not lose the job — it is reclaimed once the lease expires.
func TestCrashedConsumerIsRetried(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		// The "crashed" consumer: claims through the same function, then vanishes.
		var claimed int64
		if err := e.pool.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'crashed', 1, '1 hour')`).Scan(&claimed); err != nil || claimed != id {
			t.Fatalf("crashed claim: id=%d err=%v", claimed, err)
		}

		c := consumer(t, e, queue.Config{Worker: "survivor"})
		var calls atomic.Int32
		h := func(ctx context.Context, tx pgx.Tx, j queue.Job) error { calls.Add(1); return nil }
		if n, err := c.RunOnce(e.ctx, "work", h); err != nil || n != 0 {
			t.Fatalf("lease still live: claimed %d, err=%v; want 0", n, err)
		}
		expireLease(t, e, tenantA, id) // the crashed consumer's lease runs out
		if n, err := c.RunOnce(e.ctx, "work", h); err != nil || n != 1 {
			t.Fatalf("after lease expiry: claimed %d, err=%v; want 1", n, err)
		}
		r := ownerJob(t, e, tenantA, id)
		if calls.Load() != 1 || r.status != "done" || r.attempts != 2 || r.lockedBy != nil || r.lockedAt != nil {
			t.Fatalf("calls=%d job=%+v, want 1 call, done, 2 attempts, lock fields cleared", calls.Load(), r)
		}
	})
}

// Issue #6 (2): completion clears locked_by/locked_at like failure and
// release do, so a done row is never reported as currently held.
func TestCompletedJobClearsLockFields(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		c := consumer(t, e, queue.Config{Worker: "w"})
		if n, err := c.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { return nil }); err != nil || n != 1 {
			t.Fatalf("claimed %d (err=%v), want 1", n, err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "done" || r.lockedBy != nil || r.lockedAt != nil {
			t.Fatalf("completed job: %+v, want done with locked_by/locked_at cleared", r)
		}
	})
}

func TestRetryBackoffAndDeadLetter(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Fails twice, then succeeds.
		id, _ := enqueue(t, e, tenantA, "flaky", "", time.Time{})
		var calls atomic.Int32
		flaky := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			if calls.Add(1) < 3 {
				return errors.New("transient")
			}
			return nil
		}
		c := consumer(t, e, queue.Config{Worker: "w", MaxAttempts: 5, Backoff: func(int32) time.Duration { return 0 }})
		for range 3 {
			if _, err := c.RunOnce(e.ctx, "flaky", flaky); err != nil {
				t.Fatal(err)
			}
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "done" || r.attempts != 3 {
			t.Fatalf("flaky job: %+v, want done after 3 attempts", r)
		}

		// Backoff is honoured: a failed job is not due again before its delay.
		id, _ = enqueue(t, e, tenantA, "slow-retry", "", time.Time{})
		slow := consumer(t, e, queue.Config{Worker: "w2", Backoff: func(int32) time.Duration { return time.Hour }})
		fail := func(ctx context.Context, tx pgx.Tx, j queue.Job) error { return errors.New("boom") }
		if n, _ := slow.RunOnce(e.ctx, "slow-retry", fail); n != 1 {
			t.Fatalf("first claim: %d", n)
		}
		if n, _ := slow.RunOnce(e.ctx, "slow-retry", fail); n != 0 {
			t.Fatalf("job claimed again inside its backoff window")
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 1 || r.lockedBy != nil {
			t.Fatalf("backed-off job: %+v, want queued, 1 attempt, unlocked", r)
		}

		// Always failing: dead-lettered after MaxAttempts, never run again.
		id, _ = enqueue(t, e, tenantA, "poison", "", time.Time{})
		var poisonCalls atomic.Int32
		poison := func(ctx context.Context, tx pgx.Tx, j queue.Job) error { poisonCalls.Add(1); panic("poison pill") }
		dl := consumer(t, e, queue.Config{Worker: "w3", MaxAttempts: 3, Backoff: func(int32) time.Duration { return 0 }})
		for range 5 {
			if _, err := dl.RunOnce(e.ctx, "poison", poison); err != nil {
				t.Fatal(err)
			}
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "dead" || r.attempts != 3 || poisonCalls.Load() != 3 {
			t.Fatalf("poison job: %+v after %d calls, want dead after 3 (panics count as failures)", r, poisonCalls.Load())
		}
	})
}

// A job whose consumers keep crashing reaches the dead-letter limit too: every
// claim counts as an attempt, and an over-limit reclaim is dead-lettered unrun.
func TestCrashLoopIsDeadLettered(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "crashy", "", time.Time{})
		for range 3 {
			if _, err := e.pool.Exec(e.ctx, `SELECT orphis_claim_jobs('crashy', 'crashed', 1, '1 millisecond')`); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond) // let that lease expire
		}
		var calls atomic.Int32
		c := consumer(t, e, queue.Config{Worker: "w", MaxAttempts: 3})
		if _, err := c.RunOnce(e.ctx, "crashy", func(ctx context.Context, tx pgx.Tx, j queue.Job) error { calls.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "dead" || r.attempts != 4 || calls.Load() != 0 {
			t.Fatalf("crash-looping job: %+v, %d calls; want dead, 4 attempts, never run", r, calls.Load())
		}
	})
}

func TestStatusIsChecked(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `UPDATE jobs SET status = 'paused' WHERE tenant_id = $1 AND id = $2`, tenantA, id)
			return err
		})
		if err == nil {
			t.Fatal("jobs.status accepted 'paused'")
		}
	})
}

// Review finding: expiry is judged by the holder's lease, so a consumer with a
// short lease cannot steal a job claimed with a long one.
func TestShortLeaseCannotStealLongLease(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		enqueue(t, e, tenantA, "work", "", time.Time{})
		if _, err := e.pool.Exec(e.ctx, `SELECT orphis_claim_jobs('work', 'patient', 1, '1 hour')`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		thief := consumer(t, e, queue.Config{Worker: "thief", Lease: queue.MinLease})
		if n, err := thief.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { return nil }); err != nil || n != 0 {
			t.Fatalf("short-lease consumer claimed %d live jobs (err=%v)", n, err)
		}
	})
}

func TestLeaseAndWorkerAreValidated(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		for _, q := range []string{
			`SELECT orphis_claim_jobs('work', 'w', 1, '0 seconds')`,
			`SELECT orphis_claim_jobs('work', 'w', 1, '-1 second')`,
			`SELECT orphis_claim_jobs('work', '', 1, '1 second')`,
			`SELECT orphis_claim_jobs('work', 'w', 1, '2 days')`, // above the server-side cap
		} {
			if _, err := e.pool.Exec(e.ctx, q); err == nil {
				t.Errorf("%s: accepted", q)
			}
		}
		if _, err := queue.NewConsumer(e.pool, queue.Config{Worker: "w", Lease: time.Nanosecond}); err == nil {
			t.Error("NewConsumer accepted a lease below MinLease")
		}
		if _, err := queue.NewConsumer(e.pool, queue.Config{}); err == nil {
			t.Error("NewConsumer accepted an empty worker")
		}
	})
}

// Review finding: dedupe keys are per tenant — another tenant's key neither
// drops this tenant's job nor reveals that it exists.
func TestDedupeIsPerTenant(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		if _, inserted := enqueue(t, e, tenantA, "work", "shared-key", time.Time{}); !inserted {
			t.Fatal("tenant A: not inserted")
		}
		if _, inserted := enqueue(t, e, tenantB, "work", "shared-key", time.Time{}); !inserted {
			t.Fatal("tenant B's job was dropped because tenant A holds the same dedupe_key")
		}
	})
}

// Review finding: on shutdown, claimed jobs that never started go back to the
// queue without burning an attempt.
func TestShutdownReleasesUnstartedClaims(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		var ids []int64
		for range 3 {
			id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
			ids = append(ids, id)
		}
		ctx, cancel := context.WithCancel(e.ctx)
		c := consumer(t, e, queue.Config{Worker: "w", BatchSize: 3})
		var calls atomic.Int32
		if n, err := c.RunOnce(ctx, "work", func(context.Context, pgx.Tx, queue.Job) error {
			calls.Add(1)
			cancel() // shutdown arrives while the first job runs
			return nil
		}); err != nil || n != 3 {
			t.Fatalf("claimed %d (err=%v), want 3", n, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("%d handler calls, want 1", calls.Load())
		}
		if r := ownerJob(t, e, tenantA, ids[0]); r.status != "done" {
			t.Fatalf("first job: %+v, want done", r)
		}
		for _, id := range ids[1:] {
			if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 0 || r.lockedBy != nil {
				t.Errorf("unstarted job %d: %+v, want queued, 0 attempts, unlocked", id, r)
			}
		}
	})
}

func TestEmptyPayloadIsEmptyObject(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			_, _, err := queue.Enqueue(e.ctx, tx, tenantA, "work", json.RawMessage{}, "", time.Time{})
			return err
		})
		if err != nil {
			t.Fatalf("empty non-nil payload: %v", err)
		}
	})
}

func TestPoolNeedsHeartbeatHeadroom(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		cfg := e.pool.Config()
		cfg.MaxConns = 1
		small, err := pgxpool.NewWithConfig(e.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer small.Close()
		if _, err := queue.NewConsumer(small, queue.Config{Worker: "w"}); err == nil {
			t.Fatal("NewConsumer accepted a 1-connection pool")
		}
	})
}

// The claim's queued and expired-lease branches merge in run_at order.
func TestClaimOrdersAcrossBranches(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		old, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Hour))
		if _, err := e.pool.Exec(e.ctx, `SELECT orphis_claim_jobs('work', 'crashed', 1, '1 millisecond')`); err != nil {
			t.Fatal(err)
		}
		fresh, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Minute))
		time.Sleep(5 * time.Millisecond)
		rows, err := e.pool.Query(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'w', 10, '1 minute')`)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 2 {
			t.Fatalf("claimed %v, want both the expired (%d) and the queued (%d) job", ids, old, fresh)
		}
		var later int64
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM orphis_claim_jobs('work', 'w2', 10, '1 minute')`).Scan(&later); err != nil || later != 0 {
			t.Fatalf("second claim got %d jobs (err=%v), want 0", later, err)
		}
	})
}

// Issue #6 (1): a claim locks only the rows it claims. A 1-job claim picks
// the earlier-run_at queued job over the expired one; it must not also lock
// the expired job (0003 locked n rows per branch and used n), or a concurrent
// consumer skips both locked rows and gets a spurious empty claim.
func TestClaimDoesNotLockUnusedBranchRows(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		expiredID, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-30*time.Minute))
		if _, err := e.pool.Exec(e.ctx, `SELECT orphis_claim_jobs('work', 'crashed', 1, '1 millisecond')`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond) // the crashed claim's lease lapses
		queuedID, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Hour))

		// Consumer A claims inside a transaction it keeps open, holding its locks.
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		var aGot int64
		if err := tx.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'a', 1, '1 hour')`).Scan(&aGot); err != nil || aGot != queuedID {
			t.Fatalf("consumer A's claim: id=%d err=%v, want the queued job %d", aGot, err, queuedID)
		}
		// Consumer B, on another connection: the queued job is locked by A, but
		// A's 1-job claim never locked the expired job, so B claims it at once
		// instead of an empty claim.
		var bGot int64
		if err := e.pool.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'b', 1, '1 hour')`).Scan(&bGot); err != nil {
			t.Fatalf("consumer B's claim: %v (spurious empty claim while job %d sat due and unlocked by A)", err, expiredID)
		}
		if bGot != expiredID {
			t.Fatalf("consumer B claimed job %d, want the expired job %d", bGot, expiredID)
		}
	})
}

// Review round 1 (finding 1.2): the same-branch version of the spurious
// empty claim. With BatchSize 1 and two due queued jobs, a lock-free top-1
// candidate scan picks the identical head job for both consumers; the second
// must cursor past it to the next queued job, not return empty.
func TestClaimAdvancesPastLockedQueuedJob(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		first, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Hour))
		second, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-30*time.Minute))

		// Consumer A holds its 1-job claim (and its lock) in an open transaction.
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		var aGot int64
		if err := tx.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'a', 1, '1 hour')`).Scan(&aGot); err != nil || aGot != first {
			t.Fatalf("consumer A's claim: id=%d err=%v, want the first queued job %d", aGot, err, first)
		}
		var bGot int64
		if err := e.pool.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'b', 1, '1 hour')`).Scan(&bGot); err != nil {
			t.Fatalf("consumer B's claim: %v (spurious empty claim while job %d sat due)", err, second)
		}
		if bGot != second {
			t.Fatalf("consumer B claimed job %d, want the second queued job %d", bGot, second)
		}
	})
}

// Review round 1 (finding 1.1): a live handler's row lock on the
// earliest-lease expired job must not starve the next expired job behind it.
// The claim cursors past the locked head (lease_until, id) within the call.
func TestClaimAdvancesPastHandlerLockedExpiredJob(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		first, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Hour))
		second, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-30*time.Minute))
		// A crashed consumer claims both in one batch (earliest run_at first),
		// then vanishes; both leases share the same expiry instant.
		rows, err := e.pool.Query(e.ctx, `SELECT job_id, job_claim_token FROM orphis_claim_jobs('work', 'crashed', 2, '1 millisecond')`)
		if err != nil {
			t.Fatal(err)
		}
		type claimedJob struct {
			id  int64
			tok uuid.UUID
		}
		var crashed []claimedJob
		for rows.Next() {
			var c claimedJob
			if err := rows.Scan(&c.id, &c.tok); err != nil {
				t.Fatal(err)
			}
			crashed = append(crashed, c)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(crashed) != 2 || crashed[0].id != first || crashed[1].id != second {
			t.Fatalf("crashed claims: %v, want [%d %d] in run_at order", crashed, first, second)
		}
		firstTok := crashed[0].tok
		time.Sleep(10 * time.Millisecond) // both leases lapse

		// A live handler holds the first job's row lock in its transaction.
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		if _, err := db.New(tx).LoadClaimedJob(e.ctx, db.LoadClaimedJobParams{TenantID: tenantA, ID: first, ClaimToken: uuid.NullUUID{UUID: firstTok, Valid: true}}); err != nil {
			t.Fatal(err)
		}
		var claimed int64
		if err := e.pool.QueryRow(e.ctx, `SELECT job_id FROM orphis_claim_jobs('work', 'rescuer', 1, '1 hour')`).Scan(&claimed); err != nil {
			t.Fatalf("rescuer's claim: %v (spurious empty claim while job %d sat expired and unlocked)", err, second)
		}
		if claimed != second {
			t.Fatalf("rescuer claimed job %d, want the second expired job %d", claimed, second)
		}
	})
}

func expireLease(t *testing.T, e env, tenant uuid.UUID, id int64) {
	t.Helper()
	if err := ownerScoped(e, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE jobs SET lease_until = now() - interval '1 second' WHERE tenant_id = $1 AND id = $2`, tenant, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A live handler is not run twice: while its session lives its transaction holds the job's row lock,
// so even after its lease lapses no claim — by another worker or by the same
// worker name — can take the job (review round 5).
func TestLiveHandlerIsNeverStolen(t *testing.T) {
	for _, thiefName := range []string{"other-worker", "same-name"} {
		t.Run(thiefName, func(t *testing.T) {
			eachOwner(t, func(t *testing.T, e env) {
				id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
				release := make(chan struct{})
				entered := make(chan struct{})
				var calls atomic.Int32
				effect := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
					calls.Add(1)
					_, _, err := queue.Enqueue(ctx, tx, j.TenantID, "effect", nil, "", time.Time{})
					return err
				}
				stalled := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
					close(entered)
					<-release
					return effect(ctx, tx, j)
				}
				// The handler outlives the claim lease; the run lease committed at
				// start covers it, and the row lock backs that up.
				a := consumer(t, e, queue.Config{Worker: "same-name", Lease: queue.MinLease, Timeout: time.Minute})
				done := make(chan error, 1)
				go func() { _, err := a.RunOnce(e.ctx, "work", stalled); done <- err }()
				<-entered
				time.Sleep(queue.MinLease + 200*time.Millisecond)
				var live bool
				if err := ownerScoped(e, tenantA, func(tx pgx.Tx) error { // plain SELECT: not blocked by the row lock
					return tx.QueryRow(e.ctx, `SELECT lease_until > now() + interval '30 seconds' FROM jobs WHERE tenant_id = $1 AND id = $2`, tenantA, id).Scan(&live)
				}); err != nil || !live {
					t.Fatalf("running job's lease does not cover its handler run (live=%v err=%v)", live, err)
				}
				thief := consumer(t, e, queue.Config{Worker: thiefName})
				if n, err := thief.RunOnce(e.ctx, "work", effect); err != nil || n != 0 {
					t.Fatalf("a live handler's job was claimed again: n=%d err=%v", n, err)
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if r := ownerJob(t, e, tenantA, id); r.status != "done" || r.attempts != 1 {
					t.Fatalf("job: %+v, want done after 1 claim", r)
				}
				if calls.Load() != 1 {
					t.Fatalf("handler ran %d times, want 1", calls.Load())
				}
				if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'effect'`, tenantA); n != 1 {
					t.Fatalf("%d committed effects, want 1", n)
				}
			})
		})
	}
}

// A superseded claim token matches nothing: after a crashed claim is reclaimed
// (under the same worker name), its old token can neither load, complete, fail,
// renew nor release the job.
func TestSupersededTokenIsFenced(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		var old uuid.UUID
		if err := e.pool.QueryRow(e.ctx, `SELECT job_claim_token FROM orphis_claim_jobs('work', 'w', 1, '300 milliseconds')`).Scan(&old); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		var current uuid.UUID
		if err := e.pool.QueryRow(e.ctx, `SELECT job_claim_token FROM orphis_claim_jobs('work', 'w', 1, '1 hour')`).Scan(&current); err != nil || current == old {
			t.Fatalf("reclaim: token %v (old %v), err=%v", current, old, err)
		}
		stale := uuid.NullUUID{UUID: old, Valid: true}
		err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			q := db.New(tx)
			if _, err := q.LoadClaimedJob(e.ctx, db.LoadClaimedJobParams{TenantID: tenantA, ID: id, ClaimToken: stale}); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("stale token loaded the job (err=%v)", err)
			}
			if n, err := q.CompleteJob(e.ctx, db.CompleteJobParams{TenantID: tenantA, ID: id, ClaimToken: stale}); err != nil || n != 0 {
				t.Errorf("stale token completed the job: n=%d err=%v", n, err)
			}
			if _, err := q.FailJob(e.ctx, db.FailJobParams{MaxAttempts: 5, TenantID: tenantA, ID: id, ClaimToken: stale}); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("stale token failed the job (err=%v)", err)
			}
			if n, err := q.HeartbeatJobs(e.ctx, db.HeartbeatJobsParams{Lease: pgtype.Interval{Microseconds: 60e6, Valid: true}, TenantID: tenantA, Ids: []int64{id}, Tokens: []uuid.UUID{old}}); err != nil || n != 0 {
				t.Errorf("stale token renewed the lease: %d rows err=%v", n, err)
			}
			if n, err := q.ReleaseJobs(e.ctx, db.ReleaseJobsParams{TenantID: tenantA, Ids: []int64{id}, Tokens: []uuid.UUID{old}}); err != nil || n != 0 {
				t.Errorf("stale token released the job: n=%d err=%v", n, err)
			}
			if n, err := q.SnoozeJob(e.ctx, db.SnoozeJobParams{Delay: pgtype.Interval{Microseconds: 1e6, Valid: true}, TenantID: tenantA, ID: id, ClaimToken: stale}); err != nil || n != 0 {
				t.Errorf("stale token snoozed the job: n=%d err=%v", n, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "running" || r.attempts != 2 {
			t.Fatalf("job after stale-token attempts: %+v, want still running under the new claim", r)
		}
	})
}

// Heartbeats keep the not-yet-started jobs of a batch leased while an earlier
// job of the batch runs longer than the lease.
func TestHeartbeatKeepsBatchLeased(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		first, _ := enqueue(t, e, tenantA, "slow", "", time.Now().Add(-time.Minute))
		second, _ := enqueue(t, e, tenantB, "slow", "", time.Now().Add(-time.Second))
		const lease = 600 * time.Millisecond
		running := make(chan struct{})
		h := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			if j.ID == first {
				close(running)
				time.Sleep(3 * lease)
			}
			return nil
		}
		a := consumer(t, e, queue.Config{Worker: "a", BatchSize: 2, Lease: lease})
		done := make(chan error, 1)
		go func() { _, err := a.RunOnce(e.ctx, "slow", h); done <- err }()
		<-running
		thief := consumer(t, e, queue.Config{Worker: "thief", Lease: lease})
		deadline := time.Now().Add(3 * lease)
		for time.Now().Before(deadline) {
			if n, err := thief.RunOnce(e.ctx, "slow", h); err != nil || n != 0 {
				t.Fatalf("claimed-but-unstarted job was taken while its consumer heartbeated (n=%d err=%v)", n, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, first); r.status != "done" || r.attempts != 1 {
			t.Fatalf("first job: %+v, want done once", r)
		}
		if r := ownerJob(t, e, tenantB, second); r.status != "done" || r.attempts != 1 {
			t.Fatalf("second job: %+v, want done once", r)
		}
	})
}

// A claimed-but-unstarted job lost to a reclaim (missed renewals) is never run
// by its original consumer.
func TestLostBatchJobIsSkipped(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		first, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Minute))
		second, _ := enqueue(t, e, tenantA, "work", "", time.Now().Add(-time.Second))
		const lease = 600 * time.Millisecond
		running := make(chan struct{})
		var mu sync.Mutex
		calls := map[int64][]string{}
		handler := func(name string) queue.Handler {
			return func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
				mu.Lock()
				calls[j.ID] = append(calls[j.ID], name)
				mu.Unlock()
				if name == "a" && j.ID == first {
					close(running)
					time.Sleep(2 * lease)
				}
				return nil
			}
		}
		a := consumer(t, e, queue.Config{Worker: "a", BatchSize: 2, Lease: lease})
		done := make(chan error, 1)
		go func() { _, err := a.RunOnce(e.ctx, "work", handler("a")); done <- err }()
		<-running
		expireLease(t, e, tenantA, second)
		if n, err := consumer(t, e, queue.Config{Worker: "b"}).RunOnce(e.ctx, "work", handler("b")); err != nil || n != 1 {
			t.Fatalf("b reclaimed %d (err=%v), want the expired second job", n, err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := calls[second]; len(got) != 1 || got[0] != "b" {
			t.Fatalf("second job handled by %v, want only b", got)
		}
		if r := ownerJob(t, e, tenantA, second); r.status != "done" {
			t.Fatalf("second job: %+v", r)
		}
	})
}

// A handler interrupted by shutdown (it returns the cancellation) rolled back:
// the job is handed back at once and the attempt refunded — a deploy must not
// push a healthy job toward the dead-letter limit (review round 5; hangs are
// bounded by Config.Timeout instead).
func TestInterruptedHandlerIsReleased(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		ctx, cancel := context.WithCancel(e.ctx)
		c := consumer(t, e, queue.Config{Worker: "w"})
		if n, err := c.RunOnce(ctx, "work", func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			if _, _, err := queue.Enqueue(ctx, tx, j.TenantID, "effect", nil, "", time.Time{}); err != nil {
				return err
			}
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 0 || r.lockedBy != nil {
			t.Fatalf("interrupted job: %+v, want queued, 0 attempts, unlocked", r)
		}
		if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'effect'`, tenantA); n != 0 {
			t.Fatalf("%d effects from the interrupted handler, want 0", n)
		}
	})
}

// A handler that hangs is bounded by Config.Timeout; a timeout is a failure that
// counts, so the job is eventually dead-lettered.
func TestHungHandlerTimesOutAndDeadLetters(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		hang := func(ctx context.Context, tx pgx.Tx, j queue.Job) error { <-ctx.Done(); return ctx.Err() }
		c := consumer(t, e, queue.Config{Worker: "w", Timeout: 100 * time.Millisecond, MaxAttempts: 2, Backoff: func(int32) time.Duration { return 0 }})
		for range 2 {
			if n, err := c.RunOnce(e.ctx, "work", hang); err != nil || n != 1 {
				t.Fatalf("n=%d err=%v", n, err)
			}
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "dead" || r.attempts != 2 {
			t.Fatalf("hung job: %+v, want dead after 2 timed-out attempts", r)
		}
	})
}

// During shutdown the one rule applies whatever the handler returned: the job is
// released and the attempt refunded (round 10; errors during shutdown cannot be
// told apart reliably — a persistent one recurs outside shutdown and is counted).
func TestErrorDuringShutdownIsReleased(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		ctx, cancel := context.WithCancel(e.ctx)
		c := consumer(t, e, queue.Config{Worker: "w", Backoff: func(int32) time.Duration { return time.Hour }})
		if _, err := c.RunOnce(ctx, "work", func(context.Context, pgx.Tx, queue.Job) error {
			cancel()
			return errors.New("validation failed")
		}); err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 0 || r.lockedBy != nil {
			t.Fatalf("job: %+v, want released with the attempt refunded", r)
		}
	})
}

// Review round 6: a handler that runs past the claim lease and then fails gets
// its failure (and backoff) recorded in its own row-locked transaction — no
// claim can slip in between the rollback and the failure being written.
func TestLongFailureKeepsItsBackoff(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		a := consumer(t, e, queue.Config{Worker: "a", Lease: queue.MinLease, Timeout: time.Minute, Backoff: func(int32) time.Duration { return time.Hour }})
		done := make(chan error, 1)
		entered := make(chan struct{})
		go func() {
			_, err := a.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error {
				close(entered)
				time.Sleep(3 * queue.MinLease)
				return errors.New("upstream timeout")
			})
			done <- err
		}()
		<-entered // A holds the job; only a race at failure time could free it
		thief := consumer(t, e, queue.Config{Worker: "thief"})
		var stolen atomic.Int32
		stop := time.Now().Add(4 * queue.MinLease)
		for time.Now().Before(stop) {
			n, err := thief.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { stolen.Add(1); return nil })
			if err != nil {
				t.Fatal(err)
			}
			_ = n
			time.Sleep(20 * time.Millisecond)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if stolen.Load() != 0 {
			t.Fatalf("job ran %d more times during/after a long failing run — backoff skipped", stolen.Load())
		}
		r := ownerJob(t, e, tenantA, id)
		var backedOff bool
		if err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT run_at > now() + interval '30 minutes' FROM jobs WHERE tenant_id = $1 AND id = $2`, tenantA, id).Scan(&backedOff)
		}); err != nil {
			t.Fatal(err)
		}
		if r.status != "queued" || r.attempts != 1 || !backedOff {
			t.Fatalf("job: %+v backedOff=%v, want queued, 1 attempt, run_at an hour out", r, backedOff)
		}
	})
}

// A handler cancelled while its query runs (timeout or shutdown) may break the
// run transaction's connection (pgx's default context watcher); the outcome —
// failure with backoff, or release — is then recorded by the fresh-transaction
// fallback, still fenced by the claim token and protected by the run lease.
func TestCancelledQueryKeepsTheConnection(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		sleep := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			_, err := tx.Exec(ctx, `SELECT pg_sleep(30)`)
			return err
		}
		// Timeout mid-query: a counted failure, with backoff.
		id, _ := enqueue(t, e, tenantA, "timeout", "", time.Time{})
		c := consumer(t, e, queue.Config{Worker: "w", Timeout: 200 * time.Millisecond, Backoff: func(int32) time.Duration { return time.Hour }})
		start := time.Now()
		if n, err := c.RunOnce(e.ctx, "timeout", sleep); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Fatalf("timed-out handler took %s to be cut off", d)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 1 || r.lockedBy != nil {
			t.Fatalf("timed-out job: %+v, want queued with 1 attempt (failure recorded)", r)
		}
		// Shutdown mid-query: released, attempt refunded.
		id2, _ := enqueue(t, e, tenantA, "shutdown", "", time.Time{})
		ctx, cancel := context.WithCancel(e.ctx)
		time.AfterFunc(200*time.Millisecond, cancel)
		if n, err := c.RunOnce(ctx, "shutdown", sleep); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		if r := ownerJob(t, e, tenantA, id2); r.status != "queued" || r.attempts != 0 || r.lockedBy != nil {
			t.Fatalf("interrupted job: %+v, want released with the attempt refunded", r)
		}
	})
}

// A handler that ignores its context cannot hold the consumer: the run is
// abandoned after Timeout+Lease and the consumer moves on. The job stays locked
// by the stray handler's transaction — never run again meanwhile — and when the
// handler finally returns, its own goroutine records the outcome (round 14).
func TestUncooperativeHandlerIsAbandoned(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		unblock, release := unblocker(t)
		stubborn := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			<-unblock // ignores ctx entirely
			return nil
		}
		c := consumer(t, e, queue.Config{Worker: "stuck", Timeout: 200 * time.Millisecond, Lease: queue.MinLease})
		start := time.Now()
		if n, err := c.RunOnce(e.ctx, "work", stubborn); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Fatalf("consumer was held for %s by a handler ignoring its deadline", d)
		}
		if c.Abandoned() != 1 {
			t.Fatalf("Abandoned() = %d, want 1", c.Abandoned())
		}
		var reran atomic.Int32
		other := consumer(t, e, queue.Config{Worker: "other"})
		for range 5 {
			if _, err := other.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { reran.Add(1); return nil }); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if reran.Load() != 0 {
			t.Fatalf("job ran again (%d) while its abandoned handler was alive", reran.Load())
		}
		release() // the stray handler returns successfully, late
		waitForStatus(t, e, tenantA, id, "done", 10*time.Second)
		if reran.Load() != 0 {
			t.Fatalf("job ran again (%d)", reran.Load())
		}
	})
}

// The handler's row lock is the second layer under the run lease: a job whose
// lease has lapsed but whose handler transaction is still alive cannot be
// claimed (mutation K1 survived without this direct test).
func TestRowLockBlocksReclaimOfLapsedLease(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		var tok uuid.UUID
		if err := e.pool.QueryRow(e.ctx, `SELECT job_claim_token FROM orphis_claim_jobs('work', 'holder', 1, '1 millisecond')`).Scan(&tok); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond) // the lease has lapsed
		tx, err := e.pool.Begin(e.ctx)    // ...but a handler transaction holds the job
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		if _, err := db.New(tx).LoadClaimedJob(e.ctx, db.LoadClaimedJobParams{TenantID: tenantA, ID: id, ClaimToken: uuid.NullUUID{UUID: tok, Valid: true}}); err != nil {
			t.Fatal(err)
		}
		var claimed int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM orphis_claim_jobs('work', 'thief', 10, '1 minute')`).Scan(&claimed); err != nil {
			t.Fatal(err)
		}
		if claimed != 0 {
			t.Fatalf("a job held by a live handler transaction was claimed (%d) once its lease lapsed", claimed)
		}
		if err := tx.Rollback(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM orphis_claim_jobs('work', 'thief', 10, '1 minute')`).Scan(&claimed); err != nil || claimed != 1 {
			t.Fatalf("after the handler transaction ended the lapsed job was not reclaimable: %d err=%v", claimed, err)
		}
	})
}

// Review round 8: a heartbeat never shortens a job's lease (a just-started job
// holds a longer run lease) and never waits on a row a running handler locked.
func TestHeartbeatNeverShortensOrWaits(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		var tok uuid.UUID
		if err := e.pool.QueryRow(e.ctx, `SELECT job_claim_token FROM orphis_claim_jobs('work', 'w', 1, '1 hour')`).Scan(&tok); err != nil {
			t.Fatal(err)
		}
		heartbeat := func(ctx context.Context) (int64, error) {
			var n int64
			err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
				if err := store.WithTenant(ctx, tx, tenantA); err != nil {
					return err
				}
				var err error
				n, err = db.New(tx).HeartbeatJobs(ctx, db.HeartbeatJobsParams{Lease: pgtype.Interval{Microseconds: 1e6, Valid: true}, TenantID: tenantA, Ids: []int64{id}, Tokens: []uuid.UUID{tok}})
				return err
			})
			return n, err
		}
		if n, err := heartbeat(e.ctx); err != nil || n != 1 {
			t.Fatalf("heartbeat: n=%d err=%v", n, err)
		}
		var long bool
		if err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT lease_until > now() + interval '30 minutes' FROM jobs WHERE tenant_id = $1 AND id = $2`, tenantA, id).Scan(&long)
		}); err != nil || !long {
			t.Fatalf("a 1s heartbeat shortened a 1h lease (err=%v)", err)
		}
		// A handler holds the row: the heartbeat skips it at once instead of waiting.
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		if _, err := db.New(tx).LoadClaimedJob(e.ctx, db.LoadClaimedJobParams{TenantID: tenantA, ID: id, ClaimToken: uuid.NullUUID{UUID: tok, Valid: true}}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
		defer cancel()
		if n, err := heartbeat(ctx); err != nil || n != 0 {
			t.Fatalf("heartbeat on a handler-locked row: n=%d err=%v, want 0 rows without waiting", n, err)
		}
	})
}

// Review round 8: the default backoff tolerates a non-positive attempt count
// (it used to panic on a negative shift).
func TestDefaultBackoffToleratesOddAttempts(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		if err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `UPDATE jobs SET attempts = -1 WHERE tenant_id = $1 AND id = $2`, tenantA, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		c := consumer(t, e, queue.Config{Worker: "w"}) // default Backoff
		if _, err := c.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { return errors.New("boom") }); err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 0 {
			t.Fatalf("job: %+v, want queued after the failed attempt", r)
		}
	})
}

// Review round 9: a handler that swallows a failed statement and returns nil
// leaves the transaction aborted, so completion cannot be written. That must be
// a counted failure with backoff — never a refunded release that hot-loops.
func TestSuccessOverAbortedTransactionIsBackedOff(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		c := consumer(t, e, queue.Config{Worker: "w", Backoff: func(int32) time.Duration { return time.Hour }})
		var calls atomic.Int32
		swallow := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			calls.Add(1)
			_, _ = tx.Exec(ctx, `SELECT 1/0`) // error ignored: the transaction is now aborted
			return nil
		}
		for range 3 {
			if _, err := c.RunOnce(e.ctx, "work", swallow); err != nil {
				t.Fatal(err)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("handler ran %d times in quick succession, want 1 (backoff must apply)", calls.Load())
		}
		var backedOff bool
		if err := ownerScoped(e, tenantA, func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT run_at > now() + interval '30 minutes' FROM jobs WHERE tenant_id = $1 AND id = $2`, tenantA, id).Scan(&backedOff)
		}); err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 1 || !backedOff {
			t.Fatalf("job: %+v backedOff=%v, want a counted, backed-off failure", r, backedOff)
		}
	})
}

func TestTimeoutAboveSanityBoundIsRejected(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		if _, err := queue.NewConsumer(e.pool, queue.Config{Worker: "w", Timeout: 30 * 24 * time.Hour}); err == nil {
			t.Fatal("NewConsumer accepted a 30-day handler timeout (above MaxTimeout)")
		}
	})
}

// The run lease covers the lock wait, the handler timeout and the bookkeeping,
// so a fallback can still record the outcome before anyone may reclaim.
func TestRunLeaseCoversTheWholeRun(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		enqueue(t, e, tenantA, "work", "", time.Time{})
		var leaseSeconds float64
		c := consumer(t, e, queue.Config{Worker: "w", Timeout: time.Minute, Lease: time.Second})
		if _, err := c.RunOnce(e.ctx, "work", func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			return tx.QueryRow(ctx, `SELECT extract(epoch FROM lease_until - now()) FROM jobs WHERE tenant_id = $1 AND id = $2`, j.TenantID, j.ID).Scan(&leaseSeconds)
		}); err != nil {
			t.Fatal(err)
		}
		// runHold for this config (TestRunHoldFormula: 167s), minus the little
		// elapsed between start and the handler. A 2s window: dropping any 5s+
		// term (167 -> 162) fails this.
		if leaseSeconds < 165 || leaseSeconds > 167 {
			t.Fatalf("run lease is %.1fs from the handler's start, want ~167s (the full runHold)", leaseSeconds)
		}
	})
}

// Review round 12: the queue's own lock bound must not leak into handler code
// (a handler waiting on a contended row, e.g. stock, keeps the default).
func TestHandlerSeesDefaultLockTimeout(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		enqueue(t, e, tenantA, "work", "", time.Time{})
		var inside, outside string
		if err := e.pool.QueryRow(e.ctx, `SHOW lock_timeout`).Scan(&outside); err != nil {
			t.Fatal(err)
		}
		c := consumer(t, e, queue.Config{Worker: "w"})
		if _, err := c.RunOnce(e.ctx, "work", func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			return tx.QueryRow(ctx, `SHOW lock_timeout`).Scan(&inside)
		}); err != nil {
			t.Fatal(err)
		}
		if inside != outside {
			t.Fatalf("handler runs with lock_timeout %q, want the default %q", inside, outside)
		}
	})
}

func waitForStatus(t *testing.T, e env, tenant uuid.UUID, id int64, want string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		r := ownerJob(t, e, tenant, id)
		if r.status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %d: %+v, want status %s within %s", id, r, want, within)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// An abandoned handler that finally returns an error gets a counted failure,
// recorded by its own goroutine; until then the job is never run again.
func TestAbandonedLateFailureIsCounted(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		unblock, release := unblocker(t)
		stray := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			<-unblock // hangs, ignoring ctx
			return errors.New("upstream call failed")
		}
		c := consumer(t, e, queue.Config{Worker: "stray", Timeout: 200 * time.Millisecond, Lease: queue.MinLease, Backoff: func(int32) time.Duration { return time.Hour }})
		if n, err := c.RunOnce(e.ctx, "work", stray); err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		var reran atomic.Int32
		rescuer := consumer(t, e, queue.Config{Worker: "rescuer"})
		for range 5 {
			if _, err := rescuer.RunOnce(e.ctx, "work", func(context.Context, pgx.Tx, queue.Job) error { reran.Add(1); return nil }); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if reran.Load() != 0 {
			t.Fatalf("job ran again (%d) while its abandoned handler was alive", reran.Load())
		}
		release()
		waitForStatus(t, e, tenantA, id, "queued", 10*time.Second)
		if r := ownerJob(t, e, tenantA, id); r.attempts != 1 {
			t.Fatalf("late failure: %+v, want a counted failure (1 attempt)", r)
		}
	})
}

// unblocker returns a channel a stray handler waits on and an idempotent
// release, also run at cleanup so a failing test never leaves a handler (and
// its pool connection) blocked — which would hang pool.Close.
func unblocker(t *testing.T) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}

// Review round 16: on shutdown an uncooperative handler gets only a short grace
// before it is abandoned — shutdown is not held for Timeout+Lease — and its late
// outcome is still recorded (a late success is kept, like any finished work).
func TestShutdownAbandonsUncooperativeHandlerQuickly(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "work", "", time.Time{})
		unblock, release := unblocker(t)
		entered := make(chan struct{})
		c := consumer(t, e, queue.Config{Worker: "w", Timeout: time.Minute, Lease: queue.MinLease})
		ctx, cancel := context.WithCancel(e.ctx)
		go func() {
			_, _ = c.RunOnce(ctx, "work", func(context.Context, pgx.Tx, queue.Job) error {
				close(entered)
				<-unblock // ignores ctx
				return nil
			})
		}()
		<-entered
		start := time.Now()
		cancel()
		deadline := time.Now().Add(5 * time.Second)
		for c.AbandonedAtShutdown() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("shutdown did not abandon the uncooperative handler within 5s")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if c.Abandoned() != 0 {
			t.Fatalf("shutdown-grace abandonment counted as a deadline bug (Abandoned=%d)", c.Abandoned())
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("abandoned after %s, want about the grace (Lease %s)", d, queue.MinLease)
		}
		// Wait blocks until the slow handler has returned and recorded its outcome.
		wctx, wcancel := context.WithTimeout(e.ctx, 300*time.Millisecond)
		if err := c.Wait(wctx); err == nil {
			t.Fatal("Wait returned while the abandoned handler was still running")
		}
		wcancel()
		release() // the handler's work succeeded after all: it is kept, even during shutdown
		wctx, wcancel = context.WithTimeout(e.ctx, 10*time.Second)
		defer wcancel()
		if err := c.Wait(wctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "done" {
			t.Fatalf("job after Wait: %+v, want done (late success kept)", r)
		}
	})
}

// Review round 17: a batch runs in run_at order (UPDATE ... RETURNING has no
// order of its own).
func TestBatchRunsInRunAtOrder(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		base := time.Now().Add(-time.Hour)
		// Inserted newest-first, so id order and run_at order disagree.
		var want []int64
		for i := 4; i >= 0; i-- {
			id, _ := enqueue(t, e, tenantA, "work", "", base.Add(time.Duration(i)*time.Minute))
			want = append([]int64{id}, want...)
		}
		var got []int64
		c := consumer(t, e, queue.Config{Worker: "w", BatchSize: 5})
		if _, err := c.RunOnce(e.ctx, "work", func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			got = append(got, j.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("batch ran in order %v, want run_at order %v", got, want)
		}
	})
}

func TestBatchSizeAboveClaimCapIsRejected(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		if _, err := queue.NewConsumer(e.pool, queue.Config{Worker: "w", BatchSize: queue.MaxBatchSize + 1}); err == nil {
			t.Fatal("NewConsumer accepted a BatchSize above the claim's cap")
		}
	})
}

// The Go constant matches the claim function's actual cap.
func TestMaxBatchSizeMatchesClaimCap(t *testing.T) {
	e := newEnv(t, storetest.SuperuserOwner)
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO jobs (tenant_id, kind) SELECT $1, 'bulk' FROM generate_series(1, $2::int)`, tenantA, queue.MaxBatchSize+5)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM orphis_claim_jobs('bulk', 'w', $1, '1 minute')`, queue.MaxBatchSize*2).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != queue.MaxBatchSize {
		t.Fatalf("claim cap is %d, queue.MaxBatchSize is %d", n, queue.MaxBatchSize)
	}
}

// Concurrent Wait and stray registration must be safe (round 18: a WaitGroup
// Add racing a Wait at zero is a misuse).
func TestWaitRacesStraysSafely(t *testing.T) {
	e := newEnv(t, storetest.SuperuserOwner)
	c := consumer(t, e, queue.Config{Worker: "w"})
	ctx, cancel := context.WithTimeout(e.ctx, time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Wait(ctx) }()
	}
	wg.Wait()
}

// Review round 22/23: a handler abandoned at shutdown that then outlives its own
// deadline (Timeout+Lease) is the handler bug after all — it reaches Abandoned().
func TestShutdownAbandonedThenOverdueCountsAsAbandoned(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		enqueue(t, e, tenantA, "work", "", time.Time{})
		unblock, release := unblocker(t)
		entered := make(chan struct{})
		c := consumer(t, e, queue.Config{Worker: "w", Timeout: 300 * time.Millisecond, Lease: queue.MinLease})
		ctx, cancel := context.WithCancel(e.ctx)
		go func() {
			_, _ = c.RunOnce(ctx, "work", func(context.Context, pgx.Tx, queue.Job) error {
				close(entered)
				<-unblock // ignores ctx
				return nil
			})
		}()
		<-entered
		cancel() // shutdown: abandoned after the grace, counted AtShutdown first
		deadline := time.Now().Add(5 * time.Second)
		for c.AbandonedAtShutdown() == 0 || c.Abandoned() == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("AbandonedAtShutdown=%d Abandoned=%d, want both 1 once the stray outlived Timeout+Lease", c.AbandonedAtShutdown(), c.Abandoned())
			}
			time.Sleep(20 * time.Millisecond)
		}
		release()
		wctx, wcancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer wcancel()
		if err := c.Wait(wctx); err != nil {
			t.Fatal(err)
		}
	})
}

// Snooze requeues without counting a failure: the handler's writes are rolled
// back, the attempt is refunded and the job is due again after the delay — so a
// job can snooze past MaxAttempts and still run.
func TestSnoozeRequeuesWithoutCountingAttempts(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "snooze", "", time.Time{})
		c := consumer(t, e, queue.Config{Worker: "w", MaxAttempts: 2})
		var calls atomic.Int32
		h := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			if calls.Add(1) <= 3 {
				if _, err := tx.Exec(ctx, `UPDATE jobs SET payload = '{"written":true}' WHERE tenant_id = $1 AND id = $2`, j.TenantID, j.ID); err != nil {
					return err
				}
				return queue.Snooze(time.Millisecond)
			}
			return nil
		}
		for range 3 {
			if n, err := c.RunOnce(e.ctx, "snooze", h); err != nil || n != 1 {
				t.Fatalf("RunOnce = %d, %v", n, err)
			}
			if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 0 || r.lockedBy != nil {
				t.Fatalf("snoozed job: %+v, want queued, 0 attempts, unlocked", r)
			}
			if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND id = $2 AND payload ? 'written'`, tenantA, id); n != 0 {
				t.Fatal("snoozed handler's writes were kept")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if n, err := c.RunOnce(e.ctx, "snooze", h); err != nil || n != 1 {
			t.Fatalf("RunOnce = %d, %v", n, err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "done" || r.attempts != 1 {
			t.Fatalf("job: %+v, want done after 1 counted attempt", r)
		}

		// The delay is honoured.
		id, _ = enqueue(t, e, tenantA, "snooze-long", "", time.Time{})
		long := func(context.Context, pgx.Tx, queue.Job) error { return queue.Snooze(time.Hour) }
		if n, _ := c.RunOnce(e.ctx, "snooze-long", long); n != 1 {
			t.Fatal("first claim")
		}
		if n, _ := c.RunOnce(e.ctx, "snooze-long", long); n != 0 {
			t.Fatal("job claimed again inside its snooze")
		}
		if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND id = $2 AND run_at > now() + interval '50 minutes'`, tenantA, id); n != 1 {
			t.Fatal("snooze delay not applied")
		}
	})
}

// A Permanent error dead-letters the job on the attempt that returned it —
// whatever MaxAttempts says — rolls the handler's writes back, and never runs
// the handler again. A plain error with the same budget is still retried.
func TestPermanentErrorDeadLettersOnFirstAttempt(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		cause := errors.New("channel said no")
		var calls atomic.Int32
		rejected := func(ctx context.Context, tx pgx.Tx, j queue.Job) error {
			calls.Add(1)
			if _, err := tx.Exec(ctx, `INSERT INTO jobs (tenant_id, kind, payload) VALUES ($1, 'side-effect', '{}')`, j.TenantID); err != nil {
				return err
			}
			return fmt.Errorf("send: %w", queue.Permanent(cause)) // wrapped further: still permanent
		}
		id, _ := enqueue(t, e, tenantA, "perm", "", time.Time{})
		c := consumer(t, e, queue.Config{Worker: "w", MaxAttempts: 5, Backoff: func(int32) time.Duration { return 0 }})
		for range 3 {
			if _, err := c.RunOnce(e.ctx, "perm", rejected); err != nil {
				t.Fatal(err)
			}
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "dead" || r.attempts != 1 || r.lockedBy != nil || calls.Load() != 1 {
			t.Fatalf("permanently failed job: %+v after %d calls, want dead after 1 attempt, unlocked", r, calls.Load())
		}
		if n := ownerCount(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'side-effect'`, tenantA); n != 0 {
			t.Fatalf("a permanently failed handler's writes were kept (%d rows)", n)
		}

		// Control: the same budget retries a plain error.
		id, _ = enqueue(t, e, tenantA, "plain", "", time.Time{})
		plain := func(context.Context, pgx.Tx, queue.Job) error { return cause }
		if _, err := c.RunOnce(e.ctx, "plain", plain); err != nil {
			t.Fatal(err)
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "queued" || r.attempts != 1 {
			t.Fatalf("plain failure: %+v, want queued for retry", r)
		}
	})
}

// A permanent failure on a later attempt dead-letters at once too.
func TestPermanentErrorAfterRetriesDeadLetters(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		id, _ := enqueue(t, e, tenantA, "perm-late", "", time.Time{})
		var calls atomic.Int32
		h := func(context.Context, pgx.Tx, queue.Job) error {
			if calls.Add(1) < 3 {
				return errors.New("transient")
			}
			return queue.Permanent(errors.New("rejected"))
		}
		c := consumer(t, e, queue.Config{Worker: "w", MaxAttempts: 10, Backoff: func(int32) time.Duration { return 0 }})
		for range 5 {
			if _, err := c.RunOnce(e.ctx, "perm-late", h); err != nil {
				t.Fatal(err)
			}
		}
		if r := ownerJob(t, e, tenantA, id); r.status != "dead" || r.attempts != 3 || calls.Load() != 3 {
			t.Fatalf("job: %+v after %d calls, want dead on attempt 3", r, calls.Load())
		}
	})
}

func TestPermanentWrapsAndDetects(t *testing.T) {
	if queue.Permanent(nil) != nil {
		t.Fatal("Permanent(nil) must be nil")
	}
	cause := errors.New("cause")
	p := queue.Permanent(cause)
	if !errors.Is(p, cause) || !queue.IsPermanent(p) || !queue.IsPermanent(fmt.Errorf("ctx: %w", p)) {
		t.Fatalf("Permanent(%v) = %v: unwrap or detection failed", cause, p)
	}
	if queue.IsPermanent(cause) || queue.IsPermanent(nil) || queue.IsPermanent(queue.Snooze(time.Second)) {
		t.Fatal("a plain error, nil or a snooze must not be permanent")
	}
}
