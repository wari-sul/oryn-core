package obs

import (
	"math"
	"strings"
	"testing"
)

func TestHistogramExposition(t *testing.T) {
	r := NewRegistry()
	h := r.NewHistogram("ack_seconds", "ACK latency.", []float64{.01, .1, 1})
	for _, v := range []float64{.005, .01, .05, .5, 2} {
		h.Observe(v)
	}
	c := r.NewCounterVec("requests_total", "Requests.", "outcome")
	c.Inc("queued")
	c.Inc("queued")
	c.Inc("rejected")
	var b strings.Builder
	r.Write(&b)
	want := `# HELP ack_seconds ACK latency.
# TYPE ack_seconds histogram
ack_seconds_bucket{le="0.01"} 2
ack_seconds_bucket{le="0.1"} 3
ack_seconds_bucket{le="1"} 4
ack_seconds_bucket{le="+Inf"} 5
ack_seconds_sum 2.565
ack_seconds_count 5
# HELP requests_total Requests.
# TYPE requests_total counter
requests_total{outcome="queued"} 2
requests_total{outcome="rejected"} 1
`
	if b.String() != want {
		t.Errorf("exposition:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestHistogramQuantile(t *testing.T) {
	h := NewRegistry().NewHistogram("x", "x", []float64{.01, .1, 1})
	if q := h.Quantile(.99); q != 0 {
		t.Errorf("empty p99 = %v, want 0", q)
	}
	for range 98 {
		h.Observe(.005)
	}
	h.Observe(.05)
	h.Observe(.5)
	if q := h.Quantile(.98); q != .01 {
		t.Errorf("p98 = %v, want 0.01", q)
	}
	if q := h.Quantile(.99); q != .1 {
		t.Errorf("p99 = %v, want 0.1", q)
	}
	if q := h.Quantile(1); q != 1 {
		t.Errorf("p100 = %v, want 1", q)
	}
	h.Observe(5)
	if q := h.Quantile(1); !math.IsInf(q, 1) {
		t.Errorf("p100 with overflow = %v, want +Inf", q)
	}
}

func TestDuplicateMetricPanics(t *testing.T) {
	r := NewRegistry()
	r.NewHistogram("x", "x", DefaultLatencyBuckets)
	defer func() {
		if recover() == nil {
			t.Error("duplicate registration did not panic")
		}
	}()
	r.NewCounterVec("x", "x", "l")
}
