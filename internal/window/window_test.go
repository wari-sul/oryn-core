package window_test

import (
	"testing"
	"time"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/window"
)

var last = time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)

func TestDefaultIs24Hours(t *testing.T) {
	if window.Default != 24*time.Hour {
		t.Fatalf("Default = %s", window.Default)
	}
}

func TestOpenAndRemainingAtTheBoundary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		since         time.Duration
		open          bool
		wantRemaining time.Duration
	}{
		{"just written", 0, true, 24 * time.Hour},
		{"23h59m", 23*time.Hour + 59*time.Minute, true, time.Minute},
		{"23h59m59s", 23*time.Hour + 59*time.Minute + 59*time.Second, true, time.Second},
		{"exactly 24h is closed", 24 * time.Hour, false, 0},
		{"24h01m", 24*time.Hour + time.Minute, false, 0},
		{"days later", 72 * time.Hour, false, 0},
	} {
		now := last.Add(tc.since)
		if got := window.Open(last, now, window.Default); got != tc.open {
			t.Errorf("%s: Open = %v, want %v", tc.name, got, tc.open)
		}
		if got := window.Remaining(last, now, window.Default); got != tc.wantRemaining {
			t.Errorf("%s: Remaining = %s, want %s", tc.name, got, tc.wantRemaining)
		}
	}
}

func TestConfigurableWindow(t *testing.T) {
	d := 10 * time.Minute // tests shorten the window (T10)
	if !window.Open(last, last.Add(9*time.Minute), d) || window.Open(last, last.Add(10*time.Minute), d) {
		t.Fatal("a 10 minute window must be open at 9m and closed at 10m")
	}
}

func TestDegenerateInputsAreClosed(t *testing.T) {
	now := last.Add(time.Hour)
	for name, ok := range map[string]bool{
		"never wrote":        window.Open(time.Time{}, now, window.Default),
		"zero window":        window.Open(last, now, 0),
		"negative window":    window.Open(last, now, -time.Hour),
		"inbound in future":  window.Open(now, last, window.Default),
		"remaining positive": window.Remaining(time.Time{}, now, window.Default) > 0,
	} {
		if ok {
			t.Errorf("%s: want closed", name)
		}
	}
}
