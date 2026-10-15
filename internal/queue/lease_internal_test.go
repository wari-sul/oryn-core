package queue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// TestRunHoldFormula pins the run lease for known configurations as literals
// (round 23/24: a copy of the production formula would catch nothing).
func TestRunHoldFormula(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want time.Duration
	}{
		// start 30 + acquire 5 + lock 5 + Timeout 60 + Lease 1 + finish 30 + rollback 5 + fallback 30 + margin 1
		{Config{Worker: "w", Timeout: time.Minute, Lease: time.Second}, 167 * time.Second},
		// defaults: Timeout 5m, Lease 30s
		{Config{Worker: "w"}, 436 * time.Second},
	} {
		c := &Consumer{cfg: tc.cfg.withDefaults()}
		if got := c.runHold(); got != tc.want {
			t.Errorf("runHold(%+v) = %s, want %s", tc.cfg, got, tc.want)
		}
	}
}

// Past the run lease, settle must not touch the database at all (a reclaim may
// already own the job). A nil pool proves it: any query would panic.
func TestSettleSkipsPastLease(t *testing.T) {
	c := &Consumer{cfg: Config{Worker: "w"}.withDefaults()}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c.settle(context.Background(), Job{ID: 1}, log, errors.New("boom"), time.Now().Add(-time.Second))
}
