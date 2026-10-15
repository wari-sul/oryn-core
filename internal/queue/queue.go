package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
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
	// Attempts counts claims including this one. It is also the claim's fencing
	// token: every later statement on the job must match it.
	Attempts int32
}

// Handler processes one job inside tx, which is already scoped to the job's
// tenant (WithTenant). Everything it writes through tx commits together with the
// job's completion, or not at all: a returned error rolls tx back and schedules
// a retry. Handlers must not commit or roll back tx themselves.
type Handler func(ctx context.Context, tx pgx.Tx, job Job) error

// ErrLeaseLost means the job was reclaimed (this claim stalled past its lease);
// this consumer's handler effects were rolled back.
var ErrLeaseLost = errors.New("queue: lease lost")

// Enqueue inserts a job in tx, which must be a WithTenant transaction: the job
// belongs to that tenant, and it is committed (or not) together with the caller's
// business write. A non-empty dedupeKey this tenant already used is not inserted
// again (inserted=false). A zero runAt means now.
func Enqueue(ctx context.Context, tx pgx.Tx, kind string, payload json.RawMessage, dedupeKey string, runAt time.Time) (id int64, inserted bool, err error) {
	if kind == "" {
		return 0, false, errors.New("queue: empty kind")
	}
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	id, err = db.New(tx).EnqueueJob(ctx, db.EnqueueJobParams{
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
	Lease     time.Duration // claim validity without a heartbeat; default 30s, minimum MinLease
	Poll      time.Duration // idle wait between empty claims; default 200ms
	// MaxAttempts before dead-lettering; default 5. It is decided by whichever
	// consumer claims the job, so every consumer of a kind must use the same value.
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
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.Backoff == nil {
		c.Backoff = func(attempt int32) time.Duration {
			d := time.Second << min(attempt-1, 9)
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

// claimTimeout bounds a claim, which runs without the caller's cancellation so
// that a claim the server committed is always read back (and then processed or
// released) instead of being orphaned with an attempt burned.
const claimTimeout = 10 * time.Second

// Consumer claims and processes jobs. It needs an app pool (store.NewPool). One
// Consumer may run Consume on several goroutines: claims are fenced per claim,
// not per worker name. Size the pool for the concurrent handlers plus heartbeat
// headroom (one connection per tenant of an in-flight batch): if heartbeats
// cannot get a connection within Lease/3, leases lapse under live handlers.
type Consumer struct {
	pool   *pgxpool.Pool
	cfg    Config
	worker pgtype.Text
}

// NewConsumer returns a consumer for pool.
func NewConsumer(pool *pgxpool.Pool, cfg Config) (*Consumer, error) {
	if cfg.Worker == "" {
		return nil, errors.New("queue: Config.Worker is required")
	}
	cfg = cfg.withDefaults()
	if cfg.Lease < MinLease {
		return nil, fmt.Errorf("queue: Config.Lease %s is below MinLease %s", cfg.Lease, MinLease)
	}
	// A running handler holds one connection for its transaction; heartbeats need
	// another, or leases expire under live handlers.
	if pool.Config().MaxConns < 2 {
		return nil, fmt.Errorf("queue: pool MaxConns %d leaves no connection for heartbeats (need >= 2)", pool.Config().MaxConns)
	}
	return &Consumer{pool: pool, cfg: cfg, worker: pgtype.Text{String: cfg.Worker, Valid: true}}, nil
}

// Consume processes jobs of kind until ctx is cancelled, then returns nil.
// Handler failures are retried/dead-lettered and logged, never returned.
func (c *Consumer) Consume(ctx context.Context, kind string, h Handler) error {
	for {
		n, err := c.RunOnce(ctx, kind, h)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			c.cfg.Logger.Error("queue: claim failed", "kind", kind, "worker", c.cfg.Worker, "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(c.cfg.Poll):
			}
		}
	}
}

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
	hb := c.heartbeat(jobs)
	defer hb.stop()
	for i, j := range jobs {
		if ctx.Err() != nil {
			// Shutting down: hand back the jobs not started yet, without counting
			// an attempt. (A job interrupted mid-handler is requeued by process,
			// and that attempt does count.)
			for _, r := range jobs[i:] {
				hb.done(r.ID)
			}
			c.release(jobs[i:])
			break
		}
		c.process(ctx, j, h)
		hb.done(j.ID)
	}
	return len(jobs), nil
}

// claim calls the SECURITY DEFINER function — the only cross-tenant read.
func (c *Consumer) claim(ctx context.Context, kind string) ([]Job, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimTimeout)
	defer cancel()
	rows, err := c.pool.Query(ctx, `SELECT job_id, job_tenant_id, job_attempts FROM orphis_claim_jobs($1, $2, $3, $4)`,
		kind, c.cfg.Worker, c.cfg.BatchSize, interval(c.cfg.Lease))
	if err != nil {
		return nil, fmt.Errorf("queue: claim: %w", err)
	}
	jobs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) {
		j := Job{Kind: kind}
		return j, r.Scan(&j.ID, &j.TenantID, &j.Attempts)
	})
	if err != nil {
		return nil, fmt.Errorf("queue: claim: %w", err)
	}
	return jobs, nil
}

