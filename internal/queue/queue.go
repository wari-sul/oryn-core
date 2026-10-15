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

	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/db"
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
	// handler that ignores its context is abandoned by a watchdog and its job
	// dead-lettered (see Consumer.Abandoned); if it keeps issuing statements it
	// holds its job until it returns — handlers must honour ctx.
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

// MaxTimeout bounds Config.Timeout+Lease.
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
// the job's row lock, so no claim can take a job whose handler is alive — even
// past its lease (a crashed consumer's lock dies with its connection). And every
// statement on a claimed job presents the claim's token, so a superseded claim
// can never act on the job. Size the pool for the concurrent handlers plus
// heartbeat headroom for claimed-but-unstarted jobs (one connection per tenant
// of a batch).
type Consumer struct {
	pool      *pgxpool.Pool
	cfg       Config
	abandoned atomic.Int64
}

// Abandoned counts runs abandoned because their handler ignored its deadline.
// Their jobs are dead-lettered (never re-run while the stray handler may still
// be executing), and each keeps a pool connection checked out until its handler
// returns, so a non-zero value is a bug in a handler, worth alerting on.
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
	// Postgres timeout settings are int32 milliseconds (~24.8 days).
	if cfg.Timeout+cfg.Lease > MaxTimeout {
		return nil, fmt.Errorf("queue: Config.Timeout+Lease %s exceeds MaxTimeout %s", cfg.Timeout+cfg.Lease, MaxTimeout)
	}
	// A running handler holds one connection; heartbeats for the rest of its
	// batch need another.
	if pool.Config().MaxConns < 2 {
		return nil, fmt.Errorf("queue: pool MaxConns %d leaves no connection for heartbeats (need >= 2)", pool.Config().MaxConns)
	}
	return &Consumer{pool: pool, cfg: cfg}, nil
}

// Consume processes jobs of kind until ctx is cancelled, then returns nil.
// Handler failures are retried/dead-lettered and logged, never returned.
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
			c.release(hb.take(jobs[i:]), 0)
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
		// Reclaimed after crashing its consumers too often: dead-letter unrun.
		c.fail(ctx, j, log, errors.New("attempts exhausted by crashed consumers"))
		return
	}
	if err := c.start(ctx, j); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			log.Warn("queue: claim superseded before the handler ran")
			return
		}
		c.settle(ctx, j, log, fmt.Errorf("start: %w", err))
		return
	}
	if ctx.Err() != nil { // shutdown arrived after start: don't run the handler
		c.release([]Job{j}, 0)
		return
	}
	r, err := c.run(ctx, j, h, log)
	switch {
	case err == nil:
		return
	case errors.Is(err, errAbandoned):
		// The handler ignored its deadline and may still be running outside the
		// database (e.g. mid HTTP call): requeueing could run the job a second
		// time concurrently. Dead-letter it instead — an operator decides. The
		// dead-letter waits in the row's lock queue until the stray session ends
		// (see deadLetter), so no claim can take the job first. Abandoned() is
		// the alert.
		c.abandoned.Add(1)
		c.deadLetter(j, log, err)
		return
	case errors.Is(err, ErrLeaseLost):
		log.Warn("queue: claim superseded; nothing was committed under it", "handler_ran", r.ran)
		return
	}
	log.Warn("queue: recording the outcome in a fresh transaction", "err", err, "handler_ran", r.ran)
	cause := err
	if r.herr != nil {
		cause = r.herr
	}
	c.settle(ctx, j, log, cause)
}

// settle records the outcome of a run whose own transaction could not, in a
// fresh token-fenced transaction. One rule, no guessing from error types: during
// shutdown the job is released and the attempt refunded; otherwise it is a
// counted failure with backoff — so a persistent error (before, in or after the
// handler) is backed off and eventually dead-lettered, never retried in a loop.
func (c *Consumer) settle(ctx context.Context, j Job, log *slog.Logger, cause error) {
	if ctx.Err() != nil {
		c.release([]Job{j}, 0)
		return
	}
	if errors.Is(cause, errNoConnection) {
		// Pool contention is not the job's fault: hand it back after a short
		// delay, attempt refunded, instead of spending its retry budget.
		log.Warn("queue: no pool connection for the run; releasing", "err", cause)
		c.release([]Job{j}, c.cfg.Poll)
		return
	}
	c.fail(ctx, j, log, cause)
}

