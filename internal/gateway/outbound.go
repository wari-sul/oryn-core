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
// one-second window: a sliding log of each account's last perSecond send times.
// It never blocks — a caller over budget is told how long to wait, so one busy
// account cannot hold up the others.
type RateLimiter struct {
	perSecond int
	clock     Clock

	mu        sync.Mutex
	sent      map[uuid.UUID][]time.Time // per account, oldest first, at most perSecond
	lastSweep time.Time
}

// NewRateLimiter returns a limiter of perSecond (>= 1) sends per account.
func NewRateLimiter(perSecond int, clock Clock) *RateLimiter {
	if perSecond < 1 {
		panic("gateway: rate limit must be at least 1 per second")
	}
	return &RateLimiter{perSecond: perSecond, clock: clock, sent: map[uuid.UUID][]time.Time{}}
}

// Reserve takes a send slot for account if one is free now (wait = 0), or
// returns how long until one frees up, taking nothing.
func (l *RateLimiter) Reserve(account uuid.UUID) (wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	l.sweep(now)
	log := l.sent[account]
	if len(log) < l.perSecond {
		l.sent[account] = append(log, now)
		return 0
	}
	// Full: the oldest send must leave the window first.
	if wait := log[0].Add(time.Second).Sub(now); wait > 0 {
		return wait
	}
	l.sent[account] = append(log[1:], now)
	return 0
}

// sweep forgets accounts idle for over a second, at most once a minute, so the
// log does not grow with every account ever seen.
func (l *RateLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for a, log := range l.sent {
		if now.Sub(log[len(log)-1]) > time.Second {
			delete(l.sent, a)
		}
	}
}

// accounts reports how many accounts the limiter tracks (for tests).
func (l *RateLimiter) accounts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.sent)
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
	// Over the account's budget: run again when a slot frees up, without
	// counting an attempt or holding up other accounts' sends.
	if wait := o.limiter.Reserve(ev.ChannelAccountID); wait > 0 {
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