// process runs one claimed job: handler + completion in one tenant-scoped
// transaction, or the failure path in a separate one.
func (c *Consumer) process(ctx context.Context, j Job, h Handler) {
	log := c.cfg.Logger.With("job_id", j.ID, "tenant_id", j.TenantID, "kind", j.Kind, "attempt", j.Attempts, "worker", c.cfg.Worker)
	if j.Attempts > c.cfg.MaxAttempts {
		// Reclaimed after crashing its consumers too often: dead-letter unrun.
		c.fail(ctx, j, log, errors.New("attempts exhausted by crashed consumers"))
		return
	}
	err := c.runHandler(ctx, j, h)
	switch {
	case err == nil:
		return
	case errors.Is(err, ErrLeaseLost):
		log.Warn("queue: lease lost; effects rolled back")
	case ctx.Err() != nil:
		// Shutting down mid-job: the handler's transaction rolled back. Requeue now
		// (no backoff) instead of waiting out the lease — but the attempt counts,
		// so a job that hangs until it is killed still reaches the dead-letter limit.
		c.failAfter(ctx, j, log, fmt.Errorf("interrupted by shutdown: %w", err), 0)
	default:
		c.fail(ctx, j, log, err)
	}
}

func (c *Consumer) runHandler(ctx context.Context, j Job, h Handler) (err error) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := store.WithTenant(ctx, tx, j.TenantID); err != nil {
		return err
	}
	q := db.New(tx)
	payload, err := q.LoadClaimedJob(ctx, db.LoadClaimedJobParams{TenantID: j.TenantID, ID: j.ID, LockedBy: c.worker, Attempts: j.Attempts})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	j.Payload = payload

	if err := callHandler(ctx, tx, j, h); err != nil {
		return err
	}
	// The handler succeeded: finish even if shutdown began meanwhile, rather than
	// throwing the work away and burning an attempt.
	fin := context.WithoutCancel(ctx)
	// Completion is fenced by this claim's token: a consumer whose claim was
	// superseded rolls back its handler's effects instead of committing them twice.
	n, err := q.CompleteJob(fin, db.CompleteJobParams{TenantID: j.TenantID, ID: j.ID, LockedBy: c.worker, Attempts: j.Attempts})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLeaseLost
	}
	return tx.Commit(fin)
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
	c.failAfter(ctx, j, log, cause, c.cfg.Backoff(j.Attempts))
}

