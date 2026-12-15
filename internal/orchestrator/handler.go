package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/window"
)

// LockRetryDelay is the snooze a turn takes when the conversation's advisory
// lock is held by another run: a short wait that ends (a serialize-once wait,
// never a spin on a persistent error).
const LockRetryDelay = 20 * time.Millisecond

// DefaultPaymentTTL is the sprint payment-verification TTL (§8 T10): an
// awaiting_verification order expires 30 minutes after its verification
// opens unless staff decide it first.
const DefaultPaymentTTL = 30 * time.Minute

// paymentTTL resolves the configured TTL (zero → the sprint default).
func (h *Handler) paymentTTL() time.Duration {
	if h.PaymentTTL > 0 {
		return h.PaymentTTL
	}
	return DefaultPaymentTTL
}

// windowDuration resolves the configured messaging window (zero → 24 h).
func (h *Handler) windowDuration() time.Duration {
	if h.Window > 0 {
		return h.Window
	}
	return window.Default
}

// Handler is the message.in consumer's handler (T6/T7/T9): it serializes and
// debounces per conversation and runs the turn — T9's flow mapping (deterministic
// branches + the agent turn + message persistence) when the runtime and the
// pool are wired; the T6 skeleton's no-agent turn otherwise, so the
// serialization/debounce suites keep their behavior.
//
// The queue gives the handler a transaction scoped to the job's tenant
// (WithTenantLockTimeout) and holds the job's row lock: everything written
// through tx commits with the job's completion, and a Snooze rolls the writes
// back and requeues the job uncounted. The handler must not commit tx itself.
type Handler struct {
	Debouncer *Debouncer
	Log       *slog.Logger

	// TurnRunner is the T7 agent runtime (prompt from the pinned config,
	// provider loop, guardrail, agent_turns row). Nil keeps the T6 skeleton's
	// no-agent turn (tests that exercise only serialization/debounce); the
	// cmd/core wiring always sets one.
	TurnRunner *agent.Runner

	// Pool is the T9 connection pool the handler borrows for its order_commit
	// micro-transaction (a committed, tenant-scoped tx RAN OUTSIDE the job's
	// outcome transaction — CONCEPT §8.1). Nil (with TurnRunner nil or not)
	// routes to the legacy turn.
	Pool *pgxpool.Pool

	// TranscriptDir is the T9 transcript root: one <conversation_id>.jsonl
	// per conversation, one best-effort line per turn. Empty disables.
	TranscriptDir string

	// PaymentTTL is how long an awaiting_verification order may sit before
	// its expiry job releases the committed stock (T10; sprint default
	// DefaultPaymentTTL). Zero takes the default. The tenant's own TTL
	// would be an additive §7.4 field (human gate) — until then the core
	// env (PAYMENT_TTL_MINUTES) supplies the one sprint value.
	PaymentTTL time.Duration

	// Window is the messaging window a reply must fall inside (T10; the
	// shared internal/window rule, last inbound + Window — Messenger 24 h).
	// Zero takes window.Default. Tests shorten it; cmd/core reads
	// MESSAGE_WINDOW_HOURS.
	Window time.Duration

	// FailBeforeCommit injects a failure AFTER the turn's outcome writes but
	// before it completes (the queue's commit) — the acceptance test's hook:
	// no state transition, turn row, outbound row or message.out job survives,
	// while tool-committed effects (the order) replay idempotently.
	FailBeforeCommit error

	// registry is the T8 tool registry the agent turn and the commit branch
	// run through (order_commit is orchestrator-invoked, A3-6 — never the
	// provider's call).
	registry *tools.Registry

	turns    *obs.Histogram
	outcomes *obs.CounterVec
}

// NewHandler builds a handler and registers its metrics on reg (nil registry:
// no metrics). Metric names use the core_ prefix — the gateway must not grow
// domain metrics (dumb pipe).
func NewHandler(d *Debouncer, log *slog.Logger, reg *obs.Registry) *Handler {
	h := &Handler{Debouncer: d, Log: log}
	h.registry = tools.NewRegistry(h.escalateViaMachine)
	if reg != nil {
		h.turns = reg.NewHistogram("core_message_in_seconds", "Time inside a message.in handler run.", obs.DefaultLatencyBuckets)
		h.outcomes = reg.NewCounterVec("core_message_in_total", "message.in handler outcomes.", "outcome")
	}
	return h
}

// Outcomes of a message.in handler run (the core_message_in_total label).
const (
	OutcomeTurned   = "turned"         // applied the frozen transition(s)
	OutcomeSnoozed  = "snoozed"        // debounce window open or lock busy: requeued, uncounted
	OutcomeAbsorbed = "absorbed"       // a run of the batch already answered; the inbound row joined the record
	OutcomeQuiet    = "quiet_recorded" // escalated conversation, quiet window: inbound kept, no reply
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

	// 1. Upsert the customer and route the message to its conversation
	// (T9's rule: the latest conversation is reused while open, an escalated
	// one specifically inside its handover.quiet_minutes; otherwise a fresh
	// 'new' conversation is created), serialized on the identity's advisory
	// lock.
	ensured, err := h.ensureConversation(ctx, tx, evType, externalID, nil)
	if err != nil {
		return done(OutcomeError, fmt.Errorf("orchestrator: conversation routing: %w", err))
	}
	convID, created := ensured.convID, ensured.created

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
	// the same string ensureConversation serializes creation on — and
	// switches to the conversation id from the first commit on.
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

	// 4. The batch's turn: load the conversation locked and run the turn.
	conv, err := LoadForUpdate(ctx, tx, evType.TenantID, convID)
	if err != nil {
		return done(OutcomeError, err)
	}

	// 5. The turn: T9's flow when the runtime and the pool are wired; the T6
	// legacy turn otherwise (serialization-only handlers), byte-for-byte the
	// pre-T9 behavior.
	if h.TurnRunner == nil || h.Pool == nil {
		outcome, err := h.legacyTurn(ctx, tx, evType, msg, conv)
		if err != nil {
			return done(OutcomeError, err)
		}
		if outcome == OutcomeTurned {
			h.log(job).Info("core: applied turn", "conversation_id", convID, "from", conv.StateName, "created", created)
		}
		return done(outcome, nil)
	}
	outcome, err := h.flowTurn(ctx, tx, evType, msg, conv)
	if err != nil {
		return done(OutcomeError, err)
	}
	if outcome == OutcomeTurned && h.FailBeforeCommit != nil {
		// The injection: the outcome transaction rolls back uncommitted — no
		// transition, turn row, outbound row or message.out job survives —
		// while the tool-committed effects (the order) replay idempotently on
		// the retried turn.
		return done(OutcomeError, fmt.Errorf("orchestrator: injected before-commit failure: %w", h.FailBeforeCommit))
	}
	if outcome == OutcomeTurned {
		h.log(job).Info("core: applied turn", "conversation_id", convID, "from", conv.StateName, "outcome", outcome, "created", created)
	}
	return done(outcome, nil)
}

