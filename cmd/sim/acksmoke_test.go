package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

const scrape = `# HELP gateway_webhook_ack_seconds Time from webhook receipt to response, all outcomes.
# TYPE gateway_webhook_ack_seconds histogram
gateway_webhook_ack_seconds_bucket{le="0.005"} %s
gateway_webhook_ack_seconds_bucket{le="0.01"} %s
gateway_webhook_ack_seconds_bucket{le="0.5"} %s
gateway_webhook_ack_seconds_bucket{le="+Inf"} %s
gateway_webhook_ack_seconds_sum 1.5
gateway_webhook_ack_seconds_count %s
gateway_webhooks_total{outcome="queued"} 9
`

func histo(t *testing.T, b1, b2, b3, inf string) histogram {
	t.Helper()
	r := strings.NewReader(fill(scrape, b1, b2, b3, inf, inf))
	h, err := parseHistogram(r, ackHistogram)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func fill(s string, vals ...string) string {
	for _, v := range vals {
		s = strings.Replace(s, "%s", v, 1)
	}
	return s
}

// The smoke's p99 is taken over this run only: the delta of two scrapes.
func TestHistogramDeltaQuantile(t *testing.T) {
	before := histo(t, "90", "100", "100", "100") // earlier traffic, all fast
	after := histo(t, "90", "195", "199", "200")  // this run: 100 more, 95 ≤10ms, 4 ≤500ms, 1 slower
	d := after.minus(before)
	if d.count != 100 {
		t.Fatalf("delta count %v, want 100", d.count)
	}
	if got := d.quantile(0.95); got != 0.01 {
		t.Errorf("p95 = %v, want 0.01", got)
	}
	if got := d.quantile(0.99); got != 0.5 {
		t.Errorf("p99 = %v, want 0.5 (upper bound of its bucket)", got)
	}
	if got := d.quantile(1); !math.IsInf(got, 1) {
		t.Errorf("max = %v, want +Inf (overflow bucket)", got)
	}
}

func TestServerP99BeyondBuckets(t *testing.T) {
	before := histo(t, "0", "0", "0", "0")
	if ms, beyond := serverP99(histo(t, "90", "95", "98", "100").minus(before)); !beyond || ms != -1 {
		t.Fatalf("p99 in the overflow bucket = (%v, %v), want (-1, true)", ms, beyond)
	}
	if ms, beyond := serverP99(histo(t, "99", "100", "100", "100").minus(before)); beyond || ms != 5 {
		t.Fatalf("p99 = (%v, %v), want (5, false)", ms, beyond)
	}
}

func TestParseHistogramRejectsMissing(t *testing.T) {
	if _, err := parseHistogram(strings.NewReader("other_metric 1\n"), ackHistogram); err == nil {
		t.Fatal("parsed a histogram that is not there")
	}
}

func TestPercentile(t *testing.T) {
	var d []time.Duration
	for i := 1; i <= 100; i++ {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	if p := percentile(d, 0.99); p != 99*time.Millisecond {
		t.Errorf("p99 = %s, want 99ms", p)
	}
	if p := percentile(d, 0.5); p != 50*time.Millisecond {
		t.Errorf("p50 = %s, want 50ms", p)
	}
}

func TestAckSmokeRejectsRequestCountOutOfRange(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	for _, args := range [][]string{{"-rate", "2", "-duration", "500ms"}, {"-rate", "10000", "-duration", "101s"}} {
		err := ackSmoke(append(args, "-url", "http://127.0.0.1:1"))
		if err == nil || !strings.Contains(err.Error(), "2 to 1,000,000 requests") {
			t.Fatalf("%v: err = %v, want the request-count refusal", args, err)
		}
	}
}