// runResult tells process what happened when run could not write the outcome.
type runResult struct {
	ran  bool  // the handler was called
	herr error // its error (nil: it succeeded)
}

// start commits the job's run lease, fenced by the claim token. It covers
// everything until the outcome is written — the row-lock wait, the handler
// timeout and the bookkeeping — so the job cannot be reclaimed while a fallback
// may still need to record that outcome.
func (c *Consumer) start(ctx context.Context, j Job) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	var n int64
	err := c.tenantTx(ctx, j.TenantID, lockTimeout, func(q *db.Queries) error {
		var err error
		n, err = q.StartClaimedJob(ctx, db.StartClaimedJobParams{
			Hold: interval(c.runHold()), TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j),
		})
		return err
	})
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}

// runHold is the run lease taken at start (see start).
func (c *Consumer) runHold() time.Duration {
	// Two bookkeeping windows: the run transaction's own, and the fresh-
	// transaction fallback's that may follow it.
	return acquireTimeout + lockTimeout + c.cfg.Timeout + c.cfg.Lease + 2*bookkeepingTimeout
}

// acquireTimeout bounds the wait for the run's pool connection; it is part of
// the run lease, so a slow acquire can never let the lease lapse mid-run.
const acquireTimeout = 5 * time.Second

// scope prepares a job transaction: tenant scope, bounded lock waits so a
// contended row can never stall the consumer, and (idle > 0) a server-side
// idle-in-transaction limit — in one round trip after WithTenant.
func (c *Consumer) scope(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, idle time.Duration) error {
	return c.scopeLock(ctx, tx, tenant, lockTimeout, idle)
}

// scopeLock is scope with an explicit lock bound (0 = wait as long as needed).
func (c *Consumer) scopeLock(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, lock, idle time.Duration) error {
	if err := store.WithTenant(ctx, tx, tenant); err != nil {
		return err
	}
	lockSetting := fmt.Sprintf("%dms", lock.Milliseconds())
	if idle <= 0 { // leave any DBA/role-level idle timeout in force
		_, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", lockSetting)
		return err
	}
	_, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true), set_config('idle_in_transaction_session_timeout', $2, true)",
		lockSetting, fmt.Sprintf("%dms", idle.Milliseconds()))
	return err
}

// tenantTx runs fn in a fresh tenant-scoped bookkeeping transaction on the pool.
func (c *Consumer) tenantTx(ctx context.Context, tenant uuid.UUID, lock time.Duration, fn func(q *db.Queries) error) error {
	return pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := c.scopeLock(ctx, tx, tenant, lock, 0); err != nil {
			return err
		}
		return fn(db.New(tx))
	})
}

// lockTimeout bounds every row-lock wait in a job transaction.
const lockTimeout = 5 * time.Second

// bookkeepingTimeout bounds the consumer's own statements (start, failure,
// release), which ignore shutdown so outcomes get recorded, but must not hang it.
const bookkeepingTimeout = 30 * time.Second

// errNoConnection: the run could not get a pool connection in time.
var errNoConnection = errors.New("queue: no pool connection")

// errAbandoned: the handler ignored its deadline and the run was abandoned.
var errAbandoned = errors.New("queue: handler ignored its deadline; run abandoned")

