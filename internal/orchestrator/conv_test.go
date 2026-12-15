package orchestrator_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	o "github.com/wari-sul/orphis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

// hashtextCollisionPair returns two distinct strings from the series defined
// by txtExpr (which may reference the generate_series column i) that collide
// under Postgres's 32-bit hashtext but differ under the 64-bit
// hashtextextended. Searching at test time (300k candidates: a collision is
// near-certain by the birthday bound) keeps the pair valid even if a future
// Postgres changes its hash functions, instead of hardcoding one pair.
func hashtextCollisionPair(t *testing.T, e env, txtExpr string) (string, string) {
	t.Helper()
	q := fmt.Sprintf(`
		WITH c AS (
			SELECT txt, hashtext(txt) AS h32, hashtextextended(txt, 0) AS h64
			FROM (SELECT %s AS txt FROM generate_series(0, 300000) i) s
		), dup AS (
			SELECT h32 FROM c GROUP BY h32 HAVING count(*) > 1 LIMIT 1
		)
		SELECT a.txt, b.txt
		FROM c a
		JOIN c b ON b.h32 = a.h32 AND b.txt > a.txt AND b.h64 <> a.h64
		WHERE a.h32 = (SELECT h32 FROM dup)
		LIMIT 1`, txtExpr)
	var a, b string
	if err := e.pool.QueryRow(e.ctx, q).Scan(&a, &b); err != nil {
		t.Fatalf("find a 32-bit hashtext collision pair: %v", err)
	}
	// Prove the premise explicitly, so a failure reads as "the pair is not a
	// collision pair" rather than a lock misbehaving downstream.
	var h32a, h32b int32
	var h64a, h64b int64
	if err := e.pool.QueryRow(e.ctx,
		`SELECT hashtext($1), hashtextextended($1, 0), hashtext($2), hashtextextended($2, 0)`,
		a, b).Scan(&h32a, &h64a, &h32b, &h64b); err != nil {
		t.Fatalf("check collision pair hashes: %v", err)
	}
	if h32a != h32b || h64a == h64b {
		t.Fatalf("pair %q / %q: hashtext = %d/%d, hashtextextended = %d/%d — want equal 32-bit, differing 64-bit",
			a, b, h32a, h32b, h64a, h64b)
	}
	return a, b
}

// holdExtendedLock takes the 64-bit advisory lock for key in a transaction
// held open until the test ends.
func holdExtendedLock(t *testing.T, e env, key string) {
	t.Helper()
	hold, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Rollback(context.Background()) })
	if _, err := hold.Exec(e.ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, key); err != nil {
		t.Fatal(err)
	}
}

// TestTryLockKeyIs64Bit (issue #70, AUDIT §16 F12): two conversation ids that
// collide under the old 32-bit hashtext must not block each other — only the
// same conversation's 64-bit key excludes. A 32-bit key would make TryLock
// for the second id report the first id's held lock (a spurious snooze).
func TestTryLockKeyIs64Bit(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		a, b := hashtextCollisionPair(t, e,
			`format('00000000-0000-4000-8000-%s', lpad(i::text, 12, '0'))`)
		idA, idB := uuid.MustParse(a), uuid.MustParse(b)

		holdExtendedLock(t, e, a)

		// Each attempt runs in its own transaction (rolled back before the
		// next), so a lock the attempt itself took cannot mask the holder's.
		tryLockInFreshTx := func(id uuid.UUID) bool {
			tx, err := e.pool.Begin(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			got, err := o.TryLock(e.ctx, tx, id)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		if got := tryLockInFreshTx(idB); !got {
			t.Errorf("TryLock(%s) = false while %s's lock is held: the two ids collide at 32-bit but must differ at 64-bit", idB, idA)
		}
		if got := tryLockInFreshTx(idA); got {
			t.Errorf("TryLock(%s) = true while its own lock is held in another transaction, want false", idA)
		}
	})
}

// TestCustomerIdentityLockKeyIs64Bit (issue #70, AUDIT §16 F12): the
// customer-identity lock in ensureConversation must likewise key on 64 bits:
// an identity colliding with a held one at 32-bit must proceed at once, while
// the held identity itself must wait (and surface the wait as an error once
// its context expires).
func TestCustomerIdentityLockKeyIs64Bit(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		prefix := chanA.String() + ":"
		ia, ib := hashtextCollisionPair(t, e, fmt.Sprintf(`'%spsid-collision-' || i::text`, prefix))
		extA, okA := strings.CutPrefix(ia, prefix)
		extB, okB := strings.CutPrefix(ib, prefix)
		if !okA || !okB {
			t.Fatalf("collision pair %q / %q does not carry the %q identity prefix", ia, ib, prefix)
		}

		holdExtendedLock(t, e, ia)

		// The colliding identity must not wait on the held lock. The timeout
		// bounds the failure mode (a 32-bit key WOULD wait) to seconds. Its
		// transaction COMMITS before the held-identity attempt below, so the
		// lock it took is released and cannot be what makes that attempt wait.
		txB, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer txB.Rollback(context.Background())
		if err := store.WithTenant(e.ctx, txB, tenantA); err != nil {
			t.Fatal(err)
		}
		ctxB, cancelB := context.WithTimeout(e.ctx, 5*time.Second)
		_, created, err := o.EnsureCustomerAndConversation(ctxB, txB,
			tenantA, chanA, extB, nil, time.Now())
		cancelB()
		if err != nil {
			t.Fatalf("ensure colliding identity %q: %v — it must not block on %q's lock", extB, err, extA)
		}
		if !created {
			t.Errorf("ensure colliding identity %q: created = false, want a fresh conversation", extB)
		}
		if err := txB.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}

		// The held identity itself must wait: with a short deadline the
		// blocking advisory lock surfaces as that deadline expiring — only
		// DeadlineExceeded passes, so an unrelated DB error cannot satisfy
		// this assertion by accident.
		ctxA, cancelA := context.WithTimeout(e.ctx, 2*time.Second)
		_, _, err = o.EnsureCustomerAndConversation(ctxA, scopedTx(t, e, tenantA),
			tenantA, chanA, extA, nil, time.Now())
		cancelA()
		if err == nil {
			t.Errorf("ensure held identity %q succeeded while its lock is held elsewhere, want it to wait", extA)
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ensure held identity %q: err = %v, want context.DeadlineExceeded from waiting on its held lock", extA, err)
		}
	})
}
