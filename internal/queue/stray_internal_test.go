package queue

import (
	"context"
	"sync"
	"testing"
	"time"
)

// strayCount must tolerate add/done racing wait (a sync.WaitGroup would not):
// round 19 — exercised under -race.
func TestStrayCountConcurrent(t *testing.T) {
	var s strayCount
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 { // waiters, some timing out
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				_ = s.wait(ctx)
				cancel()
			}
		}()
	}
	for range 4 { // strays coming and going
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 2000 {
				s.add()
				s.done()
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()

	// A waiter is released when the last stray finishes.
	s.add()
	released := make(chan error, 1)
	go func() { released <- s.wait(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	s.done()
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait was not released when the last stray finished")
	}
	if len(s.waiters) != 0 {
		t.Fatalf("%d waiters leaked", len(s.waiters))
	}
}
