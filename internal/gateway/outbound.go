package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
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
// Callers that have to wait queue per account in arrival order and keep their
// place while they keep coming back (key names the caller, e.g. its job id).
// When a window has room for r more sends, the first r callers in line may
// send; a newcomer never goes ahead of a caller already waiting, so none
// starves. Within one window those r may send in any order (as concurrent
// consumers would). A caller that does not come back within waiterGrace of the
// time it was given is presumed gone and loses its place (it rejoins at the
// back), so a vanished job holds up the line for waiterGrace at most. The limit
// is enforced on the recorded sends.
type RateLimiter struct {
	perSecond int
	clock     Clock

	mu        sync.Mutex
	accts     map[uuid.UUID]*acctLimit
	lastSweep time.Time
}

type acctLimit struct {
	sent []time.Time // the last perSecond sends, ascending
	line []waiter    // callers waiting, in arrival order
	last time.Time   // last Reserve call
}

type waiter struct {
	key string
	due time.Time // when it was told to come back
}

// waiterGrace is how late a waiter may come back (queue poll delay, busy
// consumers) before it loses its place in line. Fixed, not scaled by the wait:
// lateness does not grow with the wait, and a vanished waiter far back in a long
// line must not hold the line for as long as it had waited.
const waiterGrace = 10 * time.Second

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
		a = &acctLimit{}
		l.accts[account] = a
	}
	a.last = now
	a.expire(now)
	room := l.room(a.sent, now)
	pos := slices.IndexFunc(a.line, func(w waiter) bool { return w.key == key })
	if pos < 0 {
		if len(a.line) == 0 && room > 0 {
			a.sent = l.push(a.sent, now)
			return 0
		}
		a.line = append(a.line, waiter{key: key})
		pos = len(a.line) - 1
	}
	if pos < room {
		a.line = slices.Delete(a.line, pos, pos+1)
		a.sent = l.push(a.sent, now)
		return 0
	}
	at := l.turn(a.sent, now, room, pos)
	wait = at.Sub(now)
	a.line[pos].due = at
	return wait
}

// room is how many more sends the window ending now allows.
func (l *RateLimiter) room(sent []time.Time, now time.Time) int {
	n := 0
	for _, t := range sent {
		if t.Add(time.Second).After(now) {
			n++
		}
	}
	return l.perSecond - n
}

// turn is when the caller at pos in line (pos >= room) may send, if those ahead
// send at their turns: the window's sends and the room left now repeat each
// second, one per place in line.
func (l *RateLimiter) turn(sent []time.Time, now time.Time, room, pos int) time.Time {
	in := sent[len(sent)-(l.perSecond-room):] // the sends still in the window
	m := len(in) + pos
	base := now
	if i := m % l.perSecond; i < len(in) {
		base = in[i]
	}
	return base.Add(time.Duration(m/l.perSecond) * time.Second)
}

// push appends t, keeping the last perSecond entries.
func (l *RateLimiter) push(log []time.Time, t time.Time) []time.Time {
	log = append(log, t)
	if len(log) > l.perSecond {
		log = append(log[:0], log[len(log)-l.perSecond:]...)
	}
	return log
}

// expire drops waiters that stopped coming back.
func (a *acctLimit) expire(now time.Time) {
	a.line = slices.DeleteFunc(a.line, func(w waiter) bool { return now.After(w.due.Add(waiterGrace)) })
}

// sweep, at most once a minute, forgets accounts with nobody in line that have
// been idle past their window, so state does not grow with every account seen.
func (l *RateLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for id, a := range l.accts {
		if a.expire(now); len(a.line) == 0 && now.Sub(a.last) > time.Second {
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
	// Over the account's budget: run again at this job's turn in the account's
	// line, without counting an attempt or holding up other accounts' sends.
	if wait := o.limiter.Reserve(ev.ChannelAccountID, strconv.FormatInt(j.ID, 10)); wait > 0 {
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
