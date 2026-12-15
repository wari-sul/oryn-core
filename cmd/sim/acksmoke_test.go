package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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
	if ms := serverP99(histo(t, "90", "95", "98", "100").minus(before)); ms != beyondBucketsP99Ms {
		t.Fatalf("p99 in the overflow bucket = %v, want the %v sentinel", ms, beyondBucketsP99Ms)
	}
	if ms := serverP99(histo(t, "99", "100", "100", "100").minus(before)); ms != 5 {
		t.Fatalf("p99 = %v, want 5 (the 0.005s bucket bound, in ms)", ms)
	}
}

// The CP1 gate as one predicate: every condition, including the
// beyond-buckets case where the sentinel alone (-1 <= gate) would pass.
func TestCP1Gate(t *testing.T) {
	good := func() ackSmokeReport {
		return ackSmokeReport{
			Statuses: map[string]int{"200": 100}, ServerCount: 100,
			ServerP99Ms: 100, GateMs: 500, ClientP99Ms: 10,
		}
	}
	for _, tc := range []struct {
		name     string
		mutate   func(*ackSmokeReport)
		achieved float64
		wantPass bool
		why      string
	}{
		{"everything met", func(r *ackSmokeReport) {}, 100, true, ""},
		{"server p99 at the gate edge", func(r *ackSmokeReport) { r.ServerP99Ms = 500 }, 100, true, ""},
		{"achieved exactly 95%", func(r *ackSmokeReport) {}, 95, true, ""},
		{"beyond the buckets", func(r *ackSmokeReport) {
			r.ServerP99Ms = beyondBucketsP99Ms
		}, 100, false, "beyond buckets must fail despite the sentinel passing <="},
		{"a request did not answer 200", func(r *ackSmokeReport) { r.Statuses["200"] = 99 }, 100, false, "statuses"},
		{"server counted fewer than sent", func(r *ackSmokeReport) { r.ServerCount = 99 }, 100, false, "server count"},
		{"server p99 over the gate", func(r *ackSmokeReport) { r.ServerP99Ms = 501 }, 100, false, "server p99"},
		{"client p99 at the gate", func(r *ackSmokeReport) { r.ClientP99Ms = 500 }, 100, false, "client p99 is strict <"},
		{"load not really offered", func(r *ackSmokeReport) {}, 94.9, false, "achieved rate"},
	} {
		rep := good()
		tc.mutate(&rep)
		if got := cp1Pass(rep, 100, tc.achieved, 100); got != tc.wantPass {
			t.Errorf("%s: cp1Pass = %v, want %v (%s)", tc.name, got, tc.wantPass, tc.why)
		}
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

func TestInterruptedExitCode(t *testing.T) {
	for sig, want := range map[os.Signal]int{os.Interrupt: 130, syscall.SIGTERM: 143, nil: 1} {
		if got := interruptedExitCode(sig); got != want {
			t.Errorf("interruptedExitCode(%v) = %d, want %d", sig, got, want)
		}
	}
	err := &interruptedError{signal: syscall.SIGTERM}
	if !errors.Is(err, errInterrupted) {
		t.Error("interruptedError does not match errInterrupted")
	}
	var ie *interruptedError
	if !errors.As(err, &ie) || ie.signal != syscall.SIGTERM {
		t.Errorf("errors.As = %v (%v), want the SIGTERM interruptedError", ie, err)
	}
	if got := (&interruptedError{}).Error(); got != "interrupted" {
		t.Errorf("signal-less Error() = %q, want %q", got, "interrupted")
	}
	for sig, want := range map[os.Signal]string{os.Interrupt: "interrupted by SIGINT", syscall.SIGTERM: "interrupted by SIGTERM"} {
		if got := (&interruptedError{signal: sig}).Error(); got != want {
			t.Errorf("Error() for %v = %q, want %q", sig, got, want)
		}
	}
}

func TestAckSmokeExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 1},
		{"generic", errors.New("boom"), 1},
		{"wrapped generic", fmt.Errorf("scrape after: %w", errors.New("boom")), 1},
		{"SIGINT", &interruptedError{signal: os.Interrupt}, 130},
		{"SIGTERM", &interruptedError{signal: syscall.SIGTERM}, 143},
		{"wrapped SIGTERM (partial-write failure path)", fmt.Errorf("%w: write partial report: %v", &interruptedError{signal: syscall.SIGTERM}, errors.New("disk")), 143},
	} {
		if got := ackSmokeExitCode(tc.err); got != tc.want {
			t.Errorf("%s: ackSmokeExitCode(%v) = %d, want %d", tc.name, tc.err, got, tc.want)
		}
	}
}

