package orchestrator

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Clock tells the debounce logic what "now" is. Tests inject a deterministic
// implementation; nothing in the debounce logic may read time.Now() directly.
type Clock interface {
	Now() time.Time
}

// RealClock is the production clock.
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }

// DefaultWindow is the production debounce window: short by design, because
// the window counts toward the first-reply budget (CONCEPT §8.7).
const DefaultWindow = 300 * time.Millisecond

// keyPrefix holds every conversation's debounce ZSET.
const keyPrefix = "orphis:debounce:"

// staleCutoff is how long past its deadline an entry may linger before any
// later run prunes it. Entries that passed recently stay: their job's own
// re-run still needs them (ZAddNX must see them so it treats the run as a
// re-run, not a fresh arrival).
const staleCutoff = 5 * time.Minute

// Decision is what Gate decided for the calling job.
type Decision int

const (
	// Proceed: no newer message's deadline is outstanding and the job's own
	// window has passed — run the turn for the batch this job closes.
	Proceed Decision = iota
	// Wait: newer input exists (or the job's window is still open) — snooze
	// Ahead for this long.
	Wait
)

// Debouncer is the Redis ZSET debounce timer.
//
// Key: orphis:debounce:<conversation_id> (the id as a plain string, not a
// binary object). While a conversation does not exist yet (its first message's
// creation rolls back with every snooze), the handler keys the batch on the
// customer identity instead — see HandleMessageIn. Member: the job id as a
// string — stable across re-runs.
// Score: unix ms of the job's deadline (its first registration time + the
// window). Gate runs for every message.in job of a conversation; because the
// handler holds the conversation's advisory lock while it gates, one
// conversation's decisions still happen in queue order, one at a time:
//
//   - A job's first registration (ZADD NX adds it) waits out its whole window:
//     a turn's reply clock starts at the batch's last message (CONCEPT §8.7).
//   - A re-run after a snooze waits while any member has a *later* deadline
//     than its own — more input for this conversation is still expected, and
//     the batch must turn at the newest message's deadline — and proceeds
//     once it has the highest deadline in the window, or after its own window
//     passed (score <= now).
//   - The job that proceeds removes its own member and prunes long-dead ones:
//     the whole batch turns once, later re-runs of the absorbed jobs find
//     their window passed and complete without a turn.
type Debouncer struct {
	RDB    redis.UniversalClient
	Window time.Duration
	Clock  Clock
}

// NewDebouncer returns a debouncer; a zero window takes DefaultWindow and a
// nil clock RealClock.
func NewDebouncer(rdb redis.UniversalClient, window time.Duration, clock Clock) *Debouncer {
	if window <= 0 {
		window = DefaultWindow
	}
	if clock == nil {
		clock = RealClock{}
	}
	return &Debouncer{RDB: rdb, Window: window, Clock: clock}
}

// Gate decides whether job now runs this conversation's turn or waits.
func (d *Debouncer) Gate(ctx context.Context, conversationID string, jobID int64) (Decision, time.Duration, error) {
	member := strconv.FormatInt(jobID, 10)
	key := keyPrefix + conversationID
	now := d.Clock.Now()
	nowMs := float64(now.UnixMilli())
	deadlineMs := float64(now.Add(d.Window).UnixMilli())

	pipe := d.RDB.TxPipeline()
	pipe.ZAddNX(ctx, key, redis.Z{Score: deadlineMs, Member: member})
	mine := pipe.ZScore(ctx, key, member)
	top := pipe.ZRangeWithScores(ctx, key, -1, -1)
	if _, err := pipe.Exec(ctx); err != nil {
		return Proceed, 0, err
	}

	my, zerr := mine.Result()
	if errors.Is(zerr, redis.Nil) {
		// Cannot happen: the registration above guarantees the member exists.
		return Proceed, 0, nil
	}
	if zerr != nil {
		return Proceed, 0, zerr
	}
	myMs := my
	// A member whose deadline is later than mine (a later-arriving message)
	// keeps the batch open; wait until it passes. Equal scores in the same
	// millisecond belong to the same batch.
	if len(top.Val()) > 0 {
		z := top.Val()[0]
		if z.Member != member && z.Score > myMs {
			return Wait, d.remaining(z.Score, nowMs), nil
		}
	}
	if myMs > nowMs {
		// The window has not fully passed — fresh registrations always, and
		// re-runs whose own deadline is still ahead. Waiting keeps the reply
		// clock anchored at the batch's last message.
		return Wait, d.remaining(myMs, nowMs), nil
	}
	// Window passed, nothing newer: this job closes its batch.
	if err := d.release(ctx, key, member, now); err != nil {
		return Proceed, 0, err
	}
	return Proceed, 0, nil
}

// remaining is the wait until deadline (ms), as a Snooze-safe duration.
func (d *Debouncer) remaining(deadline, nowMs float64) time.Duration {
	remaining := time.Duration((deadline - nowMs) * float64(time.Millisecond))
	if remaining < time.Millisecond {
		remaining = time.Millisecond // queue.Snooze's floor
	}
	return remaining
}

// release removes the job's member and any entries whose deadline passed more
// than staleCutoff ago; entries that expired recently stay so their own re-run
// can still find them.
func (d *Debouncer) release(ctx context.Context, key, member string, now time.Time) error {
	cutoff := strconv.FormatInt(now.Add(-staleCutoff).UnixMilli(), 10)
	pipe := d.RDB.TxPipeline()
	pipe.ZRem(ctx, key, member)
	pipe.ZRemRangeByScore(ctx, key, "-inf", "("+cutoff)
	_, err := pipe.Exec(ctx)
	return err
}
