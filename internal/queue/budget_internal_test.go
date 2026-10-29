package queue

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

var internalTenant = uuid.MustParse("a0000000-0000-4000-8000-000000000001")

// jobState is a job row as the owner sees it.
type jobState struct {
	status                   string
	attempts                 int32
	backoff, leased, tokened bool // run_at in the future; lease_until / claim_token set
}

// startedJob returns a consumer and one of its jobs, claimed and started (run
// lease committed), plus a reader for that job's row.
func startedJob(t *testing.T, owner storetest.Owner) (*Consumer, Job, func() jobState) {
	t.Helper()
	ctx := context.Background()
	d := storetest.NewDB(t, owner)
	oc, err := pgx.Connect(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { oc.Close(context.Background()) })
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, oc, f); err != nil {
		t.Fatal(err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var id int64
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, internalTenant); err != nil {
			return err
		}
		id, _, err = Enqueue(ctx, tx, internalTenant, "internal", json.RawMessage(`{}`), "", time.Time{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c, err := NewConsumer(pool, Config{Worker: "w", Timeout: 5 * time.Second, Backoff: func(int32) time.Duration { return time.Hour }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := c.claim(ctx, "internal")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %v %v", jobs, err)
	}
	if _, err := c.start(ctx, jobs[0]); err != nil {
		t.Fatal(err)
	}
	read := func() jobState {
		t.Helper()
		var s jobState
		if err := pgx.BeginFunc(ctx, oc, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", internalTenant.String()); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT status, attempts, run_at > now(), lease_until IS NOT NULL, claim_token IS NOT NULL FROM jobs WHERE tenant_id = $1 AND id = $2`, internalTenant, id).
				Scan(&s.status, &s.attempts, &s.backoff, &s.leased, &s.tokened)
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	return c, jobs[0], read
}

// A handler is never started with no real time left in its run lease, nor once
// shutdown has begun; either way the one outcome rule decides (round 26).
func TestHandlerNotStartedWithoutBudget(t *testing.T) {
	for _, owner := range storetest.Owners() {
		for _, tc := range []struct {
			name         string
			shutdown     bool
			leaseLeft    time.Duration // handler budget left after the reservations
			wantAttempts int32
			wantBackoff  bool
		}{
			{"no budget counts", false, 200 * time.Millisecond, 1, true},
			{"shutdown releases", true, time.Hour, 0, false},
		} {
			t.Run(string(owner)+"/"+tc.name, func(t *testing.T) {
				c, j, read := startedJob(t, owner)
				// A lease that leaves only leaseLeft between now and the handler's end.
				lease := time.Now().Add(rollbackTimeout + fallbackWindow + finishWindow + tc.leaseLeft)
				rctx, cancel := context.WithCancel(context.Background())
				if tc.shutdown {
					cancel()
				}
				defer cancel()
				ran := false
				herr, err := c.run(rctx, j, func(context.Context, pgx.Tx, Job) error { ran = true; return nil }, c.cfg.Logger, lease)
				if herr != nil || err != nil {
					t.Fatalf("run: herr=%v err=%v", herr, err)
				}
				if ran {
					t.Fatal("handler ran")
				}
				want := jobState{status: "queued", attempts: tc.wantAttempts, backoff: tc.wantBackoff}
				if s := read(); s != want {
					t.Fatalf("job: %+v, want %+v", s, want)
				}
			})
		}
	}
}

// A snooze whose outcome falls to the fresh-transaction fallback is requeued
// after its delay, uncounted — not recorded as a failure (T4 round 2), and not
// released to run again at once (T4 round 3).
func TestSnoozeFallbackRequeuesUncounted(t *testing.T) {
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			c, j, read := startedJob(t, owner)
			c.settle(context.Background(), j, c.cfg.Logger, Snooze(time.Minute), time.Now().Add(time.Minute))
			if s, want := read(), (jobState{status: "queued", backoff: true}); s != want {
				t.Fatalf("job: %+v, want %+v (requeued after the delay, attempt refunded)", s, want)
			}
		})
	}
}
