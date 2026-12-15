package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

// ackHistogram is the gateway's ACK latency metric (T4).
const ackHistogram = "gateway_webhook_ack_seconds"

// ackSmokeReport is what the CP1 smoke writes (BUILD-PLAN §9 CP1, §3.3).
type ackSmokeReport struct {
	Run          string         `json:"run"`
	URL          string         `json:"url"`
	Rate         int            `json:"rate_per_sec"`
	Duration     string         `json:"duration"`
	Sent         int            `json:"sent"`
	SendSeconds  float64        `json:"send_seconds"`  // first send to last send
	AchievedRate float64        `json:"achieved_rate"` // sent / send_seconds; must reach 95% of rate
	Statuses     map[string]int `json:"statuses"`
	ClientP50Ms  float64        `json:"client_p50_ms"`
	ClientP99Ms  float64        `json:"client_p99_ms"`
	ServerCount  float64        `json:"server_count"`
	ServerP99Ms  float64        `json:"server_p99_ms_upper_bound"` // upper bound (le, inclusive) of the bucket holding p99; beyondBucketsP99Ms = beyond the largest bucket
	GateMs       float64        `json:"gate_ms"`
	Pass         bool           `json:"pass"`
	Interrupted  bool           `json:"interrupted,omitempty"` // the run was cut short by a signal; figures cover sent requests only
	JobsRemoved  int64          `json:"jobs_removed"`
	CleanupError string         `json:"cleanup_error,omitempty"`
	Note         string         `json:"note"`
}

// beyondBucketsP99Ms is ServerP99Ms when p99 lies beyond the largest bucket
// (JSON has no +Inf) — the one sentinel. Negative, so cp1Pass's
// 0 <= ServerP99Ms check rejects it (a <= gate check alone would pass -1).
const beyondBucketsP99Ms = -1

// smokeNote is printed with every report: the cleanup removes job rows only.
const smokeNote = "run with no core consuming message.in: jobs it handles during the run have effects this cleanup does not undo"

// ackSmoke posts signed mock webhooks at a fixed rate (open loop: a slow
// response does not slow the sender), then measures ACK p99 from the gateway's
// own histogram — the delta between a scrape before and after, so earlier
// traffic does not count — and removes the message.in jobs it created.
//
// SIGINT/SIGTERM cancels ctx: in-flight requests and both scrapes are bound to
// it, every phase (sending, the final wait, the closing scrape) checks it, an
// interrupted run writes a partial report (Pass=false, Interrupted=true,
// figures over the requests actually sent) and returns *interruptedError so
// main can exit 130/143 instead of 1.
func ackSmoke(args []string) error {
	ctx, signalOf, stop := signalContext()
	defer stop()
	return runAckSmoke(ctx, signalOf, args)
}

