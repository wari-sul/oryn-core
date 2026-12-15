package orchestrator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wari-sul/orphis-agent-v2-backend/fixtures"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	o "github.com/wari-sul/orphis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

var (
	tenantA = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	tenantB = uuid.MustParse("b0000000-0000-4000-8000-000000000002")
	chanA   = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")
	chanB   = uuid.MustParse("b0000000-0000-4000-8000-000000000c01")
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeClock is the injected debounce clock; tests step it by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// redisFor returns a client for REDIS_URL (the compose service by default). An
// unreachable Redis is a test failure, never a skip (storetest's rule).
func redisFor(t *testing.T) *redis.Client {
	t.Helper()
	url := "redis://localhost:6379"
	if u := os.Getenv("REDIS_URL"); u != "" {
		url = u
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse REDIS_URL %q: %v", url, err)
	}
	c := redis.NewClient(opts)
	t.Cleanup(func() { c.Close() })
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(pingCtx).Err(); err != nil {
		t.Fatalf("orchestrator test: cannot reach Redis at %s (run `make up`): %v", url, err)
	}
	return c
}

type env struct {
	ctx  context.Context
	pool *pgxpool.Pool
}

func newEnv(t *testing.T, owner storetest.Owner) env {
	t.Helper()
	ctx := context.Background()
	d := storetest.NewDB(t, owner)
	conn, err := pgx.Connect(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	f, err := store.ParseFixture(fixtures.CatalogSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Seed(ctx, conn, f); err != nil {
		t.Fatal(err)
	}
	pool, err := store.NewPool(ctx, d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return env{ctx: ctx, pool: pool}
}

// eachOwner runs fn once per owner model (superuser dev/CI, non-superuser prod).
func eachOwner(t *testing.T, fn func(t *testing.T, e env)) {
	for _, o := range storetest.Owners() {
		t.Run(string(o), func(t *testing.T) { fn(t, newEnv(t, o)) })
	}
}

// scopedTx opens a tenant-scoped transaction on the pool: the shape every
// orchestrator write runs under (the queue adds the job row lock on top).
func scopedTx(t *testing.T, e env, tenant uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(context.Background()) })
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	return tx
}

// mallStates is the §7.3 frozen list, in machine order (§7.3's main path and
// branch order — not the alphabetical/CHECK layout of the DDL).
var mallStates = []string{
	"new", "greeting", "product_lookup", "variant_select", "availability",
	"checkout_collect", "order_committed", "payment_route", "awaiting_verification", "confirmed",
	"sold_out", "waitlist_offer", "closed_soldout", "escalated", "closed_timeout",
}

func TestStateMachineFrozenNames(t *testing.T) {
	states := o.States()
	if len(states) != 15 {
		t.Fatalf("orchestrator.States() has %d names, §7.3 has 15", len(states))
	}
	for i, s := range states {
		if string(s) != mallStates[i] {
			t.Errorf("state[%d] = %q, want %q — §7.3 names are frozen", i, s, mallStates[i])
		}
	}
	terminal := o.TerminalStates()
	for _, s := range o.States() {
		wantTerminal := slices.Contains([]o.State{o.StateConfirmed, o.StateClosedSoldout, o.StateEscalated, o.StateClosedTimeout}, s)
		if terminal[s] != wantTerminal {
			t.Errorf("%s: terminal = %v, want %v", s, terminal[s], wantTerminal)
		}
	}
}

// table is the §7.3 transition table spelled out here — an independent source
// for the coverage test. The machine's map must match it row for row; every
// other (state, event) pair is illegal and Apply must refuse it.
type row struct {
	from o.State
	ev   o.Event
	to   o.State
}

func table(t *testing.T) []row {
	t.Helper()
	rows := []row{
		// Main path: new → greeting → product_lookup → variant_select →
		// availability → checkout_collect → order_committed → payment_route →
		// awaiting_verification → confirmed.
		{o.StateNew, o.EventGreeted, o.StateGreeting},
		{o.StateGreeting, o.EventProductFound, o.StateProductLookup},
		{o.StateProductLookup, o.EventVariantSelected, o.StateVariantSelect},
		{o.StateVariantSelect, o.EventInStock, o.StateAvailability},
		{o.StateVariantSelect, o.EventOutOfStock, o.StateSoldOut},
		{o.StateAvailability, o.EventCheckoutCollected, o.StateCheckoutCollect},
		{o.StateCheckoutCollect, o.EventOrderCommitted, o.StateOrderCommitted},
		{o.StateOrderCommitted, o.EventPaymentRouteNone, o.StateConfirmed},
		{o.StateOrderCommitted, o.EventPaymentRoutePrepay, o.StateAwaitingVerification},
		{o.StateAwaitingVerification, o.EventPaymentConfirmed, o.StateConfirmed},
		{o.StateAwaitingVerification, o.EventPaymentRejected, o.StateClosedTimeout}, // T10
		// Sold-out branch: sold_out → waitlist_offer → closed_soldout.
		{o.StateSoldOut, o.EventWaitlistJoined, o.StateWaitlistOffer},
		{o.StateWaitlistOffer, o.EventTimeout, o.StateClosedSoldout},
	}
	// Scheduled rows: escalated from every non-terminal state; closed_timeout
	// from every non-terminal state but the waitlist offer, who expires into
	// closed_soldout above. Terminal states take no events at all.
	for _, s := range o.States() {
		switch s {
		case o.StateConfirmed, o.StateClosedSoldout, o.StateEscalated, o.StateClosedTimeout:
			continue
		case o.StateWaitlistOffer:
			rows = append(rows, row{s, o.EventEscalate, o.StateEscalated})
		default:
			rows = append(rows, row{s, o.EventEscalate, o.StateEscalated}, row{s, o.EventTimeout, o.StateClosedTimeout})
		}
	}
	return rows
}

func TestStateMachineCoverage(t *testing.T) {
	allEvents := []o.Event{
		o.EventGreeted, o.EventProductFound, o.EventVariantSelected, o.EventInStock,
		o.EventOutOfStock, o.EventCheckoutCollected, o.EventOrderCommitted,
		o.EventPaymentRouteNone, o.EventPaymentRoutePrepay, o.EventPaymentConfirmed,
		o.EventPaymentRejected, // T10
		o.EventEscalate, o.EventTimeout, o.EventWaitlistJoined,
	}
	want := map[o.State]map[o.Event]o.State{}
	for _, s := range o.States() {
		want[s] = map[o.Event]o.State{}
	}
	for _, r := range table(t) {
		if _, dup := want[r.from][r.ev]; dup {
			t.Fatalf("table rows duplicate (%s, %s)", r.from, r.ev)
		}
		want[r.from][r.ev] = r.to
	}
	states := o.States()
	for _, s := range states {
		for _, ev := range allEvents {
			if to, ok := want[s][ev]; ok {
				got, err := o.Apply(s, ev)
				if err != nil || got != to {
					t.Errorf("Apply(%s, %s) = (%s, %v), want %s", s, ev, got, err, to)
				}
				if !o.Valid(s, ev) {
					t.Errorf("Valid(%s, %s) = false for a legal row", s, ev)
				}
			} else if got, err := o.Apply(s, ev); err == nil {
				t.Errorf("Apply(%s, %s) = %s but must be illegal", s, ev, got)
			}
		}
	}
}

func TestIllegalTransitionReturnsError(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Machine level: the event is invalid in 'new'; neither the table nor
		// the returned state changes.
		to, err := o.Apply(o.StateNew, o.EventPaymentConfirmed)
		if err == nil {
			t.Fatal("Apply(new, payment_confirmed) succeeded, want an illegal transition")
		}
		var terr *o.TransitionError
		if !errors.As(err, &terr) || terr.From != o.StateNew || terr.Event != o.EventPaymentConfirmed {
			t.Fatalf("error %v (%T), want *orchestrator.TransitionError naming from+event", err, err)
		}
		if to != o.StateNew {
			t.Errorf("illegal Apply returned state %q, want the state untouched", to)
		}
		if o.Valid(o.StateNew, o.EventPaymentConfirmed) {
			t.Error("Valid(new, payment_confirmed) = true")
		}

		// Persistence level: an illegal attempt writes nothing.
		tx := scopedTx(t, e, tenantA)
		t.Cleanup(func() { tx.Rollback(context.Background()) })
		convID, _, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, "psid-illegal", nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		conv, err := o.LoadForUpdate(e.ctx, tx, tenantA, convID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Apply(conv.StateName, o.EventPaymentConfirmed); err == nil {
			t.Fatal("DB state allowed payment_confirmed from 'new'")
		}
		after, err := o.Load(e.ctx, tx, tenantA, conv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.StateName != o.StateNew || after.Version != 0 {
			t.Errorf("illegal attempt changed the row: state=%s version=%d", after.StateName, after.Version)
		}
	})
}

// TestOptimisticVersionCheck: two concurrent updates to one conversation row —
// the version check lets exactly one through and refuses the other with
// ErrVersionConflict (nothing written).
func TestOptimisticVersionCheck(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID := convOf(t, e, tenantA, chanA, "psid-version")

		// B reads the version non-locking (the turn-logic's fast path), then
		// stalls while A's committed write moves the row: B's save then names
		// a stale version and must match nothing.
		bLoaded := make(chan int32, 1)
		aCommitted := make(chan struct{})
		bErr := make(chan error, 1)
		stop := make(chan struct{})
		defer close(stop) // an early failure must not leave B waiting forever
		go func() {
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				bErr <- fmt.Errorf("B's transaction: %w", err)
				return
			}
			defer tx.Rollback(context.Background())
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				bErr <- fmt.Errorf("B's scope: %w", err)
				return
			}
			conv, err := o.Load(e.ctx, tx, tenantA, convID)
			if err != nil {
				bErr <- fmt.Errorf("B's read: %w", err)
				return
			}
			bLoaded <- conv.Version // read committed BEFORE A writes
			select {
			case <-aCommitted:
			case <-stop:
				return
			}
			bErr <- o.Save(e.ctx, tx, tenantA, convID, o.StateClosedSoldout, []byte(`{"b":1}`), conv.Version, time.Now())
		}()
		var expected int32
		select {
		case expected = <-bLoaded:
		case err := <-bErr:
			t.Fatalf("B's setup: %v", err)
		}
		if expected != 0 {
			t.Fatalf("fresh conversation version = %d, want 0", expected)
		}

		// A takes the row lock and saves: version 0 → 1.
		txA := scopedTx(t, e, tenantA)
		t.Cleanup(func() { txA.Rollback(context.Background()) })
		convA, err := o.LoadForUpdate(e.ctx, txA, tenantA, convID)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Save(e.ctx, txA, tenantA, convID, o.StateGreeting, convA.State, convA.Version, time.Now()); err != nil {
			t.Fatalf("A lost the save it held the row lock for: %v", err)
		}
		if err := txA.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		close(aCommitted)

		// B's stale save: nothing written, conflict error.
		err = <-bErr
		if !errors.Is(err, o.ErrVersionConflict) {
			t.Fatalf("B's save error = %v, want ErrVersionConflict", err)
		}
		row, err := o.Load(e.ctx, scopedTx(t, e, tenantA), tenantA, convID)
		if err != nil {
			t.Fatal(err)
		}
		if row.Version != 1 || row.StateName != o.StateGreeting {
			t.Errorf("row after conflict = (state %s, version %d), want exactly A's write", row.StateName, row.Version)
		}

		// And the winner's formula repeats cleanly: A's own re-save with the
		// fresh version succeeds and bumps again.
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
			t.Fatal(err)
		}
		fresh, err := o.LoadForUpdate(e.ctx, tx, tenantA, convID)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Save(e.ctx, tx, tenantA, convID, o.StateProductLookup, fresh.State, fresh.Version, time.Now()); err != nil {
			t.Errorf("conflict-free re-save failed: %v", err)
		}
	})
}