func (c *Consumer) run(ctx context.Context, j Job, h Handler, log *slog.Logger) (r runResult, err error) {
	// The connection wait is bounded on its own (and budgeted in the run lease);
	// the bookkeeping deadline starts once the connection is held.
	actx, cancelAcquire := context.WithTimeout(context.WithoutCancel(ctx), acquireTimeout)
	conn, err := c.pool.Acquire(actx)
	cancelAcquire()
	if err != nil {
		return r, fmt.Errorf("%w: %w", errNoConnection, err)
	}
	// Bookkeeping ignores shutdown (only the handler sees cancellation) but is
	// bounded: the rest of the run, plus time to record its outcome.
	fin, cancelFin := context.WithTimeout(context.WithoutCancel(ctx), c.runHold()-acquireTimeout-bookkeepingTimeout)
	defer cancelFin()
	tx, err := conn.Begin(fin)
	if err != nil {
		conn.Release()
		return r, err
	}
	owned := true // false once an abandoned handler goroutine owns the transaction
	defer func() {
		if owned {
			tx.Rollback(fin)
			conn.Release()
		}
	}()
	// Server-side watchdog: if the handler hangs outside the database past its
	// timeout, Postgres ends the idle session, releasing the job's row lock.
	if err := c.scope(fin, tx, j.TenantID, c.cfg.Timeout+c.cfg.Lease); err != nil {
		return r, err
	}
	q := db.New(tx)
	payload, err := q.LoadClaimedJob(fin, db.LoadClaimedJobParams{TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrLeaseLost
	}
	if err != nil {
		return r, err
	}
	j.Payload = payload
	// The queue's lock bound applies to its own statements only, not to the
	// handler's (e.g. order commits contending for a stock row).
	if _, err := tx.Exec(fin, "SET LOCAL lock_timeout TO DEFAULT"); err != nil {
		return r, err
	}

	sp, err := tx.Begin(fin) // savepoint: the handler's writes, and only them
	if err != nil {
		return r, err
	}
	r.ran = true
	herr, abandoned := c.callWithWatchdog(ctx, sp, j, h, func() {
		rctx, cancel := context.WithTimeout(context.Background(), bookkeepingTimeout)
		defer cancel()
		tx.Rollback(rctx)
		conn.Release() // back to the pool, once the abandoned handler returns
	})
	if abandoned {
		owned = false
		return r, errAbandoned
	}
	r.herr = herr

	if herr == nil {
		if err := sp.Commit(fin); err != nil {
			return r, err
		}
		n, err := q.CompleteJob(fin, db.CompleteJobParams{TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
		if err != nil {
			return r, err
		}
		if n != 1 { // cannot happen while we hold the row lock; fail safe regardless
			return r, ErrLeaseLost
		}
		return r, tx.Commit(fin)
	}

	if err := sp.Rollback(fin); err != nil {
		return r, err
	}
	if ctx.Err() != nil {
		// Shutting down: the same rule as settle — hand the job back and refund
		// the attempt, whatever the handler returned (errors during shutdown
		// cannot be told apart reliably; a persistent error recurs outside
		// shutdown and is counted there).
		if err := releaseIn(fin, q, j.TenantID, []uuid.UUID{j.token}, 0); err != nil {
			return r, err
		}
		return r, tx.Commit(fin)
	}
	// Any error outside shutdown — including the handler Timeout or a
	// statement_timeout — is a failure that counts toward MaxAttempts.
	status, err := c.recordFailure(fin, q, j)
	if err != nil {
		return r, err
	}
	if err := tx.Commit(fin); err != nil {
		return r, err
	}
	logFailure(log, status, herr)
	return r, nil
}

// callWithWatchdog runs the handler with its Timeout. A handler that ignores its
// context is abandoned after Timeout+Lease, so the consumer moves on, without this
// goroutine touching the transaction again (pgx connections are not safe for
// concurrent use): the handler's goroutine rolls back and releases the connection
// itself if it ever returns. Meanwhile the server-side idle timeout ends the
// session once it has been idle for Timeout+Lease — which frees the job only if
// the handler stopped issuing statements; one that keeps querying holds the job
// until it returns.
func (c *Consumer) callWithWatchdog(ctx context.Context, sp pgx.Tx, j Job, h Handler, cleanup func()) (err error, abandoned bool) {
	hctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	var (
		mu       sync.Mutex
		finished bool
		gaveUp   bool
	)
	done := make(chan error, 1)
	go func() {
		err := callHandler(hctx, sp, j, h)
		cancel()
		mu.Lock()
		if gaveUp {
			mu.Unlock()
			cleanup()
			return
		}
		finished = true
		mu.Unlock()
		done <- err
	}()
	t := time.NewTimer(c.cfg.Timeout + c.cfg.Lease)
	defer t.Stop()
	select {
	case err := <-done:
		return err, false
	case <-t.C:
		mu.Lock()
		if finished { // returned just as the timer fired
			mu.Unlock()
			return <-done, false
		}
		gaveUp = true
		mu.Unlock()
		c.cfg.Logger.Error("queue: handler ignored its deadline; abandoning run", "job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "worker", c.cfg.Worker)
		return nil, true
	}
}

func callHandler(ctx context.Context, tx pgx.Tx, j Job, h Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("queue: handler panic: %v", r)
		}
	}()
	return h(ctx, tx, j)
}

func (c *Consumer) fail(ctx context.Context, j Job, log *slog.Logger, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	var status string
	err := c.tenantTx(ctx, j.TenantID, lockTimeout, func(q *db.Queries) error {
		var err error
		status, err = c.recordFailure(ctx, q, j)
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

// deadLetter marks j dead outright (token-fenced, in a fresh transaction).
func (c *Consumer) deadLetter(j Job, log *slog.Logger, cause error) {
	// In the background, with no lock bound: the UPDATE queues behind the stray
	// session's row lock. When that session ends (server idle timeout) or the
	// handler returns, Postgres grants the lock to this queued waiter first — a
	// claim's SKIP LOCKED never queues — so the job is dead before any claim can
	// see it unlocked. Holds one connection while waiting; this path only exists
	// for handlers that ignore their context.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
		defer cancel()
		var n int64
		err := c.tenantTx(ctx, j.TenantID, 0, func(q *db.Queries) error {
			var err error
			n, err = q.DeadLetterJob(ctx, db.DeadLetterJobParams{TenantID: j.TenantID, ID: j.ID, ClaimToken: token(j)})
			return err
		})
		switch {
		case err != nil:
			log.Error("queue: could not dead-letter abandoned job", "err", err, "cause", cause)
		case n == 0:
			log.Warn("queue: abandoned job was already settled", "cause", cause)
		default:
			log.Error("queue: abandoned job dead-lettered", "err", cause)
		}
	}()
}

// recordFailure requeues j with backoff, or dead-letters it at MaxAttempts.
func (c *Consumer) recordFailure(ctx context.Context, q *db.Queries, j Job) (status string, err error) {
	return q.FailJob(ctx, db.FailJobParams{
		MaxAttempts: c.cfg.MaxAttempts,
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
func (c *Consumer) forEachTenant(ctx context.Context, jobs []Job, timeout time.Duration, fn func(ctx context.Context, q *db.Queries, tenant uuid.UUID, tokens []uuid.UUID) error) map[uuid.UUID]error {
	byTenant := map[uuid.UUID][]uuid.UUID{}
	for _, j := range jobs {
		byTenant[j.TenantID] = append(byTenant[j.TenantID], j.token)
	}
	runTenant := func(tenant uuid.UUID, tokens []uuid.UUID) error {
		tctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.tenantTx(tctx, tenant, lockTimeout, func(q *db.Queries) error {
			return fn(tctx, q, tenant, tokens)
		})
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs = map[uuid.UUID]error{}
	)
	for tenant, tokens := range byTenant {
		if len(byTenant) == 1 { // the common case: no fan-out
			if err := runTenant(tenant, tokens); err != nil {
				errs[tenant] = err
			}
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runTenant(tenant, tokens); err != nil {
				mu.Lock()
				errs[tenant] = err
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errs
}

// extend renews the lease of claimed, unstarted jobs. A failed renewal is only
// logged: a job whose lease lapsed and was reclaimed meanwhile fails its
// token-fenced start and is skipped.
func (c *Consumer) extend(ctx context.Context, jobs []Job) {
	errs := c.forEachTenant(ctx, jobs, c.cfg.Lease/3, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, tokens []uuid.UUID) error {
		_, err := q.HeartbeatJobs(ctx, db.HeartbeatJobsParams{Lease: interval(c.cfg.Lease), TenantID: tenant, Tokens: tokens})
		return err
	})
	for tenant, err := range errs {
		if ctx.Err() == nil {
			c.cfg.Logger.Warn("queue: heartbeat failed", "tenant_id", tenant, "err", err)
		}
	}
}

// release hands back claimed jobs that did not complete, refunding the attempt.
func (c *Consumer) release(jobs []Job, delay time.Duration) {
	if len(jobs) == 0 {
		return
	}
	errs := c.forEachTenant(context.Background(), jobs, bookkeepingTimeout, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, tokens []uuid.UUID) error {
		return releaseIn(ctx, q, tenant, tokens, delay)
	})
	for tenant, err := range errs {
		c.cfg.Logger.Warn("queue: release failed; claims will expire", "tenant_id", tenant, "err", err)
	}
}

// releaseIn is the one release statement (shutdown / unstarted jobs): back to
// queued, attempt refunded.
func releaseIn(ctx context.Context, q *db.Queries, tenant uuid.UUID, tokens []uuid.UUID, delay time.Duration) error {
	_, err := q.ReleaseJobs(ctx, db.ReleaseJobsParams{Delay: interval(delay), TenantID: tenant, Tokens: tokens})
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
