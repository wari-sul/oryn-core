package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// Job is a claimed job, handed to a Handler.
type Job struct {
	ID       int64
	TenantID uuid.UUID
	Kind     string
	Payload  json.RawMessage
	Attempts int32 // counted claims including this one (refunded on shutdown)
	token    uuid.UUID
}

// Handler processes one job inside tx — a savepoint of a transaction that is
// scoped to the job's tenant (WithTenant) and holds the job's row lock.
// Everything it writes through tx commits together with the job's completion, or
// not at all: a returned error rolls the savepoint back and the failure is
// recorded in the same transaction. Handlers must not commit or roll
// back tx themselves, and must return when ctx is done (shutdown or timeout).
type Handler func(ctx context.Context, tx pgx.Tx, job Job) error

// Snooze returns an error a Handler can return to run its job again after d
// (clamped to [1ms, 1h]) instead of failing: the handler's writes are rolled
// back and the job is requeued with the attempt refunded. A snooze never counts
// toward MaxAttempts, so the handler must only snooze for a wait that ends (such
// as a rate-limit slot it has reserved) — a condition that may never clear is a
// failure. If the outcome cannot be written in the run transaction, the
// fallback writes the same snooze (requeued after d, attempt refunded) in a
// fresh transaction; during shutdown the job is released instead.
func Snooze(d time.Duration) error { return &snoozeError{d: min(max(d, time.Millisecond), time.Hour)} }

type snoozeError struct{ d time.Duration }

func (e *snoozeError) Error() string { return fmt.Sprintf("queue: snoozed for %s", e.d) }