// TestFirstInboundHook covers §5: customer upsert (DO NOTHING then re-select),
// the open-conversation rule, and a fresh conversation after a terminal state.
func TestFirstInboundHook(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-" + uuid.NewString()
		tx := scopedTx(t, e, tenantA)
		t.Cleanup(func() { tx.Rollback(context.Background()) })
		conv1, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !created {
			t.Fatal("first inbound must create the conversation")
		}
		conv, err := o.Load(e.ctx, tx, tenantA, conv1)
		if err != nil {
			t.Fatal(err)
		}
		if conv.StateName != o.StateNew {
			t.Errorf("new conversation state = %s, want %s", conv.StateName, o.StateNew)
		}
		if conv.Version != 0 {
			t.Errorf("new conversation version = %d, want 0", conv.Version)
		}

		// A repeat inbound on the same identity reuses the open conversation.
		conv2, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if created || conv2 != conv1 {
			t.Errorf("second inbound = (conv %s, created %v), want replay of %s/false", conv2, created, conv1)
		}

		// Same psid via another account of the same tenant is another
		// customer: the lookup names tenant and channel account explicitly —
		// platform ids are unique only per account (§7.1 A3-8). The seed has
		// one account per tenant, so the test's own second account is created
		// here (the customers FK requires the account row to exist).
		page2 := uuid.MustParse("a0000000-0000-4000-8000-000000000c02")
		if _, err := tx.Exec(e.ctx, `
			INSERT INTO channel_accounts (tenant_id, id, channel, external_id, secret_ref)
			VALUES ($1, $2, 'mock', 'test-second-page', 'env:HMAC_MOCK_SECRET')`, tenantA, page2); err != nil {
			t.Fatal(err)
		}
		convP2, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, page2, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !created || convP2 == conv1 {
			t.Errorf("same psid via another account = (conv %s, created %v), want a separate conversation", convP2, created)
		}

		// After a terminal state there is no open conversation: the next
		// inbound opens a new one (§7.4 Flow A groundwork; T9's Flow B rule).
		if err := o.Save(e.ctx, tx, tenantA, conv1, o.StateClosedTimeout, json.RawMessage(`{}`), 0, time.Now()); err != nil {
			t.Fatal(err)
		}
		conv3, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !created || conv3 == conv1 {
			t.Errorf("inbound after terminal = (conv %s, created %v), want a fresh 'new' conversation", conv3, created)
		}
	})
}