// failAfter requeues j after backoff, or dead-letters it at MaxAttempts.
func (c *Consumer) failAfter(ctx context.Context, j Job, log *slog.Logger, cause error, backoff time.Duration) {
	ctx = context.WithoutCancel(ctx)
	var status string
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, j.TenantID); err != nil {
			return err
		}
		var err error
		status, err = db.New(tx).FailJob(ctx, db.FailJobParams{
			MaxAttempts:     c.cfg.MaxAttempts,
			Backoff:         interval(backoff),
			TenantID:        j.TenantID,
			ID:              j.ID,
			Worker:          c.worker,
			ClaimedAttempts: j.Attempts,
		})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		log.Warn("queue: job failed after lease was lost", "err", cause)
	case err != nil:
		log.Error("queue: could not record failure; claim will expire", "err", err, "cause", cause)
	case status == "dead":
		log.Error("queue: job dead-lettered", "err", cause)
	default:
		log.Warn("queue: job failed; retrying", "err", cause)
	}
}

// forEachTenant runs fn once per tenant of jobs, concurrently, each in its own
// WithTenant transaction with its own timeout, so one slow tenant cannot delay
// the rest.
func (c *Consumer) forEachTenant(ctx context.Context, jobs []Job, timeout time.Duration, fn func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, attempts []int32) error) map[uuid.UUID]error {
	type claims struct {
		ids      []int64
		attempts []int32
	}
	byTenant := map[uuid.UUID]*claims{}
	for _, j := range jobs {
		cl := byTenant[j.TenantID]
		if cl == nil {
			cl = &claims{}
			byTenant[j.TenantID] = cl
		}
		cl.ids = append(cl.ids, j.ID)
		cl.attempts = append(cl.attempts, j.Attempts)
	}
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		errs = map[uuid.UUID]error{}
	)
	for tenant, cl := range byTenant {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			err := pgx.BeginFunc(tctx, c.pool, func(tx pgx.Tx) error {
				if err := store.WithTenant(tctx, tx, tenant); err != nil {
					return err
				}
				return fn(tctx, db.New(tx), tenant, cl.ids, cl.attempts)
			})
			if err != nil {
				mu.Lock()
				errs[tenant] = err
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errs
}

// extend renews the lease of this consumer's still-pending claims.
func (c *Consumer) extend(ctx context.Context, jobs []Job) {
	errs := c.forEachTenant(ctx, jobs, c.cfg.Lease/3, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, attempts []int32) error {
		_, err := q.HeartbeatJobs(ctx, db.HeartbeatJobsParams{
			Lease: interval(c.cfg.Lease), TenantID: tenant, Worker: c.worker, Ids: ids, Attempts: attempts,
		})
		return err
	})
	for tenant, err := range errs {
		if ctx.Err() == nil {
			c.cfg.Logger.Warn("queue: heartbeat failed", "tenant_id", tenant, "err", err)
		}
	}
}

// release returns claimed, unstarted jobs to the queue without an attempt.
func (c *Consumer) release(jobs []Job) {
	errs := c.forEachTenant(context.Background(), jobs, 5*time.Second, func(ctx context.Context, q *db.Queries, tenant uuid.UUID, ids []int64, attempts []int32) error {
		_, err := q.ReleaseJobs(ctx, db.ReleaseJobsParams{TenantID: tenant, Worker: c.worker, Ids: ids, Attempts: attempts})
		return err
	})
	for tenant, err := range errs {
		c.cfg.Logger.Warn("queue: release failed; claims will expire", "tenant_id", tenant, "err", err)
	}
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// heartbeat renews the lease of every still-unfinished job of a batch every
// Lease/3 until stopped, so slow handlers are not reclaimed by other consumers.
func (c *Consumer) heartbeat(jobs []Job) *beat {
	ctx, cancel := context.WithCancel(context.Background())
	b := &beat{pending: map[int64]Job{}, cancel: cancel, stopped: make(chan struct{})}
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
				c.extend(ctx, b.snapshot())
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

func (b *beat) done(id int64) {
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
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

// stop ends the heartbeat, cancelling an in-flight extension instead of waiting
// for it (it only touches claims this batch no longer needs).
func (b *beat) stop() {
	b.cancel()
	<-b.stopped
}