// runAckSmoke is ackSmoke over an explicit signal context: signalOf reports
// the signal that cancelled ctx (nil if ctx ended any other way).
func runAckSmoke(ctx context.Context, signalOf func() os.Signal, args []string) error {
	fs := flag.NewFlagSet("ack-smoke", flag.ContinueOnError)
	url := fs.String("url", envOr("GATEWAY_URL", "http://localhost:"+envOr("GATEWAY_PORT", "8081")), "gateway base URL")
	rate := fs.Int("rate", 300, "requests per second")
	dur := fs.Duration("duration", 10*time.Second, "how long to send")
	account := fs.String("account", "page-dhaka-threads", "mock channel account external_id")
	out := fs.String("out", "artifacts/cp1_ack.json", "report path")
	gate := fs.Duration("gate", 500*time.Millisecond, "ACK p99 must be below this")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rate < 1 || *rate > 10000 || *dur <= 0 {
		return errors.New("rate must be 1–10000 and duration positive")
	}
	n := int(float64(*rate) * dur.Seconds())
	if n < 2 || n > 1_000_000 {
		return errors.New("rate × duration must give 2 to 1,000,000 requests")
	}
	secret := os.Getenv("HMAC_MOCK_SECRET")
	if secret == "" {
		return errors.New("HMAC_MOCK_SECRET is not set")
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 1024}}
	run := "cp1-" + uuid.NewString()[:8]
	lat := make([]time.Duration, n)
	codes := make([]int, n)
	starts := make([]time.Time, n) // when each request actually started
	sent := 0                      // requests launched so far (the loop goroutine owns this)
	// From the first send on, the run's jobs are removed whatever happens next —
	// an error, or SIGINT/SIGTERM, which stops sending and returns through here.
	cleaned := false
	defer func() {
		if !cleaned && sent > 0 {
			removed, err := removeSmokeJobs(*account, run)
			fmt.Fprintf(os.Stderr, "ack-smoke: removed %d smoke jobs (err: %v)\n", removed, err)
		}
	}()
	var before histogram
	// buildReport builds a report over the first sent requests; after, when
	// given, also yields the server-side delta. It returns the achieved rate
	// for the gate (cp1Pass reads the rest off the report).
	buildReport := func(sent int, after *histogram) (ackSmokeReport, float64) {
		rep := ackSmokeReport{
			Run: run, URL: *url, Rate: *rate, Duration: dur.String(), Sent: sent, Statuses: map[string]int{},
			Note: smokeNote, GateMs: ms(*gate),
		}
		// The offered load, from when requests actually started (not when they
		// were scheduled): sent starts span sent-1 intervals.
		achieved := 0.0 // no measurable window: the rate is unproven, so the gate fails
		if sent >= 2 {
			window := slices.MaxFunc(starts[:sent], time.Time.Compare).Sub(slices.MinFunc(starts[:sent], time.Time.Compare)).Seconds()
			rep.SendSeconds = window
			if window > 0 {
				achieved = float64(sent-1) / window
			}
		}
		rep.AchievedRate = achieved
		rep.ClientP50Ms = ms(percentile(lat[:sent], 0.50))
		rep.ClientP99Ms = ms(percentile(lat[:sent], 0.99))
		for _, c := range codes[:sent] {
			rep.Statuses[strconv.Itoa(c)]++
		}
		if after != nil {
			delta := after.minus(before)
			rep.ServerCount = delta.count
			rep.ServerP99Ms = serverP99(delta)
		}
		return rep, achieved
	}
	// writePartial leaves the partial report of an interrupted run and returns
	// the *interruptedError for it. Callers must have waited for in-flight
	// requests, so lat/codes/starts[:sent] are settled. Cleanup runs on a
	// background context inside removeSmokeJobs: the signal context is
	// already cancelled and must not take the cleanup down with it.
	writePartial := func(after *histogram) error {
		ie := &interruptedError{signal: signalOf()}
		rep, _ := buildReport(sent, after)
		rep.Interrupted = true // Pass stays false: an interrupted run proves nothing
		if sent > 0 && !cleaned {
			cleaned = true
			var err error
			rep.JobsRemoved, err = removeSmokeJobs(*account, run)
			if err != nil {
				rep.CleanupError = err.Error()
			}
		}
		if err := writeAckSmokeReport(*out, rep); err != nil {
			return fmt.Errorf("%w: write partial report: %v", ie, err)
		}
		return ie
	}
	// An interrupted scrape is recognised by ctx.Err() alone: the signal
	// context is the only context these requests carry (client timeouts do
	// not cancel it), so a cancelled ctx means the signal, not the scrape.
	before, err := scrapeHistogram(ctx, client, *url+"/metrics", ackHistogram)
	if err != nil {
		if ctx.Err() != nil {
			return writePartial(nil)
		}
		return fmt.Errorf("scrape before: %w", err)
	}
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(*rate))
	for i := range n {
		// Never launch on a cancelled context: select alone chooses
		// randomly when tick.C and ctx.Done() are both ready, which would
		// send one dead request past the interrupt.
		if ctx.Err() != nil {
			tick.Stop()
			wg.Wait()
			return writePartial(nil)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			tick.Stop()
			wg.Wait()
			return writePartial(nil)
		}
		if ctx.Err() != nil { // the signal landed with the tick
			tick.Stop()
			wg.Wait()
			return writePartial(nil)
		}
		wg.Go(func() {
			body, _ := json.Marshal(gateway.MockWebhook{
				AccountID: *account, SenderID: fmt.Sprintf("%s-c%d", run, i%300),
				MessageID: fmt.Sprintf("%s-%d", run, i), Text: "smoke",
			})
			t0 := time.Now()
			starts[i] = t0 // before any early return, so starts never holds a zero time
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, *url+"/webhooks/mock", bytes.NewReader(body))
			if err != nil {
				codes[i] = -1
				lat[i] = time.Since(t0)
				return
			}
			req.Header.Set(gateway.SignatureHeader, gateway.Sign([]byte(secret), body))
			resp, err := client.Do(req)
			lat[i] = time.Since(t0)
			if err != nil {
				codes[i] = -1
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			codes[i] = resp.StatusCode
		})
		sent++
	}
	tick.Stop()
	wg.Wait()
	if ctx.Err() != nil { // interrupted during the final wait
		return writePartial(nil)
	}

	after, err := scrapeHistogram(ctx, client, *url+"/metrics", ackHistogram)
	if err != nil {
		if ctx.Err() != nil {
			return writePartial(nil)
		}
		return fmt.Errorf("scrape after: %w", err)
	}
	if ctx.Err() != nil { // interrupted while the closing scrape was in flight
		return writePartial(&after)
	}
	rep, achieved := buildReport(n, &after)
	rep.Pass = cp1Pass(rep, n, achieved, *rate)
	cleaned = true
	rep.JobsRemoved, err = removeSmokeJobs(*account, run)
	if err != nil {
		rep.CleanupError = err.Error()
	}
	if err := writeAckSmokeReport(*out, rep); err != nil {
		return err
	}
	if !rep.Pass {
		return fmt.Errorf("CP1 gate not met (see %s)", *out)
	}
	return nil
}