// TestNewConversationPinsConfigVersion (T15, §7.4/CONCEPT §15): a newly
// created conversation records the tenant's active config version in
// conversations.state, so every later turn reads it from the pin instead of
// chasing the latest — rules never change mid-checkout.
func TestNewConversationPinsConfigVersion(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-pin-" + uuid.NewString()
		tx := scopedTx(t, e, tenantA)
		t.Cleanup(func() { tx.Rollback(context.Background()) })
		convID, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !created {
			t.Fatal("first inbound must create the conversation")
		}
		conv, err := o.Load(e.ctx, tx, tenantA, convID)
		if err != nil {
			t.Fatal(err)
		}
		var pin struct {
			ConfigVersion int `json:"config_version"`
		}
		if err := json.Unmarshal(conv.State, &pin); err != nil {
			t.Fatalf("conversation state %s: %v", conv.State, err)
		}
		// The seed's active version (tenant_settings.version) is 1.
		if pin.ConfigVersion != 1 {
			t.Errorf("pinned config_version = %d, want the active version 1", pin.ConfigVersion)
		}

		// A bump does not disturb a running conversation: the existing open
		// conversation keeps its pin, and only a NEW one records the new
		// version.
		if _, err := tx.Exec(e.ctx, `UPDATE tenant_settings SET version = 7, config = '{}' WHERE tenant_id = $1`, tenantA); err != nil {
			t.Fatal(err)
		}
		again, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if created || again != convID {
			t.Fatalf("same psid = (conv %s, created %v), want the pinned one", again, created)
		}
	})
}