// Permanent wraps err to tell the consumer that retrying cannot help (a channel
// rejected the message for good, say): a Handler that returns it (directly or
// wrapped with %w) dead-letters the job on this attempt instead of burning its
// remaining retries. The handler's writes are rolled back like for any error,
// and the original error stays reachable with errors.Is / errors.As. Permanent(nil)
// is nil. During shutdown the job is released and retried like any other
// failure: errors seen while stopping are not trusted (see finish).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err is, or wraps, a Permanent error.
func IsPermanent(err error) bool {
	_, ok := errors.AsType[*permanentError](err)
	return ok
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return "queue: permanent failure: " + e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// ErrLeaseLost means the claim was superseded (it stalled past its lease before
// its handler started); nothing was run or committed under it.
var ErrLeaseLost = errors.New("queue: lease lost")

// Enqueue inserts a job for tenantID in tx, which must be a WithTenant
// transaction for that same tenant (RLS rejects any other): the job is committed
// (or not) together with the caller's business write. A non-empty dedupeKey this tenant already used is not inserted
// again (inserted=false). A zero runAt means now.
func Enqueue(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, kind string, payload json.RawMessage, dedupeKey string, runAt time.Time) (id int64, inserted bool, err error) {
	if kind == "" {
		return 0, false, errors.New("queue: empty kind")
	}
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	id, err = db.New(tx).EnqueueJob(ctx, db.EnqueueJobParams{
		TenantID:  tenantID,
		Kind:      kind,
		Payload:   payload,
		DedupeKey: pgtype.Text{String: dedupeKey, Valid: dedupeKey != ""},
		RunAt:     pgtype.Timestamptz{Time: runAt, Valid: !runAt.IsZero()},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("queue: enqueue %s: %w", kind, err)
	}
	return id, true, nil
}

// Config tunes a Consumer. Zero values take the defaults below.
type Config struct {
	Worker string // identifies the consumer in locked_by (required)
	// BatchSize is jobs claimed per round trip; default 1. Claimed jobs run one
	// after another and stay leased (heartbeated) until their turn, so a slow
	// handler delays the rest of its batch — use larger batches only for fast,
	// bounded handlers.
	BatchSize int
	Lease     time.Duration // claim validity before its handler starts; default 30s, minimum MinLease
	Poll      time.Duration // idle wait between empty claims; default 200ms
	// Timeout bounds one handler run; default 5m. A handler that honours its
	// context and runs out of time fails like any other (it counts toward
	// MaxAttempts, so a job whose handler keeps timing out is dead-lettered). A
	// handler that ignores its context is abandoned by a watchdog so the consumer
	// moves on; it keeps its job locked until it returns (see Consumer.Abandoned)
	// — handlers must honour ctx.
	Timeout time.Duration
	// MaxAttempts before dead-lettering; default 5. It is decided by whichever
	// consumer handles the failure, so every consumer of a kind must use the same value.
	MaxAttempts int32
	// Backoff is the delay before retry after the given failed attempt (1-based);
	// default 1s·2^(attempt-1), capped at 5m.
	Backoff func(attempt int32) time.Duration
	Logger  *slog.Logger
}

func (c Config) withDefaults() Config {
	if c.BatchSize <= 0 {
		c.BatchSize = 1
	}
	if c.Lease <= 0 {
		c.Lease = 30 * time.Second
	}
	if c.Poll <= 0 {
		c.Poll = 200 * time.Millisecond
	}
	if c.Timeout <= 0 {
		c.Timeout = 5 * time.Minute
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.Backoff == nil {
		c.Backoff = func(attempt int32) time.Duration {
			d := time.Second << max(0, min(attempt-1, 9))
			return min(d, 5*time.Minute)
		}
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	return c
}

// MinLease leaves each heartbeat (every Lease/3) a usable time budget.
const MinLease = 300 * time.Millisecond

// MaxBatchSize is orphis_claim_jobs' per-call cap.
const MaxBatchSize = 1000

// MaxTimeout bounds Config.Timeout+Lease (sanity bound).
const MaxTimeout = 24 * time.Hour

// claimTimeout bounds a claim, which runs without the caller's cancellation so
// that a claim the server committed is normally read back (and then processed or
// released) instead of orphaned until its lease expires. Short, so shutdown is
// not held up for long.
const claimTimeout = 3 * time.Second

// Consumer claims and processes jobs. It needs an app pool (store.NewPool). One
// Consumer may run Consume on several goroutines.
//
// Exactly-once rests on two mechanisms. A running handler's transaction holds
// the job's row lock while its session lives, so no claim can take a job whose
// handler is running — even past its lease (a crashed consumer's lock dies with
// its connection; see callWithWatchdog for a handler cut off mid-query). And
// every statement on a claimed job presents the claim's token, so a superseded
// claim can never act on the job. Size the pool for the concurrent handlers plus
// heartbeat headroom for claimed-but-unstarted jobs.
type Consumer struct {
	pool                *pgxpool.Pool
	cfg                 Config
	abandoned           atomic.Int64  // handler ignored its deadline (a bug)
	abandonedAtShutdown atomic.Int64  // handler slower than the shutdown grace
	strays              strayCount    // abandoned handlers still running
	bookkeeping         chan struct{} // caps concurrent heartbeat/release transactions
}

// AbandonedAtShutdown counts handlers that had not returned within the shutdown
// grace; not a bug by itself (see Wait).
func (c *Consumer) AbandonedAtShutdown() int64 { return c.abandonedAtShutdown.Load() }

// Wait blocks until every abandoned handler has returned and recorded its outcome
// itself, or ctx is done. Call it after Consume returns, before closing the pool
// or exiting, with the shutdown time you can afford: a slow-but-cooperative
// handler then finishes properly (its work kept, or the job released under the
// one rule) instead of leaving its job held until the run lease expires.
func (c *Consumer) Wait(ctx context.Context) error {
	return c.strays.wait(ctx)
}

// strayCount tracks abandoned handlers that are still running. Unlike a
// sync.WaitGroup, increments may race with waits (Consume can run on several
// goroutines while another calls Wait), and a timed-out wait leaves nothing
// behind.
type strayCount struct {
	mu      sync.Mutex
	n       int
	waiters []chan struct{}
}

func (s *strayCount) add() {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
}

func (s *strayCount) done() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n--
	if s.n == 0 {
		for _, w := range s.waiters {
			close(w)
		}
		s.waiters = nil
	}
}

func (s *strayCount) wait(ctx context.Context) error {
	s.mu.Lock()
	if s.n == 0 {
		s.mu.Unlock()
		return nil
	}
	w := make(chan struct{})
	s.waiters = append(s.waiters, w)
	s.mu.Unlock()
	select {
	case <-w:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		if s.n == 0 { // the last stray finished as the deadline hit
			s.mu.Unlock()
			return nil
		}
		for i, x := range s.waiters {
			if x == w {
				s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
		return ctx.Err()
	}
}

// Abandoned counts runs abandoned because their handler ignored its deadline.
// Each keeps its job row-locked while its session lives (so it is not claimed
// again meanwhile) and one pool connection checked out until its handler returns
// and records the outcome itself; a handler that never returns holds both
// indefinitely. A non-zero value is a bug in a handler,
// worth alerting on.
func (c *Consumer) Abandoned() int64 { return c.abandoned.Load() }

// NewConsumer returns a consumer for pool.
func NewConsumer(pool *pgxpool.Pool, cfg Config) (*Consumer, error) {
	if cfg.Worker == "" {
		return nil, errors.New("queue: Config.Worker is required")
	}
	cfg = cfg.withDefaults()
	if cfg.Lease < MinLease {
		return nil, fmt.Errorf("queue: Config.Lease %s is below MinLease %s", cfg.Lease, MinLease)
	}
	if cfg.BatchSize > MaxBatchSize {
		return nil, fmt.Errorf("queue: Config.BatchSize %d exceeds MaxBatchSize %d (the claim's cap)", cfg.BatchSize, MaxBatchSize)
	}
	// Sanity bound: a run lease of more than a day is a configuration error.
	if cfg.Timeout+cfg.Lease > MaxTimeout {
		return nil, fmt.Errorf("queue: Config.Timeout+Lease %s exceeds MaxTimeout %s", cfg.Timeout+cfg.Lease, MaxTimeout)
	}
	// A running handler holds one connection; heartbeats for the rest of its
	// batch need another.
	if pool.Config().MaxConns < 2 {
		return nil, fmt.Errorf("queue: pool MaxConns %d leaves no connection for heartbeats (need >= 2)", pool.Config().MaxConns)
	}
	return &Consumer{pool: pool, cfg: cfg, bookkeeping: make(chan struct{}, max(1, int(pool.Config().MaxConns)/2))}, nil
}

// Consume processes jobs of kind until ctx is cancelled, then returns nil.
// Handler failures are retried/dead-lettered and logged, never returned. A
// handler still running after the shutdown grace may outlive Consume: call Wait
// before closing the pool or exiting.
func (c *Consumer) Consume(ctx context.Context, kind string, h Handler) error {
	failures := 0
	for {
		n, err := c.RunOnce(ctx, kind, h)
		if ctx.Err() != nil {
			return nil
		}
		wait := time.Duration(0)
		switch {
		case err != nil:
			// Claims keep failing (DB down, bad migration): back off, don't spin.
			failures++
			wait = min(c.cfg.Poll<<min(failures, 8), max(maxClaimBackoff, c.cfg.Poll))
			c.cfg.Logger.Error("queue: claim failed", "kind", kind, "worker", c.cfg.Worker, "err", err, "retry_in", wait)
		case n == 0:
			failures = 0
			wait = c.cfg.Poll
		default:
			failures = 0
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
	}
}

// maxClaimBackoff caps the wait between failing claims.
const maxClaimBackoff = 30 * time.Second

// RunOnce claims one batch of due jobs of kind and processes them in order. It
// returns how many jobs were claimed.
func (c *Consumer) RunOnce(ctx context.Context, kind string, h Handler) (int, error) {
	if ctx.Err() != nil {
		return 0, nil
	}
	jobs, err := c.claim(ctx, kind)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	hb := c.heartbeat(jobs) // a no-op for a single-job batch (the default)
	defer hb.stop()
	for i, j := range jobs {
		if ctx.Err() != nil {
			// Shutting down: hand back the jobs not started yet, refunding the
			// claim's attempt.
			c.release(hb.take(jobs[i:]), time.Time{})
			break
		}
		// From here the run lease and the handler's row lock protect the job; it
		// no longer needs heartbeats. (A job lost to a reclaim meanwhile fails the
		// token-fenced start and is skipped.)
		hb.take([]Job{j})
		c.process(ctx, j, h)
	}
	return len(jobs), nil
}

// claim calls the SECURITY DEFINER function — the only cross-tenant read.
func (c *Consumer) claim(ctx context.Context, kind string) ([]Job, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimTimeout)
	defer cancel()
	rows, err := c.pool.Query(ctx, `SELECT job_id, job_tenant_id, job_attempts, job_claim_token FROM orphis_claim_jobs($1, $2, $3, $4)`,
		kind, c.cfg.Worker, c.cfg.BatchSize, interval(c.cfg.Lease))
	if err != nil {
		return nil, fmt.Errorf("queue: claim: %w", err)
	}
	jobs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) {
		j := Job{Kind: kind}
		return j, r.Scan(&j.ID, &j.TenantID, &j.Attempts, &j.token)
	})
	if err != nil {
		return nil, fmt.Errorf("queue: claim: %w", err)
	}
	return jobs, nil
}

// process runs one claimed job. The job is first marked live for the whole run
// (lease covers the handler timeout); then the handler runs inside a savepoint of
// a row-locked, tenant-scoped transaction, and its outcome — completion, failure
// or release — is written in that same transaction. If that transaction cannot
// write it (e.g. its connection broke when the handler's context was cancelled
// mid-query), the outcome is written in a fresh transaction instead: still safe,
// because the run lease keeps the job unclaimable and every statement is fenced
// by the claim token.
func (c *Consumer) process(ctx context.Context, j Job, h Handler) {
	log := c.cfg.Logger.With("job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "attempt", j.Attempts, "worker", c.cfg.Worker)
	if j.Attempts > c.cfg.MaxAttempts {
		// Reclaimed after crashing its consumers too often: dead-letter unrun
		// (through the one rule: released instead if we are shutting down).
		c.settle(ctx, j, log, errors.New("attempts exhausted by crashed consumers"), time.Time{})
		return
	}
	deadline, err := c.start(ctx, j)
	if err != nil {
		if errors.Is(err, ErrLeaseLost) {
			log.Warn("queue: claim superseded before the handler ran")
			return
		}
		c.settle(ctx, j, log, fmt.Errorf("start: %w", err), time.Time{})
		return
	}
	if ctx.Err() != nil {
		// Shutdown arrived after start: release under the short bookkeeping
		// bound rather than going through run's setup, which is bounded only by
		// the run lease. (run checks again just before the handler, for a
		// shutdown that lands during its setup.)
		c.release([]Job{j}, deadline)
		return
	}
	herr, err := c.run(ctx, j, h, log, deadline)
	switch {
	case err == nil:
		return
	case errors.Is(err, errAbandoned):
		// The handler did not return in time. Its transaction keeps the job's row
		// lock until it does, so no claim can take the job meanwhile; then its
		// goroutine records the outcome itself (see run).
		return
	case errors.Is(err, ErrLeaseLost):
		log.Warn("queue: claim superseded; nothing was committed under it")
		return
	}
	log.Warn("queue: recording the outcome in a fresh transaction", "err", err)
	cause := err
	if herr != nil {
		cause = herr
	}
	c.settle(ctx, j, log, cause, deadline)
}

// settle records the outcome of a run whose own transaction could not, in a
// fresh token-fenced transaction. One rule, no guessing from error types: during
// shutdown the job is released and the attempt refunded; otherwise it is a
// counted failure with backoff — so a persistent error (before, in or after the
// handler) is backed off and eventually dead-lettered, never retried in a loop.
// The one explicit exception is a handler's Snooze, requeued after its delay
// uncounted.
func (c *Consumer) settle(ctx context.Context, j Job, log *slog.Logger, cause error, deadline time.Time) {
	if !deadline.IsZero() && time.Until(deadline) <= 0 {
		// Past the run lease another consumer may already hold the job: don't race
		// it. The token fence would discard the write anyway; say so plainly.
		log.Warn("queue: run lease expired before the outcome could be recorded; leaving the job to be reclaimed", "cause", cause)
		return
	}
	if releaseOnFailure(ctx) {
		c.release([]Job{j}, deadline)
		return
	}
	if s, ok := errors.AsType[*snoozeError](cause); ok {
		// A snooze is a wait, not a failure: requeue it after its delay, uncounted.
		// Not a plain release — that makes the job due at once, so a run
		// transaction that keeps failing would spin it with no delay at all.
		c.snooze(j, log, s.d, deadline)
		return
	}
	c.fail(ctx, j, log, cause, deadline)
}

// snooze writes a handler's Snooze in a fresh token-fenced transaction (the
// fallback for a run transaction that could not record it).
func (c *Consumer) snooze(j Job, log *slog.Logger, d time.Duration, deadline time.Time) {
	ctx, cancel := boundedCtx(context.Background(), bookkeepingTimeout, deadline)
	defer cancel()
	err := c.tenantTx(ctx, j.TenantID, func(q *db.Queries) error {
		return snoozeIn(ctx, q, j, d)
	})
	if err != nil {
		log.Warn("queue: could not record snooze; claim will expire", "err", err)
	}
}

// releaseOnFailure is the one outcome rule for a run that did not succeed: during
// shutdown (the consumer's ctx is done) the job is released and the attempt
// refunded; otherwise it is a counted failure with backoff. Used by both the
// in-transaction path (finish) and the fresh-transaction fallback (settle).
func releaseOnFailure(consumerCtx context.Context) bool { return consumerCtx.Err() != nil }

// start commits the job's run lease, fenced by the claim token. It covers
// everything until the outcome is written — the row-lock wait, the handler
// timeout and the bookkeeping — so the job cannot be reclaimed while a fallback
// may still need to record that outcome.
func (c *Consumer) start(ctx context.Context, j Job) (deadline time.Time, err error) {
	// The connection is acquired (under its own bound) before t0, so a pool wait
	// never eats into the lease: the lease is set from the server's now() at
	// BEGIN, which comes after t0 — t0+hold (on our monotonic clock) never runs
	// past the real lease.
	actx, acancel := boundedCtx(ctx, acquireTimeout, time.Time{})
	conn, err := c.pool.Acquire(actx)
	acancel()
	if err != nil {
		return time.Time{}, fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()
	t0 := time.Now()
	hold := c.runHold()
	sctx, scancel := boundedCtx(ctx, startWindow, time.Time{}) // the window runHold budgets
	defer scancel()
	var n int64
	err = pgx.BeginFunc(sctx, conn, func(tx pgx.Tx) error {
		if err := c.scope(sctx, tx, j.TenantID); err != nil {
			return err
		}
		var err error
		n, err = db.New(tx).StartClaimedJob(sctx, db.StartClaimedJobParams{
			Hold: interval(hold), TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j),
		})
		return err
	})
	if err == nil && n != 1 {
		return time.Time{}, ErrLeaseLost
	}
	return t0.Add(hold - leaseSafetyMargin), err
}

// minHandlerBudget is the least time (capped at Timeout) a handler must have
// left in its run lease to be started at all.
const minHandlerBudget = time.Second

// leaseSafetyMargin keeps every step of a run strictly inside its lease
// (clock drift, scheduling jitter).
const leaseSafetyMargin = time.Second

// runHold is the run lease taken at start (see start).
func (c *Consumer) runHold() time.Duration {
	// The size of the run lease, counted from start's t0 (just before its BEGIN).
	// Correctness does not depend on this sum: every step derives its deadline
	// from the lease (see start, run), so none can outlive it. The windows are
	// named once and used on both sides, so the normal path always fits.
	return startWindow + acquireTimeout +
		lockTimeout + c.cfg.Timeout + c.cfg.Lease + finishWindow +
		rollbackTimeout + fallbackWindow + leaseSafetyMargin
}

// The run lease's tail windows, shared by runHold (which adds them) and run
// (which reserves them).
const (
	startWindow    = 30 * time.Second // start's transaction after t0
	finishWindow   = 30 * time.Second // writing the outcome in the run transaction
	fallbackWindow = 30 * time.Second // the fresh-transaction fallback after it
)

// boundedCtx detaches ctx from cancellation and bounds it by d from now and,
// when set, by deadline (a run lease). Steps whose only bound is the lease use
// WithDeadline directly; rollbacks are bounded by rollbackTimeout alone (see
// closeTx).
func boundedCtx(ctx context.Context, d time.Duration, deadline time.Time) (context.Context, context.CancelFunc) {
	limit := time.Now().Add(d)
	if !deadline.IsZero() && deadline.Before(limit) {
		limit = deadline
	}
	return context.WithDeadline(context.WithoutCancel(ctx), limit)
}

// rollbackTimeout bounds a rollback on a fresh context; for an on-time run the
// run lease reserves it after the run transaction's deadline (an abandoned run's
// late rollback may fall past the lease — it only discards).
const rollbackTimeout = 5 * time.Second

// acquireTimeout bounds the wait for the run's pool connection; it is part of
// the run lease, so a slow acquire can never let the lease lapse mid-run.
const acquireTimeout = 5 * time.Second

// scope prepares a job transaction: tenant scope, and a bound on the queue's own
// row-lock waits (lockTimeout) so a contended row can never stall the consumer.
func (c *Consumer) scope(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
	return store.WithTenantLockTimeout(ctx, tx, tenant, lockTimeout)
}

// tenantTx runs fn in a fresh tenant-scoped bookkeeping transaction on the pool.
func (c *Consumer) tenantTx(ctx context.Context, tenant uuid.UUID, fn func(q *db.Queries) error) error {
	return pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := c.scope(ctx, tx, tenant); err != nil {
			return err
		}
		return fn(db.New(tx))
	})
}

// lockTimeout bounds the queue's own row-lock waits (never the handler's).
const lockTimeout = 5 * time.Second

// bookkeepingTimeout bounds the consumer's own statements (start, failure,
// release), which ignore shutdown so outcomes get recorded, but must not hang it.
const bookkeepingTimeout = 30 * time.Second

// errAbandoned: the handler ignored its deadline and the run was abandoned.
var errAbandoned = errors.New("queue: handler ignored its deadline; run abandoned")

// run returns the handler's error (nil if it succeeded or never ran) and, if the
// outcome could not be written in the run transaction, why.
func (c *Consumer) run(ctx context.Context, j Job, h Handler, log *slog.Logger, lease time.Time) (herr, err error) {
	// Every step's deadline derives from the run lease: the run transaction must
	// end early enough to leave a rollback and the fallback inside the lease.
	runEnd := lease.Add(-(rollbackTimeout + fallbackWindow))
	actx, cancelAcquire := boundedCtx(ctx, acquireTimeout, runEnd)
	conn, err := c.pool.Acquire(actx)
	cancelAcquire()
	if err != nil {
		return nil, fmt.Errorf("acquire: %w", err)
	}
	// Bookkeeping ignores shutdown (only the handler sees cancellation) but is
	// bounded by the lease.
	fin, cancelFin := context.WithDeadline(context.WithoutCancel(ctx), runEnd)
	defer cancelFin()
	// fin deliberately ignores shutdown (round 30): cutting it could abort a
	// successful handler's commit, and the fallback would then release the job
	// to run again. A slow setup or outcome write can therefore hold Consume's
	// return up to the run lease (see the T3 card, Shutdown).
	tx, err := conn.Begin(fin)
	if err != nil {
		conn.Release()
		return nil, err
	}
	// closeTx rolls back (a no-op after a commit) and returns the connection.
	// Fresh context, not lease-bounded: fin may be spent, a rollback only
	// discards (safe at any time, also on the late path past the lease), and one
	// that cannot be sent makes pgx discard the connection.
	closeTx := func() {
		rctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
		defer cancel()
		tx.Rollback(rctx)
		conn.Release()
	}
	owned := true // false once an abandoned handler goroutine owns the transaction
	defer func() {
		if owned {
			closeTx()
		}
	}()
	// The queue sets no idle-in-transaction timeout on purpose: the row lock
	// must outlive a handler that ignores its deadline, or the job could be
	// claimed and run again while that handler is still executing. A role-level
	// idle_in_transaction_session_timeout set by operations on the pool's login
	// role or the database (far above Timeout; not on orphis_app, reached by SET ROLE)
	// still applies and is the last-resort backstop; see the T3 card.
	if err := c.scope(fin, tx, j.TenantID); err != nil {
		return nil, err
	}
	q := db.New(tx)
	payload, err := q.LoadClaimedJob(fin, db.LoadClaimedJobParams{TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLeaseLost
	}
	// Any other error — including a lock_timeout (55P03: right after our
	// token-fenced start, the holder is not a superseding claim but some other
	// session) — falls to process's fallback: counted with backoff, or released
	// during shutdown, under the one rule.
	if err != nil {
		return nil, err
	}
	j.Payload = payload
	// The queue's lock bound applies to its own statements only, not to the
	// handler's (e.g. order commits contending for a stock row).
	if _, err := tx.Exec(fin, "SET LOCAL lock_timeout TO DEFAULT"); err != nil {
		return nil, err
	}

	sp, err := tx.Begin(fin) // savepoint: the handler's writes, and only them
	if err != nil {
		return nil, err
	}
	// The handler must end early enough to leave the finish window inside the run
	// transaction's deadline; the watchdog gives up at that deadline at the latest.
	handlerEnd := runEnd.Add(-finishWindow)
	// Last check before the handler: don't start it during shutdown (which may
	// have begun during the setup above), nor with no real time left in the
	// lease. Like every other pre-handler problem these go through the one
	// outcome rule (released during shutdown, otherwise a counted failure with
	// backoff), so a job that is persistently slow here cannot loop.
	if err := ctx.Err(); err != nil {
		return nil, c.finish(fin, ctx, tx, sp, q, j, fmt.Errorf("shutdown before the handler ran: %w", err), log)
	}
	if remaining := time.Until(handlerEnd); remaining < min(c.cfg.Timeout, minHandlerBudget) {
		return nil, c.finish(fin, ctx, tx, sp, q, j, fmt.Errorf("run lease left the handler only %s", remaining), log)
	}
	herr, abandoned := c.callWithWatchdog(ctx, sp, j, h, handlerEnd, runEnd, func(herr error) {
		// The abandoned handler returned at last: record its outcome now, in its
		// own still-locked transaction, under the same rules as an on-time run
		// (ctx tells whether the consumer is shutting down by now).
		fctx, cancel := boundedCtx(context.Background(), bookkeepingTimeout, time.Time{}) // not lease-bounded: token-fenced
		defer cancel()
		if err := c.finish(fctx, ctx, tx, sp, q, j, herr, log); err != nil {
			closeTx()
			if errors.Is(err, ErrLeaseLost) { // same as the on-time path
				log.Warn("queue: late outcome of an abandoned run superseded; nothing committed under it")
				return
			}
			cause := herr
			if cause == nil {
				cause = err
			}
			log.Warn("queue: recording the late outcome in a fresh transaction", "err", err)
			// Same rule as an on-time run, without the lease skip: the lease has
			// usually expired by now, and every statement is token-fenced, so a
			// superseded write simply matches nothing.
			c.settle(ctx, j, log, cause, time.Time{})
			return
		}
		closeTx() // after the commit: just returns the connection
	})
	if abandoned {
		owned = false
		return nil, errAbandoned
	}
	return herr, c.finish(fin, ctx, tx, sp, q, j, herr, log)
}

// finish writes the outcome of a handler run in its row-locked transaction and
// commits: completion; during shutdown (consumer ctx done) a release with the
// attempt refunded; otherwise a counted failure with backoff.
func (c *Consumer) finish(fin, consumerCtx context.Context, tx, sp pgx.Tx, q *db.Queries, j Job, herr error, log *slog.Logger) error {
	if herr == nil {
		if err := sp.Commit(fin); err != nil {
			return err
		}
		n, err := q.CompleteJob(fin, db.CompleteJobParams{TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
		if err != nil {
			return err
		}
		if n != 1 { // cannot happen while we hold the row lock; fail safe regardless
			return ErrLeaseLost
		}
		return tx.Commit(fin)
	}
	if err := sp.Rollback(fin); err != nil {
		return err
	}
	if releaseOnFailure(consumerCtx) {
		// Shutting down: the same rule as settle — hand the job back and refund
		// the attempt, whatever the handler returned (errors during shutdown
		// cannot be told apart reliably; a persistent error recurs outside
		// shutdown and is counted there).
		if err := releaseIn(fin, q, j.TenantID, []int64{j.ID}, []uuid.UUID{j.token}); err != nil {
			return err
		}
		return tx.Commit(fin)
	}
	if s, ok := errors.AsType[*snoozeError](herr); ok {
		if err := snoozeIn(fin, q, j, s.d); err != nil {
			return err
		}
		return tx.Commit(fin)
	}
	// Any other error outside shutdown — including the handler Timeout or a
	// statement_timeout — is a failure that counts toward MaxAttempts.
	status, err := c.recordFailure(fin, q, j, herr)
	if err != nil {
		return err
	}
	if err := tx.Commit(fin); err != nil {
		return err
	}
	logFailure(log, status, herr)
	return nil
}

// callWithWatchdog runs the handler with its Timeout (clamped to handlerEnd). A
// handler that ignores its context is abandoned after Timeout+Lease, or at
// giveUp (the run transaction's lease-derived deadline) if that comes first, so
// the consumer moves on, without this
// goroutine touching the transaction again (pgx connections are not safe for
// concurrent use). The handler's goroutine keeps the transaction — and so the
// job's row lock, for as long as the session lives — and calls finishLate with
// its result when it finally returns. (If one of the handler's own queries was
// cut off by its deadline, pgx closed the connection: the lock is gone and only
// the run lease protects the job — a handler that then ignores the error and
// carries on is out of contract.)
func (c *Consumer) callWithWatchdog(ctx context.Context, sp pgx.Tx, j Job, h Handler, handlerEnd, giveUp time.Time, finishLate func(herr error)) (err error, abandoned bool) {
	started := time.Now()
	hctx, cancel := context.WithDeadline(ctx, earliestTime(started.Add(c.cfg.Timeout), handlerEnd))
	var (
		mu       sync.Mutex
		finished bool
		gaveUp   bool
	)
	done := make(chan error, 1)
	strayFinished := make(chan struct{})
	go func() {
		err := callHandler(hctx, sp, j, h)
		cancel()
		mu.Lock()
		if gaveUp {
			mu.Unlock()
			finishLate(err)
			c.strays.done()
			close(strayFinished)
			return
		}
		finished = true
		mu.Unlock()
		done <- err
	}()

	deadline := time.NewTimer(time.Until(earliestTime(started.Add(c.cfg.Timeout+c.cfg.Lease), giveUp)))
	defer deadline.Stop()
	// On shutdown a handler gets a short grace to notice its cancelled context;
	// after that it is abandoned too, so shutdown is never held for Timeout+Lease.
	shutdown := ctx.Done()
	var grace <-chan time.Time
	atShutdown := false
	for abandon := false; !abandon; {
		select {
		case err := <-done:
			return err, false
		case <-shutdown:
			shutdown = nil
			g := time.NewTimer(min(c.cfg.Lease, shutdownGraceMax))
			defer g.Stop()
			grace = g.C
		case <-grace:
			abandon, atShutdown = true, true
		case <-deadline.C:
			abandon = true
		}
	}
	mu.Lock()
	if finished { // returned just as a timer fired
		mu.Unlock()
		return <-done, false
	}
	gaveUp = true
	c.strays.add() // done by the handler goroutine once finishLate has run
	mu.Unlock()
	if atShutdown {
		c.abandonedAtShutdown.Add(1)
		c.cfg.Logger.Warn("queue: handler still running at shutdown; leaving it to finish (see Consumer.Wait)", "job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "worker", c.cfg.Worker)
		// If it is still running past its own deadline it is the handler bug
		// after all: count it where the alert looks.
		go func() {
			t := time.NewTimer(time.Until(earliestTime(started.Add(c.cfg.Timeout+c.cfg.Lease), giveUp))) // same rule as the on-time watchdog
			defer t.Stop()
			select {
			case <-strayFinished:
			case <-t.C:
				c.abandoned.Add(1)
				c.cfg.Logger.Error("queue: handler ignored its deadline (still running after shutdown)", "job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "worker", c.cfg.Worker)
			}
		}()
	} else {
		c.abandoned.Add(1)
		c.cfg.Logger.Error("queue: handler ignored its deadline; abandoning run", "job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "worker", c.cfg.Worker)
	}
	return nil, true
}

func earliestTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// shutdownGraceMax caps how long shutdown waits for a handler to return after
// its context is cancelled before abandoning it.
const shutdownGraceMax = 5 * time.Second

func callHandler(ctx context.Context, tx pgx.Tx, j Job, h Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("queue: handler panic: %v", r)
		}
	}()
	return h(ctx, tx, j)
}

func (c *Consumer) fail(ctx context.Context, j Job, log *slog.Logger, cause error, deadline time.Time) {
	ctx, cancel := boundedCtx(ctx, bookkeepingTimeout, deadline)
	defer cancel()
	var status string
	err := c.tenantTx(ctx, j.TenantID, func(q *db.Queries) error {
		var err error
		status, err = c.recordFailure(ctx, q, j, cause)
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		log.Warn("queue: job failed after its claim was superseded", "err", cause)
	case err != nil:
		log.Error("queue: could not record failure; claim will expire", "err", err, "cause", cause)
	default:
		logFailure(log, status, cause)
	}
}

// recordFailure requeues j with backoff, or dead-letters it at MaxAttempts — at
// once when cause is Permanent (FailJob dead-letters when attempts reach its
// limit, and a running job has at least one attempt).
func (c *Consumer) recordFailure(ctx context.Context, q *db.Queries, j Job, cause error) (status string, err error) {
	maxAttempts := c.cfg.MaxAttempts
	if IsPermanent(cause) {
		maxAttempts = 1
	}
	return q.FailJob(ctx, db.FailJobParams{
		MaxAttempts: maxAttempts,
		Backoff:     interval(c.cfg.Backoff(j.Attempts)),
		TenantID:    j.TenantID,
		ID:          j.ID,
		ClaimToken:  token(j),
	})
}

func logFailure(log *slog.Logger, status string, cause error) {
	if status == "dead" {
		log.Error("queue: job dead-lettered", "err", cause)
	} else {
		log.Warn("queue: job failed; retrying", "err", cause)
	}
}

// forEachTenant runs fn once per tenant of jobs, concurrently, each in its own
// WithTenant transaction with its own timeout, so one slow tenant cannot delay
// the rest.
func (c *Consumer) forEachTenant(ctx context.Context, jobs []Job, timeout time.Duration, fn func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, tokens []uuid.UUID) error) map[uuid.UUID]error {
	type claims struct {
		ids    []int64
		tokens []uuid.UUID
	}
	byTenant := map[uuid.UUID]*claims{}
	for _, j := range jobs {
		cl := byTenant[j.TenantID]
		if cl == nil {
			cl = &claims{}
			byTenant[j.TenantID] = cl
		}
		cl.ids = append(cl.ids, j.ID)
		cl.tokens = append(cl.tokens, j.token)
	}
	// One deadline for the whole round, including any wait for a slot, so a
	// round is bounded by timeout however many tenants it covers.
	rctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		rctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs = map[uuid.UUID]error{}
	)
	one := func(tenant uuid.UUID, cl *claims) {
		// Consumer-wide cap (shared by every Consume goroutine): renewals and
		// releases never take the connections running handlers need.
		select {
		case c.bookkeeping <- struct{}{}:
		case <-rctx.Done():
			mu.Lock()
			errs[tenant] = rctx.Err()
			mu.Unlock()
			return
		}
		defer func() { <-c.bookkeeping }()
		err := c.tenantTx(rctx, tenant, func(q *db.Queries) error {
			return fn(rctx, q, tenant, cl.ids, cl.tokens)
		})
		if err != nil {
			mu.Lock()
			errs[tenant] = err
			mu.Unlock()
		}
	}
	if len(byTenant) == 1 { // the common case: no goroutine
		for tenant, cl := range byTenant {
			one(tenant, cl)
		}
		return errs
	}
	for tenant, cl := range byTenant {
		wg.Add(1)
		go func() {
			defer wg.Done()
			one(tenant, cl)
		}()
	}
	wg.Wait()
	return errs
}

// extend renews the lease of claimed, unstarted jobs. A failed renewal is only
// logged: a job whose lease lapsed and was reclaimed meanwhile fails its
// token-fenced start and is skipped.
func (c *Consumer) extend(ctx context.Context, jobs []Job) {
	errs := c.forEachTenant(ctx, jobs, c.cfg.Lease/3, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, tokens []uuid.UUID) error {
		_, err := q.HeartbeatJobs(ctx, db.HeartbeatJobsParams{Lease: interval(c.cfg.Lease), TenantID: tenant, Ids: ids, Tokens: tokens})
		return err
	})
	for tenant, err := range errs {
		if ctx.Err() == nil {
			c.cfg.Logger.Warn("queue: heartbeat failed", "tenant_id", tenant, "err", err)
		}
	}
}

// release hands back claimed jobs that did not complete, refunding the attempt.
func (c *Consumer) release(jobs []Job, deadline time.Time) {
	if len(jobs) == 0 {
		return
	}
	ctx, cancel := boundedCtx(context.Background(), bookkeepingTimeout, deadline)
	defer cancel()
	errs := c.forEachTenant(ctx, jobs, 0, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, tokens []uuid.UUID) error {
		return releaseIn(ctx, q, tenant, ids, tokens)
	})
	for tenant, err := range errs {
		c.cfg.Logger.Warn("queue: release failed; claims will expire", "tenant_id", tenant, "err", err)
	}
}

// releaseIn is the one release statement (shutdown / unstarted jobs): back to
// queued, attempt refunded.
func releaseIn(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, tokens []uuid.UUID) error {
	_, err := q.ReleaseJobs(ctx, db.ReleaseJobsParams{TenantID: tenant, Ids: ids, Tokens: tokens})
	return err
}

// snoozeIn is the one snooze statement: requeued after d, attempt refunded,
// fenced by the claim token (n != 1 cannot happen under the run transaction's
// row lock; fail safe regardless).
func snoozeIn(ctx context.Context, q *db.Queries, j Job, d time.Duration) error {
	n, err := q.SnoozeJob(ctx, db.SnoozeJobParams{Delay: interval(d), TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}

func token(j Job) uuid.NullUUID { return uuid.NullUUID{UUID: j.token, Valid: true} }

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// heartbeat renews, every Lease/3 until stopped, the lease of the batch's jobs
// that have not started yet (a started job holds its run lease and row lock).
func (c *Consumer) heartbeat(jobs []Job) *beat {
	ctx, cancel := context.WithCancel(context.Background())
	b := &beat{pending: map[int64]Job{}, cancel: cancel, stopped: make(chan struct{})}
	if len(jobs) < 2 { // the only job starts at once: nothing would ever be renewed
		close(b.stopped)
		return b
	}
	for _, j := range jobs {
		b.pending[j.ID] = j
	}
	go func() {
		defer close(b.stopped)
		t := time.NewTicker(c.cfg.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if pending := b.snapshot(); len(pending) > 0 {
					c.extend(ctx, pending)
				}
			}
		}
	}()
	return b
}

type beat struct {
	mu      sync.Mutex
	pending map[int64]Job
	cancel  context.CancelFunc
	stopped chan struct{}
}

// take removes jobs from the heartbeat set and returns them.
func (b *beat) take(jobs []Job) []Job {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, j := range jobs {
		delete(b.pending, j.ID)
	}
	return jobs
}

func (b *beat) snapshot() []Job {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Job, 0, len(b.pending))
	for _, j := range b.pending {
		out = append(out, j)
	}
	return out
}

// stop ends the heartbeat, cancelling an in-flight renewal instead of waiting.
func (b *beat) stop() {
	b.cancel()
	<-b.stopped
}
