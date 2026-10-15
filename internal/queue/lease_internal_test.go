package queue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// TestRunHoldFormula pins every term of the run lease (round 23: the DB-level
// test tolerates timing jitter, so 1s terms need an exact check here).
func TestRunHoldFormula(t *testing.T) {
	c := &Consumer{cfg: Config{Worker: "w", Timeout: time.Minute, Lease: time.Second}.withDefaults()}
	want := lockTimeout + acquireTimeout + (lockTimeout + time.Minute + time.Second + bookkeepingTimeout) +
		rollbackTimeout + bookkeepingTimeout + leaseSafetyMargin
	if got := c.runHold(); got != want || got != 142*time.Second {
		t.Fatalf("runHold = %s, want %s (142s)", got, want)
	}
}

// Past the run lease, settle must not touch the database at all (a reclaim may
// already own the job). A nil pool proves it: any query would panic.
func TestSettleSkipsPastLease(t *testing.T) {
	c := &Consumer{cfg: Config{Worker: "w"}.withDefaults()}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c.settle(context.Background(), Job{ID: 1}, log, errors.New("boom"), time.Now().Add(-time.Second))
}