// errInterrupted marks a run cut short by SIGINT/SIGTERM.
var errInterrupted = errors.New("interrupted")

// interruptedError carries the signal that interrupted a run, so main can
// exit 130 (SIGINT) or 143 (SIGTERM) — 128 + the signal number — instead of 1.
type interruptedError struct{ signal os.Signal }

func (e *interruptedError) Error() string {
	switch e.signal {
	case os.Interrupt:
		return "interrupted by SIGINT"
	case syscall.SIGTERM:
		return "interrupted by SIGTERM"
	case nil:
		return errInterrupted.Error()
	default:
		return fmt.Sprintf("interrupted by %s", e.signal)
	}
}

func (e *interruptedError) Is(target error) bool { return target == errInterrupted }

// ackSmokeExitCode is the process exit code for an ackSmoke error: 130/143
// when the run was interrupted by that signal, 1 otherwise.
func ackSmokeExitCode(err error) int {
	var ie *interruptedError
	if errors.As(err, &ie) {
		return interruptedExitCode(ie.signal)
	}
	return 1
}

// interruptedExitCode is the shell exit code for a run interrupted by sig.
func interruptedExitCode(sig os.Signal) int {
	switch sig {
	case os.Interrupt:
		return 130
	case syscall.SIGTERM:
		return 143
	}
	return 1
}

// signalContext returns a context cancelled by the first SIGINT/SIGTERM, a
// report of that signal, and the stop func releasing both (idempotent: safe
// to call via defer and t.Cleanup alike). After the first signal the default
// disposition is restored, so a second one still stops the process at once
// (e.g. during cleanup).
func signalContext() (context.Context, func() os.Signal, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	var mu sync.Mutex
	var sig os.Signal
	go func() {
		select {
		case s := <-sigCh:
			mu.Lock()
			sig = s
			mu.Unlock()
			signal.Stop(sigCh)
			cancel()
		case <-done:
		}
	}()
	signalOf := func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return sig
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			signal.Stop(sigCh)
			close(done)
			cancel()
		})
	}
	return ctx, signalOf, stop
}

// writeAckSmokeReport encodes rep to path (creating its directory) and echoes
// it, as every completed or partial report is.
func writeAckSmokeReport(path string, rep ackSmokeReport) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("%s\n", b)
	return nil
}

