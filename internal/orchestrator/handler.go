package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
)

// LockRetryDelay is the snooze a turn takes when the conversation's advisory
// lock is held by another run: a short wait that ends (a serialize-once wait,
// never a spin on a persistent error).
const LockRetryDelay = 20 * time.Millisecond

// Handler is the message.in consumer's handler (T6): it serializes and
// debounces per conversation and applies the T6 hardcoded turn —
// new → greeting on the first message of an open conversation. No tool calls,
// no LLM, no reply: T7/T9 hang the real turn logic on this skeleton.
//
// The queue gives the handler a transaction scoped to the job's tenant
// (WithTenantLockTimeout) and holds the job's row lock: everything written
// through tx commits with the job's completion, and a Snooze rolls the writes
// back and requeues the job uncounted. The handler must not commit tx itself.
type Handler struct {
	Debouncer *Debouncer
	Log       *slog.Logger

	turns    *obs.Histogram
	outcomes *obs.CounterVec
}

// NewHandler builds a handler and registers its metrics on reg (nil registry:
// no metrics). Metric names use the core_ prefix — the gateway must not grow
// domain metrics (dumb pipe).
func NewHandler(d *Debouncer, log *slog.Logger, reg *obs.Registry) *Handler {
	h := &Handler{Debouncer: d, Log: log}
	if reg != nil {
		h.turns = reg.NewHistogram("core_message_in_seconds", "Time inside a message.in handler run.", obs.DefaultLatencyBuckets)
		h.outcomes = reg.NewCounterVec("core_message_in_total", "message.in handler outcomes.", "outcome")
	}
	return h
}

// Outcomes of a message.in handler run (the core_message_in_total label).
const (
	OutcomeTurned   = "turned"   // applied the T6 transition
	OutcomeSnoozed  = "snoozed"  // debounce window open or lock busy: requeued, uncounted
	OutcomeAbsorbed = "absorbed" // a run of the batch already turned; nothing to do
	OutcomeError    = "error"
)

// HandleMessageIn processes one message.in job.
func (h *Handler) HandleMessageIn(ctx context.Context, tx pgx.Tx, job queue.Job) error {
	start := time.Now()
	done := func(outcome string, err error) error {
		if outcome != OutcomeSnoozed {
			if h.outcomes != nil {
				h.outcomes.Inc(outcome)
			}
			if h.turns != nil {
				h.turns.Observe(time.Since(start).Seconds())
			}
		} else if h.outcomes != nil {
			// A snooze requeues the job: observing its time would draw host
			// latencies into this histogram for work not done here. The
			// outcome counter alone counts it.
			h.outcomes.Inc(outcome)
		}
		return err
	}
	snooze := func(d time.Duration) error {
		h.log(job).Debug("core: message.in snoozed", "wait", d)
		return done(OutcomeSnoozed, queue.Snooze(d))
	}

	evType, msg, err := decodeIn(job.Payload)
	if err != nil {
		h.log(job).Error("core: bad message.in payload", "err", err)
		return done(OutcomeError, err)
	}
	externalID, err := externalIDFromRef(msg.ConversationRef)
	if err != nil {
		h.log(job).Error("core: bad message.in conversation_ref", "err", err)
		return done(OutcomeError, err)
	}
	h.log(job).Info("core: message.in turn", "conversation_ref", msg.ConversationRef)

	// 1. Upsert the customer and find (or create in 'new') its open
	// conversation, serialized on the identity's advisory lock.
	convID, created, err := EnsureCustomerAndConversation(ctx, tx, evType.TenantID, evType.ChannelAccountID, externalID, nil, evType.ReceivedAt)
	if err != nil {
		return done(OutcomeError, fmt.Errorf("orchestrator: first-inbound hook: %w", err))
	}

	// 2. Per-conversation serialization: transaction-scoped advisory lock; not
	// acquired means another run is inside this conversation's turn. A snozed
	// job requeues with the attempt refunded and yields the lock.
	acquired, err := TryLock(ctx, tx, convID)
	if err != nil {
		return done(OutcomeError, err)
	}
	if !acquired {
		return snooze(LockRetryDelay)
	}

	// 3. Debounce (Redis ZSET, injectable clock): a newer message's deadline
	// keeps the batch open — wait for the remaining window. The key is the
	// conversation id once that id exists. A first message whose creation
	// snoozed rolls its conversation back with the snooze, so the next attempt
	// mints a different id and would never find the earlier registration
	// (fresh window forever): while the conversation does not exist yet the
	// batch debounces on its stable identity — channel account + external id,
	// the same string EnsureCustomerAndConversation serializes creation on —
	// and switches to the conversation id from the first commit on.
	debounceKey := convID.String()
	if created {
		debounceKey = evType.ChannelAccountID.String() + ":" + externalID
	}
	decision, wait, err := h.Debouncer.Gate(ctx, debounceKey, job.ID)
	if err != nil {
		return done(OutcomeError, fmt.Errorf("orchestrator: debounce gate: %w", err))
	}
	if decision == Wait {
		return snooze(wait)
	}

	// 4. The batch's turn: load the conversation locked, and apply — or, when
	// a run of this batch already moved it on, complete absorbed.
	conv, err := LoadForUpdate(ctx, tx, evType.TenantID, convID)
	if err != nil {
		return done(OutcomeError, err)
	}
	if conv.StateName != StateNew {
		// The T6 turn only moves 'new': a snoozed sibling re-run of the batch
		// lands here after the turn already happened. T7/T9's outcome
		// transaction decides real absorption.
		h.log(job).Debug("core: turn already applied for this batch", "conversation_id", convID, "created", created)
		return done(OutcomeAbsorbed, nil)
	}
	state, err := Apply(conv.StateName, EventGreeted)
	if err != nil {
		return done(OutcomeError, fmt.Errorf("orchestrator: apply: %w", err))
	}
	// T6 turns no working state yet: round-trip whatever is there unchanged.
	if err := Save(ctx, tx, evType.TenantID, convID, state, conv.State, conv.Version, evType.ReceivedAt); err != nil {
		return done(OutcomeError, err)
	}
	h.log(job).Info("core: applied T6 turn", "conversation_id", convID, "from", conv.StateName, "to", state, "created", created)
	return done(OutcomeTurned, nil)
}

// log returns the handler's logger for one job, falling back to the default
// without storing: handler runs are concurrent, so a write in the fallback
// would be a data race on the shared Handler.
func (h *Handler) log(job queue.Job) *slog.Logger {
	l := h.Log
	if l == nil {
		l = slog.Default()
	}
	return l.With("job_id", job.ID, "tenant_id", job.TenantID, "kind", job.Kind, "attempt", job.Attempts)
}

// decodeIn validates the event envelope and decodes the message.in payload
// (the job payload is the full §7.1 event JSON).
func decodeIn(payload []byte) (events.Event, events.MessageIn, error) {
	ev, err := events.Decode(payload)
	if err != nil {
		return ev, events.MessageIn{}, err
	}
	p, err := ev.MessageIn()
	if err != nil {
		return ev, p, err
	}
	if ev.Type != events.TypeMessageIn {
		return events.Event{}, p, fmt.Errorf("orchestrator: message.in handler got %s event", ev.Type)
	}
	return ev, p, nil
}

// externalIDFromRef parses the message.in conversation_ref ("psid:<id>").
func externalIDFromRef(ref string) (string, error) {
	id, ok := strings.CutPrefix(ref, "psid:")
	if !ok || id == "" {
		return "", fmt.Errorf("orchestrator: conversation_ref %q is not psid:<id>", ref)
	}
	return id, nil
}
