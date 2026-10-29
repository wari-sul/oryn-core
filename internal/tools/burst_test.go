package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// TestBurstExactlyTwenty is CP2 (§9): seed stock 20 for one variant, fire 100
// PARALLEL order_commit calls (distinct conversations — every commit in its
// own transaction), and prove the §8.2 CONCEPT invariant: exactly 20 win (FCFS,
// first commit wins), 80 get the TYPED sold-out (no hard errors), the final
// stock is 0, exactly 20 orders, exactly 20 'sell' movements, and each
// committed transaction carries its follow-up job.
func TestBurstExactlyTwenty(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// 100 conversations (one per customer) — one bulk tx.
		convs := make([]uuid.UUID, 100)
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			stateJSON, _ := json.Marshal(snapshotJSON("1850.00", "1290.00"))
			for i := range convs {
				var custID uuid.UUID
				if err := tx.QueryRow(e.ctx, `
					INSERT INTO customers (tenant_id, channel_account_id, external_id)
					VALUES ($1, $2, $3) RETURNING id`,
					tenantA, chanA, fmt.Sprintf("burst-%03d-%s", i, uuid.NewString())).Scan(&custID); err != nil {
					return err
				}
				if err := tx.QueryRow(e.ctx, `
					INSERT INTO conversations (tenant_id, customer_id, state_name, state, last_msg_at)
					VALUES ($1, $2, 'product_lookup', $3, now()) RETURNING id`,
					tenantA, custID, stateJSON).Scan(&convs[i]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed burst conversations: %v", err)
		}

		// Deterministic starting stock of exactly 20.
		tx := scopedTx(t, e, tenantA)
		if _, err := tx.Exec(e.ctx,
			`UPDATE stock_levels SET qty = 20 WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}

		reg := tools.NewRegistry()
		type outcome struct {
			ok, soldOut, hardErr bool
			result               string
			err                  error
			ms                   time.Duration
		}
		outcomes := make([]outcome, len(convs))
		var wg sync.WaitGroup
		for i, conv := range convs {
			wg.Add(1)
			go func(i int, conv uuid.UUID) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
				defer cancel()
				tx, err := e.pool.Begin(ctx)
				if err != nil {
					outcomes[i] = outcome{hardErr: true, err: err}
					return
				}
				defer tx.Rollback(context.Background())
				if err := store.WithTenant(ctx, tx, tenantA); err != nil {
					outcomes[i] = outcome{hardErr: true, err: err}
					return
				}
				start := time.Now()
				result, err := reg.Execute(ctx, tx, tenantA, conv, tools.ToolOrderCommit,
					json.RawMessage(orderArgs(conv, varMM, 1)))
				ms := time.Since(start)
				if err != nil {
					tx.Rollback(context.Background())
					outcomes[i] = outcome{
						soldOut: errors.Is(err, tools.ErrSoldOut), hardErr: !errors.Is(err, tools.ErrSoldOut),
						result: result, err: err, ms: ms,
					}
					return
				}
				if err := tx.Commit(ctx); err != nil {
					outcomes[i] = outcome{hardErr: true, err: err, ms: ms}
					return
				}
				outcomes[i] = outcome{ok: true, result: result, ms: ms}
			}(i, conv)
		}
		wg.Wait()

		var ok, soldOut, hardErr int
		var errorsText []string
		for i, oc := range outcomes {
			switch {
			case oc.ok:
				ok++
			case oc.soldOut:
				soldOut++
				if oc.result != `{"ok":false,"reason":"sold_out"}` {
					errorsText = append(errorsText, fmt.Sprintf("conv %d result %q (err %v)", i, oc.result, oc.err))
					hardErr++
				}
			default:
				hardErr++
				errorsText = append(errorsText, fmt.Sprintf("conv %d: %v", i, oc.err))
			}
		}
		if hardErr != 0 {
			t.Fatalf("hard errors: %v", errorsText)
		}
		if ok != 20 || soldOut != 80 {
			t.Fatalf("outcomes: %d ok / %d sold-out, want exactly 20 / 80", ok, soldOut)
		}

		// Every successful commit carries a follow-up job
		// (dedupe "order:<conversation_id>:followup"); commits did not add one.
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM jobs WHERE kind = 'order.followup'`); n != 20 {
			t.Errorf("order.followup jobs = %d, want 20", n)
		}

		// Final stock: exactly 0, and the ledger agrees (20 'sell' movements).
		if qty := scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); qty != 0 {
			t.Errorf("final stock = %d, want 0", qty)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`, tenantA, varMM); n != 20 {
			t.Errorf("'sell' movements = %d, want 20", n)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 20 {
			t.Errorf("orders = %d, want 20", n)
		}

		// Latency: every commit is one micro-transaction; log p50/p99 and
		// gate the p99 under 1 s (CP2).
		ms := make([]float64, 0, len(outcomes))
		for _, oc := range outcomes {
			if oc.ok || oc.soldOut {
				ms = append(ms, float64(oc.ms.Milliseconds()))
			}
		}
		sort.Float64s(ms)
		p50 := ms[len(ms)/2]
		p99 := ms[(len(ms)*99)/100]
		t.Logf("burst: 100 commits — p50=%.0fms p99=%.0fms max=%.0fms (dev container)", p50, p99, ms[len(ms)-1])
		if p99 > 1000 {
			t.Errorf("p99 commit latency %.0fms exceeds the 1s gate", p99)
		}

		// Every winner has its own order_no — all distinct.
		if n := scalar[int64](t, e, tenantA,
			`SELECT count(DISTINCT order_no) FROM orders WHERE tenant_id = $1`, tenantA); n != 20 {
			t.Errorf("distinct order_no values = %d, want 20", n)
		}
	})
}