// TestFirstInboundHookConcurrent: two first messages race the identity — the
// identity's advisory lock serializes them, so exactly one customer and one
// conversation are created and both turns land on it.
func TestFirstInboundHookConcurrent(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-race-" + uuid.NewString()
		var (
			wg     sync.WaitGroup
			armed  = make(chan struct{}) // B announces it is ready to attempt
			goNow  = make(chan struct{}) // A holds the identity lock: B attempts
			ids    [2]uuid.UUID
			aErrs  [2]error
			aFound [2]bool // Ensure reported an existing open conversation
		)
		wg.Add(1)
		go func() { // B: armed first, then attempts once A holds the lock
			defer wg.Done()
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				aErrs[1] = err
				return
			}
			defer tx.Rollback(context.Background())
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				aErrs[1] = err
				return
			}
			close(armed)
			<-goNow
			convID, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
			ids[1], aFound[1], aErrs[1] = convID, !created, err
		}()
		wg.Add(1)
		go func() { // A: creates while holding the identity lock, then commits
			defer wg.Done()
			<-armed
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				aErrs[0] = err
				close(goNow) // don't leave B armed-forever on a setup error
				return
			}
			defer tx.Rollback(context.Background())
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				aErrs[0] = err
				close(goNow)
				return
			}
			convID, created, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenantA, chanA, psid, nil, time.Now())
			ids[0], aFound[0], aErrs[0] = convID, !created, err
			if err != nil {
				close(goNow)
				return
			}
			// Hold the identity lock briefly: real lock-waiter contention on
			// B's armed attempt. Then COMMIT — B's attempt replays onto this
			// transaction's committed conversation instead of its own.
			time.Sleep(50 * time.Millisecond)
			close(goNow)
			if err := tx.Commit(e.ctx); err != nil {
				aErrs[0] = err
			}
		}()
		wg.Wait()
		for i, err := range aErrs {
			if err != nil {
				t.Fatalf("goroutine %d: %v", i, err)
			}
		}
		if ids[0] != ids[1] {
			t.Fatalf("racing first inbounds created two conversations: %s and %s", ids[0], ids[1])
		}
		if aFound[0] || !aFound[1] {
			t.Errorf("racing first inbounds: created A=%v, found-existing B=%v — want exactly one creation and one replay", !aFound[0], aFound[1])
		}
		n := 0
		err := scopedTx(t, e, tenantA).QueryRow(e.ctx, `SELECT count(*) FROM customers WHERE tenant_id = $1 AND external_id = $2`, tenantA, psid).Scan(&n)
		if err != nil || n != 1 {
			t.Errorf("customers for the identity = %d (err %v), want 1", n, err)
		}
	})
}

// TestTenantIsolationBetweenCustomers: the helpers always name tenant_id and
// run under WithTenant — A's lookups never see B's rows even for identical
// external ids.
func TestTenantIsolation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-shared-" + uuid.NewString()
		tx1 := scopedTx(t, e, tenantA)
		convA, created, err := o.EnsureCustomerAndConversation(e.ctx, tx1, tenantA, chanA, psid, nil, time.Now())
		if err != nil || !created {
			t.Fatalf("tenant A first inbound: conv %s created %v err %v", convA, created, err)
		}
		// Commit: the identity's advisory lock is transaction-scoped, so a
		// later cross-transaction replay (a new job's turn) would block on it
		// forever if this transaction stayed open.
		if err := tx1.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		tx2 := scopedTx(t, e, tenantB)
		convB, created, err := o.EnsureCustomerAndConversation(e.ctx, tx2, tenantB, chanB, psid, nil, time.Now())
		if err != nil || !created {
			t.Fatalf("tenant B first inbound: conv %s created %v err %v", convB, created, err)
		}
		if convA == convB {
			t.Fatal("same psid across tenants resolved to one conversation")
		}
		if err := tx2.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		// A replaying its identity gets exactly A's conversation back.
		again, created, err := o.EnsureCustomerAndConversation(e.ctx, scopedTx(t, e, tenantA), tenantA, chanA, psid, nil, time.Now())
		if err != nil || created || again != convA {
			t.Errorf("tenant A replay = (conv %s, created %v, err %v), want %s/false/nil", again, created, err, convA)
		}
	})
}