// signalContext: a real SIGINT/SIGTERM to this process (delivered to the
// Notify channel registered by signalContext, so it cannot kill the test)
// cancels the context and is reported by signalOf.
func TestSignalContext(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		ctx, signalOf, stop := signalContext()
		t.Cleanup(stop) // even if a Fatalf fires below, sigCh must not stay registered
		if err := syscall.Kill(syscall.Getpid(), sig.(syscall.Signal)); err != nil {
			t.Fatalf("kill %v: %v", sig, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatalf("ctx not cancelled by %v", sig)
		}
		if got := signalOf(); got != sig {
			t.Errorf("signalOf() = %v, want %v", got, sig)
		}
		stop()
		stop() // idempotent: the t.Cleanup above calls it a third time
	}
}

// metricsText renders the scrape template with every count the same.
func metricsText(count int64) string {
	s := strconv.FormatInt(count, 10)
	return fill(scrape, s, s, s, s, s)
}

// blockUntilReleased blocks until the client goes away or the test releases
// it. The release matters: httptest.Server.Close waits for outstanding
// handlers, and a cancelled client does not always end the server-side
// request context promptly.
func blockUntilReleased(r *http.Request, release <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-release:
	}
}

func startSmoke(ctx context.Context, sig os.Signal, args ...string) chan error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- runAckSmoke(ctx, func() os.Signal { return sig }, args)
	}()
	return errCh
}

func awaitSmoke(t *testing.T, errCh chan error) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(5 * time.Second): // well under the 10s client timeout: a ctx-unbound request would still be hanging here
		t.Fatal("ack-smoke did not return after cancellation")
		return nil
	}
}

func waitEntered(t *testing.T, entered <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func readSmokeReport(t *testing.T, path string) ackSmokeReport {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("partial report: %v", err)
	}
	var rep ackSmokeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatalf("partial report decodes: %v", err)
	}
	return rep
}

func statusTotal(rep ackSmokeReport) int {
	n := 0
	for _, c := range rep.Statuses {
		n += c
	}
	return n
}

func assertInterrupted(t *testing.T, err error, sig os.Signal) {
	t.Helper()
	if !errors.Is(err, errInterrupted) {
		t.Fatalf("err = %v, want an interrupted run", err)
	}
	var ie *interruptedError
	if !errors.As(err, &ie) || ie.signal != sig {
		t.Fatalf("err = %v, want interruptedError for %v", err, sig)
	}
	if got, want := interruptedExitCode(ie.signal), interruptedExitCode(sig); got != want {
		t.Fatalf("exit code = %d, want %d", got, want)
	}
}

// An interrupt while still sending: in-flight requests are bound to the
// signal context, so they end at once instead of running to the client
// timeout, and what was sent is left as a partial report.
func TestAckSmokeInterruptDuringSendingWritesPartialReport(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	t.Setenv("DATABASE_URL", "")
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Write([]byte(metricsText(0)))
			return
		}
		entered <- struct{}{}
		blockUntilReleased(r, release) // ends only when the client goes away
	}))
	defer srv.Close()
	defer close(release) // runs before srv.Close (registered later): handlers unblock
	out := filepath.Join(t.TempDir(), "cp1.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startSmoke(ctx, syscall.SIGTERM,
		"-url", srv.URL, "-rate", "10", "-duration", "1s", "-out", out)
	waitEntered(t, entered, "first webhook")
	cancel()
	assertInterrupted(t, awaitSmoke(t, errCh), syscall.SIGTERM)
	rep := readSmokeReport(t, out)
	if !rep.Interrupted || rep.Pass {
		t.Errorf("report = %+v, want Interrupted and not Pass", rep)
	}
	if rep.Sent < 1 || rep.Sent >= 10 {
		t.Errorf("Sent = %d, want in [1,10)", rep.Sent)
	}
	if got := statusTotal(rep); got != rep.Sent {
		t.Errorf("statuses total %d != Sent %d", got, rep.Sent)
	}
}