// removeSmokeJobs deletes the message.in jobs this run enqueued, so the smoke
// leaves no customer messages behind for the core to answer.
func removeSmokeJobs(account, run string) (int64, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return 0, errors.New("DATABASE_URL is not set; smoke jobs left in place")
	}
	ctx := context.Background()
	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer pool.Close()
	var acct, tenant uuid.UUID
	var ref string
	if err := pool.QueryRow(ctx, `SELECT channel_account_id, tenant_id, secret_ref FROM orphis_resolve_channel_account('mock', $1)`, account).
		Scan(&acct, &tenant, &ref); err != nil {
		return 0, err
	}
	var n int64
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM jobs WHERE tenant_id = $1 AND kind = 'message.in' AND dedupe_key LIKE $2`,
			tenant, "mock:"+acct.String()+":msg:"+run+"-%")
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

// cp1Pass is the CP1 gate (§3.3 "< 500 ms"): every sent request answered 200,
// the server histogram counted each one, its p99 bucket's inclusive upper
// edge is within the gate and not beyond the buckets (ServerP99Ms >= 0 — the
// negative beyond-buckets sentinel would otherwise pass the <= check), the
// exact client-side p99 (which includes the network) is below the gate, and
// the load was really offered (achieved >= 95% of rate).
func cp1Pass(rep ackSmokeReport, sent int, achieved float64, rate int) bool {
	return rep.Statuses["200"] == sent && rep.ServerCount >= float64(sent) &&
		rep.ServerP99Ms >= 0 && rep.ServerP99Ms <= rep.GateMs && rep.ClientP99Ms < rep.GateMs && achieved >= 0.95*float64(rate)
}

// serverP99 is the p99 bucket bound in ms, or beyondBucketsP99Ms when p99
// lies beyond the largest bucket: JSON has no +Inf, and a run that misses
// the gate must still leave its report.
func serverP99(h histogram) float64 {
	q := h.quantile(0.99)
	if math.IsInf(q, 1) {
		return beyondBucketsP99Ms
	}
	return q * 1000
}

// histogram is a scraped cumulative Prometheus histogram.
type histogram struct {
	bounds []float64 // ascending, +Inf last
	cum    []float64 // cumulative counts per bound
	count  float64
}

func (h histogram) minus(o histogram) histogram {
	d := histogram{bounds: h.bounds, cum: slices.Clone(h.cum), count: h.count - o.count}
	for i := range d.cum {
		if i < len(o.cum) {
			d.cum[i] -= o.cum[i]
		}
	}
	return d
}

// quantile is the upper bound of the bucket holding the q-quantile (seconds).
func (h histogram) quantile(q float64) float64 {
	if h.count == 0 {
		return 0
	}
	rank := q * h.count
	for i, c := range h.cum {
		if c >= rank {
			return h.bounds[i]
		}
	}
	return math.Inf(1)
}

// scrapeHistogram reads one histogram from a Prometheus text endpoint. The
// request carries ctx, so an interrupt during a scrape ends it promptly.
func scrapeHistogram(ctx context.Context, c *http.Client, url, name string) (histogram, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return histogram{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return histogram{}, err
	}
	defer resp.Body.Close()
	return parseHistogram(resp.Body, name)
}

func parseHistogram(r io.Reader, name string) (histogram, error) {
	var h histogram
	found := false
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, name+"_bucket{le=\""):
			rest := strings.TrimPrefix(line, name+"_bucket{le=\"")
			le, val, ok := strings.Cut(rest, "\"} ")
			if !ok {
				return h, fmt.Errorf("bad bucket line %q", line)
			}
			b, err := strconv.ParseFloat(le, 64)
			if err != nil {
				return h, fmt.Errorf("bad bucket bound %q", le)
			}
			v, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return h, fmt.Errorf("bad bucket count %q", val)
			}
			h.bounds, h.cum = append(h.bounds, b), append(h.cum, v)
			found = true
		case strings.HasPrefix(line, name+"_count "):
			v, err := strconv.ParseFloat(strings.TrimPrefix(line, name+"_count "), 64)
			if err != nil {
				return h, fmt.Errorf("bad count line %q", line)
			}
			h.count = v
		}
	}
	if err := sc.Err(); err != nil {
		return h, err
	}
	if !found || len(h.bounds) == 0 || !math.IsInf(h.bounds[len(h.bounds)-1], 1) {
		return h, fmt.Errorf("histogram %s not found or has no +Inf bucket", name)
	}
	return h, nil
}

func percentile(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := slices.Clone(d)
	slices.Sort(s)
	i := int(math.Ceil(q*float64(len(s)))) - 1
	return s[max(i, 0)]
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