func TestDebounceProceedsAfterDeadline(t *testing.T) {
	rdb := redisFor(t)
	conv := uuid.NewString()
	d := o.NewDebouncer(rdb, 300*time.Millisecond, newFakeClock())
	clock := d.Clock.(*fakeClock)
	base := clock.Now()

	decision, wait, err := d.Gate(context.Background(), conv, 42)
	if err != nil || decision != o.Wait {
		t.Fatalf("fresh gate = (%v, %v, %v), want Wait", decision, wait, err)
	}
	if wait.Milliseconds() != 300 {
		t.Errorf("fresh wait = %v, want 300ms (the window)", wait)
	}

	// The same job re-gates while its window is still open: still a wait, for
	// exactly what remains.
	clock.Set(base.Add(200 * time.Millisecond))
	decision, wait, err = d.Gate(context.Background(), conv, 42)
	if err != nil || decision != o.Wait || wait.Milliseconds() != 100 {
		t.Errorf("early re-gate = (%v, %v, %v), want Wait 100ms", decision, wait, err)
	}

	// Past the deadline the job proceeds rather than snoozing (acceptance 3).
	clock.Set(base.Add(400 * time.Millisecond))
	decision, wait, err = d.Gate(context.Background(), conv, 42)
	if err != nil || decision != o.Proceed {
		t.Errorf("late re-gate = (%v, %v, %v), want Proceed", decision, wait, err)
	}
}

// TestDebounceBurst: five message.in jobs for one conversation arrive 50 ms
// apart (acceptance 1). The injected clock drives the debouncer exactly as the
// consumer's requeues would: the first four are snoozed — fresh and at every
// re-gate while the batch is open — and only the last job reaches Proceed, at
// the batch's last message's deadline (the reply clock of §8.7).
func TestDebounceBurst(t *testing.T) {
	rdb := redisFor(t)
	conv := uuid.NewString()
	d := o.NewDebouncer(rdb, 300*time.Millisecond, newFakeClock())
	ctx := context.Background()
	clock := d.Clock.(*fakeClock)
	base := clock.Now()

	// The five jobs arrive 50 ms apart and register fresh: each waits out its
	// own whole window (a first registration at its own arrival stamp — the
	// reply clock of §8.7 tightens only when a LATER message's deadline gets
	// in front, exercised at the re-gates below).
	for i, offset := range []time.Duration{0, 50 * time.Millisecond, 100 * time.Millisecond, 150 * time.Millisecond, 200 * time.Millisecond} {
		clock.Set(base.Add(offset))
		decision, remaining, err := d.Gate(ctx, conv, int64(i+1))
		if err != nil || decision != o.Wait || remaining.Milliseconds() != 300 {
			t.Errorf("job %d at +%dms = (%v, %v, %v), want Wait 300ms (the fresh window)",
				i+1, offset.Milliseconds(), decision, remaining, err)
		}
	}

	// Each job's own deadline arrives while the newest deadline (+500) is
	// still ahead: the first four stay snoozed, waiting for the batch's last
	// message.
	freshGates := []struct {
		job  int64
		at   time.Duration // when the requeue comes due
		wait time.Duration // snooze the gate answers with
	}{
		{1, 300 * time.Millisecond, 200 * time.Millisecond}, {2, 350 * time.Millisecond, 150 * time.Millisecond},
		{3, 400 * time.Millisecond, 100 * time.Millisecond}, {4, 450 * time.Millisecond, 50 * time.Millisecond},
	}
	for _, g := range freshGates {
		clock.Set(base.Add(g.at))
		decision, remaining, err := d.Gate(ctx, conv, g.job)
		if err != nil || decision != o.Wait {
			t.Errorf("job %d at +%dms = (%v, %v, %v), want Wait", g.job, g.at.Milliseconds(), decision, remaining, err)
			continue
		}
		if remaining.Milliseconds() != g.wait.Milliseconds() {
			t.Errorf("job %d at +%dms snoozed %v, want %v (the newest deadline's remainder)", g.job, g.at.Milliseconds(), remaining, g.wait)
		}
	}

	// The last job's deadline arrives: it proceeds — the batch's single turn.
	clock.Set(base.Add(500 * time.Millisecond))
	decision, remaining, err := d.Gate(ctx, conv, 5)
	if err != nil || decision != o.Proceed || remaining != 0 {
		t.Errorf("last job at +500ms = (%v, %v, %v), want Proceed", decision, remaining, err)
	}

	// The absorbed four then proceed newest-first, once the deadlines newer
	// than theirs are gone (absorption itself decides nothing here: it is the
	// handler's state check that keeps the turn unique).
	absorbed := []struct {
		job int64
		at  time.Duration
	}{
		{4, 510 * time.Millisecond}, {3, 510 * time.Millisecond},
		{2, 520 * time.Millisecond}, {1, 520 * time.Millisecond},
	}
	for _, a := range absorbed {
		clock.Set(base.Add(a.at))
		decision, remaining, err := d.Gate(ctx, conv, a.job)
		if err != nil || decision != o.Proceed {
			t.Errorf("absorbed job %d at +%dms = (%v, %+v, %+v), want Proceed", a.job, a.at.Milliseconds(), decision, remaining, err)
		}
	}
}