// An interrupt after the last launch, while waiting for in-flight requests:
// the wait is over context-bound requests, so it ends and reports partial.
func TestAckSmokeInterruptDuringFinalWaitWritesPartialReport(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	t.Setenv("DATABASE_URL", "")
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Write([]byte(metricsText(0)))
			return
		}
		entered <- struct{}{}
		blockUntilReleased(r, release)
	}))
	defer srv.Close()
	defer close(release)
	out := filepath.Join(t.TempDir(), "cp1.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startSmoke(ctx, os.Interrupt,
		"-url", srv.URL, "-rate", "200", "-duration", "10ms", "-out", out) // n=2
	waitEntered(t, entered, "first webhook")
	waitEntered(t, entered, "second webhook")
	time.Sleep(50 * time.Millisecond) // both launched; the run is in its final wait
	cancel()
	assertInterrupted(t, awaitSmoke(t, errCh), os.Interrupt)
	rep := readSmokeReport(t, out)
	if !rep.Interrupted || rep.Pass || rep.Sent != 2 {
		t.Errorf("report = %+v, want Interrupted, not Pass, Sent=2", rep)
	}
	if got := statusTotal(rep); got != 2 {
		t.Errorf("statuses total %d, want 2", got)
	}
}

// An interrupt during the closing scrape: the scrape is context-bound and
// the run still leaves a partial report over the completed sends.
func TestAckSmokeInterruptDuringFinalScrapeWritesPartialReport(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	t.Setenv("DATABASE_URL", "")
	var scrapes atomic.Int64
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			if scrapes.Add(1) == 1 {
				w.Write([]byte(metricsText(0)))
				return
			}
			entered <- struct{}{}
			blockUntilReleased(r, release)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)
	out := filepath.Join(t.TempDir(), "cp1.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startSmoke(ctx, syscall.SIGTERM,
		"-url", srv.URL, "-rate", "100", "-duration", "20ms", "-out", out) // n=2
	waitEntered(t, entered, "closing scrape")
	cancel()
	assertInterrupted(t, awaitSmoke(t, errCh), syscall.SIGTERM)
	rep := readSmokeReport(t, out)
	if !rep.Interrupted || rep.Pass || rep.Sent != 2 || rep.Statuses["200"] != 2 {
		t.Errorf("report = %+v, want Interrupted, not Pass, Sent=2 all 200", rep)
	}
}

// An interrupt during the opening scrape: nothing was sent, and the partial
// report says so (Sent=0) instead of there being no report at all.
func TestAckSmokeInterruptDuringFirstScrapeWritesPartialReport(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	t.Setenv("DATABASE_URL", "")
	var webhooks atomic.Int64
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			entered <- struct{}{}
			blockUntilReleased(r, release)
			return
		}
		webhooks.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)
	out := filepath.Join(t.TempDir(), "cp1.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startSmoke(ctx, os.Interrupt,
		"-url", srv.URL, "-rate", "100", "-duration", "20ms", "-out", out)
	waitEntered(t, entered, "opening scrape")
	cancel()
	assertInterrupted(t, awaitSmoke(t, errCh), os.Interrupt)
	rep := readSmokeReport(t, out)
	if !rep.Interrupted || rep.Pass || rep.Sent != 0 || statusTotal(rep) != 0 {
		t.Errorf("report = %+v, want Interrupted, not Pass, Sent=0", rep)
	}
	if webhooks.Load() != 0 {
		t.Errorf("webhooks received = %d, want 0", webhooks.Load())
	}
}

// The uninterrupted path still gates: a fast counting server passes.
func TestAckSmokePassesAgainstCountingServer(t *testing.T) {
	t.Setenv("HMAC_MOCK_SECRET", "x")
	t.Setenv("DATABASE_URL", "")
	var webhooks atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Write([]byte(metricsText(webhooks.Load())))
			return
		}
		webhooks.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "cp1.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := runAckSmoke(ctx, func() os.Signal { return nil },
		[]string{"-url", srv.URL, "-rate", "100", "-duration", "1s", "-out", out}) // n=100
	if err != nil {
		t.Fatalf("runAckSmoke: %v", err)
	}
	rep := readSmokeReport(t, out)
	if !rep.Pass || rep.Interrupted {
		t.Errorf("report = %+v, want Pass and not Interrupted", rep)
	}
	if rep.Sent != 100 || rep.Statuses["200"] != 100 || rep.ServerCount < 100 {
		t.Errorf("report = %+v, want Sent=100 all 200, ServerCount>=100", rep)
	}
}
