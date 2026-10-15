package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
)

// Clock is the time source of the rate limiter (injectable for tests).
type Clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx is done.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// RealClock is the wall clock.
var RealClock Clock = realClock{}

// RateLimiter allows at most PerSecond sends per channel account in any
// one-second window: a sliding log of each account's last PerSecond send times.
type RateLimiter struct {
	perSecond int
	clock     Clock

	mu   sync.Mutex
	sent map[uuid.UUID][]time.Time // per account, oldest first, at most perSecond
}

// NewRateLimiter returns a limiter of perSecond (>= 1) sends per account.
func NewRateLimiter(perSecond int, clock Clock) *RateLimiter {
	if perSecond < 1 {
		panic("gateway: rate limit must be at least 1 per second")
	}
	return &RateLimiter{perSecond: perSecond, clock: clock, sent: map[uuid.UUID][]time.Time{}}
}

// Wait blocks until account may send, then records the send. It returns
// ctx's error if ctx ends first (and records nothing).
func (l *RateLimiter) Wait(ctx context.Context, account uuid.UUID) error {
	for {
		l.mu.Lock()
		now := l.clock.Now()
		log := l.sent[account]
		if len(log) < l.perSecond {
			l.sent[account] = append(log, now)
			l.mu.Unlock()
			return nil
		}
		// Full: the oldest send must leave the window first.
		wait := log[0].Add(time.Second).Sub(now)
		if wait <= 0 {
			l.sent[account] = append(log[1:], now)
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		if err := l.clock.Sleep(ctx, wait); err != nil {
			return err
		}
	}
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
// throttled per channel account. A job may run again after a crash between the
// send and the job's completion (at-least-once); sink records carry the event's
// dedupe key so a receiver can tell.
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
	if err := o.limiter.Wait(ctx, ev.ChannelAccountID); err != nil {
		return err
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
