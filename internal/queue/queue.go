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
	Attempts int32 // including this one
}

// Handler processes one job inside tx, which is already scoped to the job's
// tenant (WithTenant). Everything it writes through tx commits together with the
// job's completion, or not at all: a returned error rolls tx back and schedules
// a retry. Handlers must not commit or roll back tx themselves.
type Handler func(ctx context.Context, tx pgx.Tx, job Job) error

// ErrLeaseLost means another consumer reclaimed the job (this one stalled past
// its lease); this consumer's handler effects were rolled back.
var ErrLeaseLost = errors.New("queue: lease lost")

// Enqueue inserts a job in tx, which must be a WithTenant transaction: the job
// belongs to that tenant, and it is committed (or not) together with the caller's
// business write. A non-empty dedupeKey that already exists is not inserted
// again (inserted=false). A zero runAt means now.
func Enqueue(ctx context.Context, tx pgx.Tx, kind string, payload json.RawMessage, dedupeKey string, runAt time.Time) (id int64, inserted bool, err error) {
	if kind == "" {
		return 0, false, errors.New("queue: empty kind")
	}
	if payload == nil {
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
	Worker string // unique per consumer process/goroutine (required)
	// BatchSize is jobs claimed per round trip; default 1. Claimed jobs run one
	// after another, so larger batches only pay off for fast handlers.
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

// MinLease keeps the heartbeat interval (Lease/3) meaningful.
const MinLease = 30 * time.Millisecond

// Consumer claims and processes jobs. It needs an app pool (store.NewPool).
type Consumer struct {
	pool *pgxpool.Pool
	cfg  Config
}

// NewConsumer returns a consumer; cfg.Worker must be unique among live consumers.
func NewConsumer(pool *pgxpool.Pool, cfg Config) (*Consumer, error) {
	if cfg.Worker == "" {
		return nil, errors.New("queue: Config.Worker is required")
	}
	cfg = cfg.withDefaults()
	if cfg.Lease < MinLease {
		return nil, fmt.Errorf("queue: Config.Lease %s is below MinLease %s", cfg.Lease, MinLease)
	}
	return &Consumer{pool: pool, cfg: cfg}, nil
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
	jobs, err := c.claim(ctx, kind)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	hb := c.heartbeat(jobs)
	defer hb.stop()
	for i, j := range jobs {
		if ctx.Err() != nil {
			// Shutting down: hand back the jobs not started yet, without burning
			// an attempt on them. (A job interrupted mid-handler keeps its claim
			// and is reclaimed after the lease.)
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
		// Shutting down mid-job: leave the claim to expire and be reclaimed.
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
	worker := pgtype.Text{String: c.cfg.Worker, Valid: true}
	row, err := q.LoadClaimedJob(ctx, db.LoadClaimedJobParams{TenantID: j.TenantID, ID: j.ID, LockedBy: worker})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	j.Payload = row

	if err := callHandler(ctx, tx, j, h); err != nil {
		return err
	}
	// The handler succeeded: finish even if shutdown began meanwhile, rather than
	// throwing the work away and burning an attempt.
	fin := context.WithoutCancel(ctx)
	// Completion is conditional on still holding the lease: a consumer that lost
	// it rolls back its handler's effects instead of committing them twice.
	n, err := q.CompleteJob(fin, db.CompleteJobParams{TenantID: j.TenantID, ID: j.ID, LockedBy: worker})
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
	ctx = context.WithoutCancel(ctx)
	var status string
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, j.TenantID); err != nil {
			return err
		}
		var err error
		status, err = db.New(tx).FailJob(ctx, db.FailJobParams{
			MaxAttempts: c.cfg.MaxAttempts,
			Backoff:     interval(c.cfg.Backoff(j.Attempts)),
			TenantID:    j.TenantID,
			ID:          j.ID,
			Worker:      pgtype.Text{String: c.cfg.Worker, Valid: true},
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

// heartbeat renews the lease of every still-unfinished job of a batch every
// Lease/3 until stopped, so slow handlers are not reclaimed by other consumers.
func (c *Consumer) heartbeat(jobs []Job) *beat {
	b := &beat{pending: map[int64]Job{}, quit: make(chan struct{}), stopped: make(chan struct{})}
	for _, j := range jobs {
		b.pending[j.ID] = j
	}
	go func() {
		defer close(b.stopped)
		t := time.NewTicker(c.cfg.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-b.quit:
				return
			case <-t.C:
				c.extend(b.snapshot())
			}
		}
	}()
	return b
}

// extend renews the lease of jobs, one UPDATE per tenant.
func (c *Consumer) extend(jobs []Job) {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.Lease/3)
	defer cancel()
	for tenant, ids := range byTenant(jobs) {
		err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(ctx, tx, tenant); err != nil {
				return err
			}
			_, err := db.New(tx).HeartbeatJobs(ctx, db.HeartbeatJobsParams{
				Lease:    interval(c.cfg.Lease),
				TenantID: tenant,
				Ids:      ids,
				Worker:   pgtype.Text{String: c.cfg.Worker, Valid: true},
			})
			return err
		})
		if err != nil {
			c.cfg.Logger.Warn("queue: heartbeat failed", "tenant_id", tenant, "jobs", ids, "err", err)
		}
	}
}

// release returns claimed, unstarted jobs to the queue without an attempt.
func (c *Consumer) release(jobs []Job) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for tenant, ids := range byTenant(jobs) {
		err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(ctx, tx, tenant); err != nil {
				return err
			}
			_, err := db.New(tx).ReleaseJobs(ctx, db.ReleaseJobsParams{
				TenantID: tenant, Ids: ids, Worker: pgtype.Text{String: c.cfg.Worker, Valid: true},
			})
			return err
		})
		if err != nil {
			c.cfg.Logger.Warn("queue: release failed; claims will expire", "tenant_id", tenant, "jobs", ids, "err", err)
		}
	}
}

func byTenant(jobs []Job) map[uuid.UUID][]int64 {
	m := map[uuid.UUID][]int64{}
	for _, j := range jobs {
		m[j.TenantID] = append(m[j.TenantID], j.ID)
	}
	return m
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

type beat struct {
	mu      sync.Mutex
	pending map[int64]Job
	quit    chan struct{}
	stopped chan struct{}
	once    sync.Once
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

// stop ends the heartbeat and waits for an in-flight extension to finish.
func (b *beat) stop() {
	b.once.Do(func() { close(b.quit) })
	<-b.stopped
}