// TestDebounceIsolationTwoConversations: gating A never affects B — separate
// keys, separate deadlines (acceptance 2's debounce half).
func TestDebounceIsolationTwoConversations(t *testing.T) {
	rdb := redisFor(t)
	convA, convB := uuid.NewString(), uuid.NewString()
	d := o.NewDebouncer(rdb, 300*time.Millisecond, newFakeClock())
	ctx := context.Background()
	clock := d.Clock.(*fakeClock)
	base := clock.Now()

	dA, wA, err := d.Gate(ctx, convA, 1)
	if err != nil || dA != o.Wait {
		t.Fatalf("A fresh = (%v, %v, %v), want Wait", dA, wA, err)
	}
	clock.Set(base.Add(50 * time.Millisecond))
	dB, wB, err := d.Gate(ctx, convB, 2)
	if err != nil || dB != o.Wait || wB.Milliseconds() != 300 {
		t.Errorf("B fresh = (%v, %v, %v), want its own Wait 300ms", dB, wB, err)
	}
	// A closes on its own schedule; B's batch is not yet closed.
	clock.Set(base.Add(310 * time.Millisecond))
	if dA, _, err = d.Gate(ctx, convA, 1); err != nil || dA != o.Proceed {
		t.Errorf("A at 310ms = (%v, %v), want Proceed", dA, err)
	}
	clock.Set(base.Add(330 * time.Millisecond))
	if dB, _, err = d.Gate(ctx, convB, 2); err != nil || dB != o.Wait {
		t.Errorf("B at 330ms = (%v, %v), want Wait (its own deadline 350)", dB, err)
	}
	clock.Set(base.Add(351 * time.Millisecond))
	if dB, _, err = d.Gate(ctx, convB, 2); err != nil || dB != o.Proceed {
		t.Errorf("B at 351ms = (%v, %v), want Proceed", dB, err)
	}
}

// ----------------- handler + queue end-to-end -----------------