// legacyTurn is the pre-T9 skeleton turn kept for handlers without the
// runtime or pool (the T6 serialization/debounce suites): the 'new'
// conversation greets once and everything else completes absorbed — the
// state check (NOT the T9 marker) decides, since legacy turns own no
// message rows to answer through.
func (h *Handler) legacyTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv) (string, error) {
	if conv.StateName != StateNew {
		return OutcomeAbsorbed, nil
	}

	// The frozen machine owns the move (§4 rule 5): T6's turn moves 'new' →
	// greeting and nothing else.
	toState, err := Apply(conv.StateName, EventGreeted)
	if err != nil {
		return OutcomeError, fmt.Errorf("orchestrator: apply: %w", err)
	}

	// The T7 agent runtime, when wired: the pinned config's prompt, the
	// provider loop, the guardrail — all inside this outcome transaction. A
	// turn that moved the row itself (the escalate tool's machine
	// application, T8) has already written its final state; saving again on
	// top would quarrel with the applier's version bump.
	stateJSON := conv.State
	skipSave := false
	if h.TurnRunner != nil {
		state := map[string]any{}
		if err := json.Unmarshal(conv.State, &state); err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: conversation state unreadable: %w", err)
		}
		cfg, version, _, err := pinnedConfig(ctx, tx, ev, state)
		if err != nil {
			return OutcomeError, err
		}
		ts, turnErr := h.runAgentTurn(ctx, tx, ev, msg, conv, cfg, version)
		if turnErr != nil {
			return OutcomeError, turnErr
		}
		blob, err := json.Marshal(ts.freshState)
		if err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: encode conversation state: %w", err)
		}
		stateJSON = blob
		skipSave = ts.movedByTurn
		if !ts.movedByTurn && toState == StateGreeting {
			// Legacy turns record the agent row they ran (T7 behavior); the
			// moved-by-turn rows already stand.
			after := toState
			if ts.movedTo != "" {
				after = ts.movedTo
			}
			if _, err := insertAgentTurn(ctx, tx, ev, conv, version, nil,
				string(conv.StateName), string(after), ts.result); err != nil {
				return OutcomeError, err
			}
		}
	}

	// Save merges the existing state keys (the config pin survives, T15
	// follow-up) and commits with the whole turn, guarded by the
	// conversation's optimistic version — unless the turn's own machine
	// application already moved the row inside this transaction.
	if !skipSave {
		if err := Save(ctx, tx, ev.TenantID, conv.ID, toState, stateJSON, conv.Version, ev.ReceivedAt); err != nil {
			return OutcomeError, err
		}
	}
	return OutcomeTurned, nil
}

// escalateViaMachine is the tools.Registry's escalate hook (T8): it applies
// the frozen §7.3 transition into escalated inside the caller's transaction,
// with a merged-state save guarded by the conversation's optimistic version
// — the same pattern as the outcome save. T9 merges escalated_at into the
// state blob: the anchor the §7.4 quiet window (ensureConversation and the
// quiet branch) reads. The machine refuses illegal moves (a terminal or
// already-escalated conversation): the tool still answers {"ok":true} with no
// transition applied, exactly as the T8 card says.
func (h *Handler) escalateViaMachine(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID) (bool, error) {
	conv, err := Load(ctx, tx, tenantID, convID)
	if err != nil {
		return false, fmt.Errorf("orchestrator: escalate: %w", err)
	}
	to, err := Apply(conv.StateName, EventEscalate)
	var te *TransitionError
	if errors.As(err, &te) {
		return false, nil // already terminal — no transition, still ok
	}
	if err != nil {
		return false, fmt.Errorf("orchestrator: escalate: apply: %w", err)
	}
	state := map[string]any{}
	if err := json.Unmarshal(conv.State, &state); err != nil {
		return false, fmt.Errorf("orchestrator: escalate: conversation state unreadable: %w", err)
	}
	state["escalated_at"] = h.Debouncer.Clock.Now().Format(time.RFC3339)
	blob, err := json.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("orchestrator: escalate: encode conversation state: %w", err)
	}
	if err := Save(ctx, tx, tenantID, convID, to, blob, conv.Version, h.Debouncer.Clock.Now()); err != nil {
		if errors.Is(err, ErrVersionConflict) {
			return false, fmt.Errorf("orchestrator: escalate: conversation %s moved concurrently", convID)
		}
		return false, fmt.Errorf("orchestrator: escalate: save: %w", err)
	}
	return true, nil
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
