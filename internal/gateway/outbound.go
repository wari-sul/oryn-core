package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
)

// Clock is the time source of the rate limiter (injectable for tests).
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// RealClock is the wall clock.
var RealClock Clock = realClock{}

// RateLimiter allows at most perSecond sends per channel account in any
// one-second window. It never blocks: a caller over budget is told how long to
// wait, so one busy account cannot hold up the others.
//
// Callers name what they send (key, e.g. the event id). A caller that has to
// wait is given a reserved slot, and slots are handed out in arrival order, so a
// caller that comes back for its slot is not overtaken by a later one and no
// caller waits forever behind newcomers (first come, first served per account).
// The limit itself is enforced on actual send times: a caller that returns late
// for its slot may wait again, but two sends never share a window over budget.
type RateLimiter struct {
	perSecond int
	clock     Clock

	mu        sync.Mutex
	accts     map[uuid.UUID]*acctLimit
	lastSweep time.Time
}

type acctLimit struct {
	slots   []time.Time          // last perSecond slots handed out (sent or reserved), ascending
	sent    []time.Time          // last perSecond actual sends, ascending
	pending map[string]time.Time // reserved, not yet used: key -> slot
	last    time.Time            // last Reserve call
}

// reservationTTL is how long an unused reservation is kept: a caller that does
// not come back by then (its job failed, was dead-lettered or deleted) loses it.
const reservationTTL = time.Minute

// NewRateLimiter returns a limiter of perSecond (>= 1) sends per account.
func NewRateLimiter(perSecond int, clock Clock) *RateLimiter {
	if perSecond < 1 {
		panic("gateway: rate limit must be at least 1 per second")
	}
	return &RateLimiter{perSecond: perSecond, clock: clock, accts: map[uuid.UUID]*acctLimit{}}
}

// Reserve asks to send key through account now. wait = 0: send now (the slot
// is used). Otherwise come back after wait; key keeps its place in line.
func (l *RateLimiter) Reserve(account uuid.UUID, key string) (wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	l.sweep(now)
	a := l.accts[account]
	if a == nil {
		a = &acctLimit{pending: map[string]time.Time{}}
		l.accts[account] = a
	}
	a.last = now
	if slot, ok := a.pending[key]; ok {
		if slot.After(now) {
			return slot.Sub(now)
		}
		if free := l.nextFree(a.sent, now); free.After(now) {
			return free.Sub(now) // came back late; the window is full of other sends
		}
		delete(a.pending, key)
		a.sent = l.push(a.sent, now)
		return 0
	}
	slot := l.nextFree(a.slots, now)
	if free := l.nextFree(a.sent, now); free.After(slot) {
		slot = free
	}
	a.slots = l.push(a.slots, slot)
	if slot.After(now) {
		a.pending[key] = slot
		return slot.Sub(now)
	}
	a.sent = l.push(a.sent, now)
	return 0
}

// nextFree is the first time at or after now when log (the last perSecond
// times) leaves room for one more within a one-second window.
func (l *RateLimiter) nextFree(log []time.Time, now time.Time) time.Time {
	if len(log) < l.perSecond {
		return now
	}
	if free := log[0].Add(time.Second); free.After(now) {
		return free
	}
	return now
}

// push appends t, keeping the last perSecond entries.
func (l *RateLimiter) push(log []time.Time, t time.Time) []time.Time {
	log = append(log, t)
	if len(log) > l.perSecond {
		log = append(log[:0], log[len(log)-l.perSecond:]...)
	}
	return log
}

// sweep, at most once a minute, drops reservations older than reservationTTL
// and forgets accounts with none left that have been idle past their window,
// so state does not grow with every account or job ever seen.
func (l *RateLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for id, a := range l.accts {
		for k, slot := range a.pending {
			if now.Sub(slot) > reservationTTL {
				delete(a.pending, k)
			}
		}
		if len(a.pending) == 0 && now.Sub(a.last) > time.Second && (len(a.slots) == 0 || now.Sub(a.slots[len(a.slots)-1]) > time.Second) {
			delete(l.accts, id)
		}
	}
}

// accounts reports how many accounts the limiter tracks (for tests).
func (l *RateLimiter) accounts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.accts)
}

// SinkRecord is one line the mock channel's sink receives per sent message.
type SinkRecord struct {
	EventID          uuid.UUID `json:"event_id"`
	DedupeKey        string    `json:"dedupe_key"`
	TenantID         uuid.UUID `json:"tenant_id"`
	ChannelAccountID uuid.UUID `json:"channel_account_id"`
	ConversationRef  string    `json:"conversation_ref"`
	Text             string    `json:"text"`
	SentAt           time.Time `json:"sent_at"`
}

type messageOutPayload struct {
	ConversationRef string `json:"conversation_ref"`
	Text            string `json:"text"`
}

// Outbound sends message.out events to the mock channel — a JSON-lines sink —
// throttled per channel account. Delivery is at-least-once: the send happens
// before the job's completion commits, so a crash or a failed commit in between
// sends the message again on retry. Sink records carry the event's dedupe key so
// a receiver (the simulator) can tell; real channels offer no idempotency key,
// so this window is inherent to any sender.
type Outbound struct {
	limiter *RateLimiter
	clock   Clock

	mu   sync.Mutex
	sink io.Writer
}

// NewOutbound writes sent messages to sink, one JSON object per line.
func NewOutbound(sink io.Writer, limiter *RateLimiter, clock Clock) *Outbound {
	return &Outbound{sink: sink, limiter: limiter, clock: clock}
}

// Handle is the queue.Handler for message.out jobs.
func (o *Outbound) Handle(ctx context.Context, tx pgx.Tx, j queue.Job) error {
	var ev event
	if err := json.Unmarshal(j.Payload, &ev); err != nil {
		return fmt.Errorf("decode message.out: %w", err)
	}
	if ev.SchemaVersion != 1 || ev.Type != KindMessageOut {
		return fmt.Errorf("unsupported event %q v%d", ev.Type, ev.SchemaVersion)
	}
	if ev.TenantID != j.TenantID {
		return fmt.Errorf("event tenant %s does not match job tenant %s", ev.TenantID, j.TenantID)
	}
	var p messageOutPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return fmt.Errorf("decode message.out payload: %w", err)
	}
	// Send only through an account of the job's own tenant (tx is scoped to it).
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channel_accounts WHERE tenant_id = $1 AND id = $2)`, j.TenantID, ev.ChannelAccountID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("channel account %s is not the tenant's", ev.ChannelAccountID)
	}
	if p.ConversationRef == "" || p.Text == "" {
		return errors.New("message.out without conversation_ref or text")
	}
	// Over the account's budget: run again at the slot reserved for this event,
	// without counting an attempt or holding up other accounts' sends.
	if wait := o.limiter.Reserve(ev.ChannelAccountID, ev.EventID.String()); wait > 0 {
		return queue.Snooze(wait)
	}
	line, err := json.Marshal(SinkRecord{
		EventID:          ev.EventID,
		DedupeKey:        ev.DedupeKey,
		TenantID:         ev.TenantID,
		ChannelAccountID: ev.ChannelAccountID,
		ConversationRef:  p.ConversationRef,
		Text:             p.Text,
		SentAt:           o.clock.Now().UTC(),
	})
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	_, err = o.sink.Write(append(line, '\n'))
	return err
}