// newEvent builds one real message.in event the gateway would enqueue.
func newEvent(t *testing.T, channel uuid.UUID, tenant uuid.UUID, psid, messageID string) json.RawMessage {
	t.Helper()
	ev, err := events.New(events.TypeMessageIn, tenant, channel, events.MessageInKey("mock", channel, messageID), time.Now(),
		events.MessageIn{ConversationRef: "psid:" + psid, Text: "ki khawy?"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := events.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// enqueueEvent commits one message.in job for tenant.
func enqueueEvent(t *testing.T, e env, tenant uuid.UUID, raw json.RawMessage, dedupe string) (id int64) {
	t.Helper()
	err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		var inserted bool
		var err error
		id, inserted, err = queue.Enqueue(e.ctx, tx, tenant, events.TypeMessageIn, raw, dedupe, time.Time{})
		if err == nil && !inserted {
			err = fmt.Errorf("dedupe key %q already used", dedupe)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// consumer returns a one-worker queue consumer for e.
func consumer(t *testing.T, e env, batch int) *queue.Consumer {
	t.Helper()
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "orchestrator-test", BatchSize: batch, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// drain runs batched claims until every claimed message.in job of tenant is
// done (bounded, or the test fails rather than hang).
func drain(t *testing.T, e env, c *queue.Consumer, h queue.Handler, tenant uuid.UUID) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		if _, err := c.RunOnce(ctx, events.TypeMessageIn, h); err != nil {
			cancel()
			t.Fatalf("RunOnce: %v", err)
		}
		cancel()
		var pending int
		queryTenantRow(t, e, tenant,
			`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2 AND status <> 'done'`,
			[]any{tenant, events.TypeMessageIn}, &pending)
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("drain: %d message.in jobs did not finish", pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// queryTenantRow runs one read on a fresh tenant-scoped transaction that is
// rolled back at once: a read tx held open would pin a pool connection —
// drain's looped reads would exhaust it and stall every claim.
func queryTenantRow(t *testing.T, e env, tenant uuid.UUID, sql string, args []any, dest ...any) {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		tx.Rollback(context.Background())
		t.Fatal(err)
	}
	err = tx.QueryRow(e.ctx, sql, args...).Scan(dest...)
	tx.Rollback(context.Background()) // release the connection immediately
	if err != nil {
		t.Fatal(err)
	}
}

// convByPsid returns the conversation of (tenant, channel account, external
// id)'s customer — the row the handler created or replayed. The read runs under
// WithTenant, the way every tenant-scoped read must (the pool connects as
// orphis_app and RLS shows it nothing without the scope).
func convByPsid(t *testing.T, e env, tenant, account uuid.UUID, psid string) (uuid.UUID, o.State, int32) {
	t.Helper()
	var (
		convID  uuid.UUID
		state   string
		version int32
	)
	queryTenantRow(t, e, tenant, `
		SELECT c.id, c.state_name, c.version
		FROM conversations c
		JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
		WHERE c.tenant_id = $1 AND cu.channel_account_id = $2 AND cu.external_id = $3
		ORDER BY c.created_at, c.id`, []any{tenant, account, psid}, &convID, &state, &version)
	return convID, o.State(state), version
}

// jobsRead counts tenant's message.in jobs by status and their summed attempts.
// A done job carries one attempt per real failure plus one for its completing
// claim: snoozes refund their claim (0002/0003), so attempts == done with dead
// == 0 proves no real failure ever hit the batch.
func jobsRead(t *testing.T, e env, tenant uuid.UUID) (done, attempts, dead int64) {
	t.Helper()
	queryTenantRow(t, e, tenant, `
		SELECT
			count(*) FILTER (WHERE status = 'done'),
			coalesce(sum(attempts), 0),
			count(*) FILTER (WHERE status = 'dead')
		FROM jobs WHERE tenant_id = $1 AND kind = $2`,
		[]any{tenant, events.TypeMessageIn}, &done, &attempts, &dead)
	return done, attempts, dead
}

// jobStatus reads one job row: (status, attempts).
func jobStatus(t *testing.T, e env, tenant uuid.UUID, id int64) (string, int) {
	t.Helper()
	var status string
	var attempts int
	queryTenantRow(t, e, tenant,
		`SELECT status, attempts FROM jobs WHERE tenant_id = $1 AND id = $2`,
		[]any{tenant, id}, &status, &attempts)
	return status, attempts
}

// TestHandlerTurn: one message through the real queue — customer and
// conversation are created in the job's transaction and the T6 turn commits
// with it (acceptance 4's end-to-end half).
func TestHandlerTurn(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-turn-" + uuid.NewString()
		mid := "mid-" + uuid.NewString()
		enqueueEvent(t, e, tenantA, newEvent(t, chanA, tenantA, psid, mid), events.MessageInKey("mock", chanA, mid))

		d := o.NewDebouncer(redisFor(t), 10*time.Millisecond, nil) // tiny window: the fresh gate sleeps ~10ms only
		h := o.NewHandler(d, quiet, nil)
		drain(t, e, consumer(t, e, 1), h.HandleMessageIn, tenantA)

		done, attempts, dead := jobsRead(t, e, tenantA)
		if done != 1 || attempts != 1 || dead != 0 {
			t.Fatalf("job outcomes = (done %d, attempts %d, dead %d), want (1, 1, 0)", done, attempts, dead)
		}
		convID, state, version := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateGreeting || version != 1 {
			t.Fatalf("conversation %s = (%s, version %d), want (%s, version 1) — exactly one turn committed with the job", convID, state, version, o.StateGreeting)
		}
	})
}

// TestHandlerBurstOneTurn: five messages queuing together for one conversation
// produce exactly one turn (acceptance 1's end-to-end half): the batch's state
// check turns 'new' once and completes every re-run absorbed.
func TestHandlerBurstOneTurn(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-burst-" + uuid.NewString()
		for range 5 {
			mid := "mid-" + uuid.NewString()
			enqueueEvent(t, e, tenantA, newEvent(t, chanA, tenantA, psid, mid), events.MessageInKey("mock", chanA, mid))
		}

		d := o.NewDebouncer(redisFor(t), 10*time.Millisecond, nil)
		h := o.NewHandler(d, quiet, nil)
		drain(t, e, consumer(t, e, 1), h.HandleMessageIn, tenantA)

		done, attempts, dead := jobsRead(t, e, tenantA)
		if done != 5 || attempts != 5 || dead != 0 {
			t.Errorf("job outcomes = (done %d, attempts %d, dead %d), want (5, 5, 0)", done, attempts, dead)
		}
		if _, state, version := convByPsid(t, e, tenantA, chanA, psid); state != o.StateGreeting || version != 1 {
			t.Errorf("burst ended = (%s, version %d), want exactly one turn to (%s, version 1)", state, version, o.StateGreeting)
		}
	})
}

// convOf creates (and commits) a conversation for psid directly, so the handler
// tests can pre-arrange contention around the open, fresh 'new' row.
func convOf(t *testing.T, e env, tenant, account uuid.UUID, psid string) uuid.UUID {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	convID, _, err := o.EnsureCustomerAndConversation(e.ctx, tx, tenant, account, psid, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	return convID
}

// TestHandlerSnoozesOnLockAndWindow (§8.1): a turn never contends — a held
// conversation lock or an open debounce window snoozes the job (requeued, its
// claim's attempt refunded) and the same job's wait ends in the turn.
func TestHandlerSnoozesOnLockAndWindow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		rdb := redisFor(t)
		c := consumer(t, e, 1)

		// --- The conversation lock: with another transaction holding the
		// conversation's advisory lock, the job snoozes before the gate — no
		// debounce registration appears at all.
		psid1 := "psid-lock-" + uuid.NewString()
		convID1 := convOf(t, e, tenantA, chanA, psid1)
		mid1 := "mid-" + uuid.NewString()
		jobID1 := enqueueEvent(t, e, tenantA, newEvent(t, chanA, tenantA, psid1, mid1), events.MessageInKey("mock", chanA, mid1))
		h1 := o.NewHandler(o.NewDebouncer(rdb, 10*time.Millisecond, nil), quiet, nil)

		hold, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hold.Rollback(context.Background()) })
		var granted bool
		if err := hold.QueryRow(e.ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1::text, 0))`, convID1.String()).Scan(&granted); err != nil {
			t.Fatal(err)
		}
		if !granted {
			t.Fatal("hold tx did not take the conversation lock")
		}

		ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
		n, err := c.RunOnce(ctx, events.TypeMessageIn, h1.HandleMessageIn)
		cancel()
		if err != nil || n != 1 {
			t.Fatalf("RunOnce under a held lock = (%d, %v), want the handler run once and settled", n, err)
		}
		if status, attempts := jobStatus(t, e, tenantA, jobID1); status != "queued" || attempts != 0 {
			t.Errorf("job under a held lock = (status %s, attempts %d), want (queued, 0) — snoozed, its claim refunded", status, attempts)
		}
		if key, err := rdb.Exists(context.Background(), "orphis:debounce:"+convID1.String()).Result(); err != nil || key != 0 {
			t.Errorf("debounce key present for %s (err %v): the gate ran despite the held lock", convID1, err)
		}

		// The wait ends: the lock releases and the same job turns the row.
		if err := hold.Rollback(e.ctx); err != nil {
			t.Fatal(err)
		}
		drain(t, e, c, h1.HandleMessageIn, tenantA)
		if done, attempts, dead := jobsRead(t, e, tenantA); done != 1 || attempts != 1 || dead != 0 {
			t.Errorf("job outcomes after the lock released = (done %d, attempts %d, dead %d), want (1, 1, 0)", done, attempts, dead)
		}
		if _, state, version := convByPsid(t, e, tenantA, chanA, psid1); state != o.StateGreeting || version != 1 {
			t.Errorf("after the lock released = (%s, version %d), want (%s, version 1)", state, version, o.StateGreeting)
		}

		// --- The debounce window: a fresh message waits out the window — the
		// gate registers it in redis — and then turns the row itself.
		psid2 := "psid-window-" + uuid.NewString()
		convID2 := convOf(t, e, tenantA, chanA, psid2)
		mid2 := "mid-" + uuid.NewString()
		jobID2 := enqueueEvent(t, e, tenantA, newEvent(t, chanA, tenantA, psid2, mid2), events.MessageInKey("mock", chanA, mid2))
		h2 := o.NewHandler(o.NewDebouncer(rdb, 50*time.Millisecond, nil), quiet, nil)

		ctx, cancel = context.WithTimeout(e.ctx, 30*time.Second)
		n, err = c.RunOnce(ctx, events.TypeMessageIn, h2.HandleMessageIn)
		cancel()
		if err != nil || n != 1 {
			t.Fatalf("fresh-gate RunOnce = (%d, %v), want the handler run once and settled", n, err)
		}
		if status, attempts := jobStatus(t, e, tenantA, jobID2); status != "queued" || attempts != 0 {
			t.Errorf("job inside the window = (status %s, attempts %d), want (queued, 0)", status, attempts)
		}
		if key, err := rdb.Exists(context.Background(), "orphis:debounce:"+convID2.String()).Result(); err != nil || key == 0 {
			t.Errorf("no debounce registration for %s (err %v): the window wait did not gate", convID2, err)
		}

		drain(t, e, c, h2.HandleMessageIn, tenantA)
		if done, attempts, dead := jobsRead(t, e, tenantA); done != 2 || attempts != 2 || dead != 0 {
			t.Errorf("job outcomes after both waits = (done %d, attempts %d, dead %d), want (2, 2, 0)", done, attempts, dead)
		}
		if _, state, version := convByPsid(t, e, tenantA, chanA, psid2); state != o.StateGreeting || version != 1 {
			t.Errorf("after the window passed = (%s, version %d), want (%s, version 1)", state, version, o.StateGreeting)
		}
	})
}

// TestInterleavedConversationsSerialize: two conversations' burst jobs claimed
// by two concurrent consumers — different conversations' turns interleave
// freely while each conversation still turns exactly once (its advisory lock
// serializes, its version check guards).
func TestInterleavedConversationsSerialize(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		const perConv = 4
		psidA, psidB := "psid-ia-"+uuid.NewString(), "psid-ib-"+uuid.NewString()
		for _, psid := range []string{psidA, psidB} {
			for range perConv {
				mid := psid + ":" + uuid.NewString()
				enqueueEvent(t, e, tenantA, newEvent(t, chanA, tenantA, psid, mid), events.MessageInKey("mock", chanA, mid))
			}
		}

		d := o.NewDebouncer(redisFor(t), 10*time.Millisecond, nil)
		h := o.NewHandler(d, quiet, nil)
		c := consumer(t, e, 1)

		// Two consumers claim from the same pool at once: bursts interleave.
		deadline := time.Now().Add(30 * time.Second)
		var (
			wg     sync.WaitGroup
			mu     sync.Mutex
			runErr error
		)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
					_, err := c.RunOnce(ctx, events.TypeMessageIn, h.HandleMessageIn)
					cancel()
					if err != nil {
						mu.Lock()
						if runErr == nil {
							runErr = err
						}
						mu.Unlock()
						return
					}
					done, _, dead := jobsRead(t, e, tenantA)
					if done == 2*perConv && dead == 0 {
						return
					}
					if time.Now().After(deadline) {
						t.Errorf("interleaved drain: only %d of %d jobs settled in time (dead %d)", done, 2*perConv, dead)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
		}
		wg.Wait()
		if runErr != nil {
			t.Fatalf("consumer loop: %v", runErr)
		}

		for _, psid := range []string{psidA, psidB} {
			_, state, version := convByPsid(t, e, tenantA, chanA, psid)
			if state != o.StateGreeting || version != 1 {
				t.Errorf("conversation of %s = (%s, version %d), want (%s, version 1) — the burst turns exactly once under contention", psid, state, version, o.StateGreeting)
			}
		}
		done, attempts, dead := jobsRead(t, e, tenantA)
		if done != 2*perConv || attempts != 2*perConv || dead != 0 {
			t.Errorf("job outcomes = (done %d, attempts %d, dead %d), want (%d, %d, 0) — every job completes once, snoozes never count", done, attempts, dead, 2*perConv, 2*perConv)
		}
	})
}
