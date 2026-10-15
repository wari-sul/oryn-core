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

	"github.com/wari-sul/orhis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/storetest"
)

// A handler is never started with no real time left in its run lease, nor once
// shutdown has begun; either way the one outcome rule decides (round 26).
func TestHandlerNotStartedWithoutBudget(t *testing.T) {
	tenant := uuid.MustParse("a0000000-0000-4000-8000-000000000001")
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
				ctx := context.Background()
				d := storetest.NewDB(t, owner)
				oc, err := pgx.Connect(ctx, d.OwnerURL)
				if err != nil {
					t.Fatal(err)
				}
				defer oc.Close(ctx)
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
				defer pool.Close()
				var id int64
				if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					if err := store.WithTenant(ctx, tx, tenant); err != nil {
						return err
					}
					id, _, err = Enqueue(ctx, tx, tenant, "budget", json.RawMessage(`{}`), "", time.Time{})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				c, err := NewConsumer(pool, Config{Worker: "w", Timeout: 5 * time.Second, Backoff: func(int32) time.Duration { return time.Hour }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				if err != nil {
					t.Fatal(err)
				}
				jobs, err := c.claim(ctx, "budget")
				if err != nil || len(jobs) != 1 {
					t.Fatalf("claim: %v %v", jobs, err)
				}
				j := jobs[0]
				if _, err := c.start(ctx, j); err != nil {
					t.Fatal(err)
				}
				// A lease that leaves only leaseLeft between now and the handler's end.
				lease := time.Now().Add(rollbackTimeout + fallbackWindow + finishWindow + tc.leaseLeft)
				rctx, cancel := context.WithCancel(ctx)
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
				var status string
				var attempts int32
				var backoff, leased, tokened bool
				if err := pgx.BeginFunc(ctx, oc, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
						return err
					}
					return tx.QueryRow(ctx, `SELECT status, attempts, run_at > now(), lease_until IS NOT NULL, claim_token IS NOT NULL FROM jobs WHERE tenant_id = $1 AND id = $2`, tenant, id).
						Scan(&status, &attempts, &backoff, &leased, &tokened)
				}); err != nil {
					t.Fatal(err)
				}
				if status != "queued" || attempts != tc.wantAttempts || backoff != tc.wantBackoff || leased || tokened {
					t.Fatalf("job: status=%s attempts=%d backoff=%v lease_until set=%v claim_token set=%v, want queued/%d/%v/false/false", status, attempts, backoff, leased, tokened, tc.wantAttempts, tc.wantBackoff)
				}
			})
		}
	}
}
