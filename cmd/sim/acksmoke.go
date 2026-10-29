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
	ServerP99Ms  float64        `json:"server_p99_ms_upper_bound"` // upper bound (le, inclusive) of the bucket holding p99; -1 = beyond the largest bucket
	ServerP99Inf bool           `json:"server_p99_beyond_buckets,omitempty"`
	GateMs       float64        `json:"gate_ms"`
	Pass         bool           `json:"pass"`
	JobsRemoved  int64          `json:"jobs_removed"`
	CleanupError string         `json:"cleanup_error,omitempty"`
	Note         string         `json:"note"`
}

// smokeNote is printed with every report: the cleanup removes job rows only.
const smokeNote = "run with no core consuming message.in: jobs it handles during the run have effects this cleanup does not undo"

// ackSmoke posts signed mock webhooks at a fixed rate (open loop: a slow
// response does not slow the sender), then measures ACK p99 from the gateway's
// own histogram — the delta between a scrape before and after, so earlier
// traffic does not count — and removes the message.in jobs it created.
func ackSmoke(args []string) error {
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
	before, err := scrapeHistogram(client, *url+"/metrics", ackHistogram)
	if err != nil {
		return fmt.Errorf("scrape before: %w", err)
	}

	run := "cp1-" + uuid.NewString()[:8]
	// From the first send on, the run's jobs are removed whatever happens next —
	// an error, or SIGINT/SIGTERM, which stops sending and returns through here.
	cleaned := false
	defer func() {
		if !cleaned {
			removed, err := removeSmokeJobs(*account, run)
			fmt.Fprintf(os.Stderr, "ack-smoke: removed %d smoke jobs (err: %v)\n", removed, err)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lat := make([]time.Duration, n)
	codes := make([]int, n)
	starts := make([]time.Time, n) // when each request actually started
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(*rate))
	for i := range n {
		select {
		case <-tick.C:
		case <-ctx.Done():
			tick.Stop()
			wg.Wait()
			return errors.New("interrupted")
		}
		wg.Go(func() {
			body, _ := json.Marshal(gateway.MockWebhook{
				AccountID: *account, SenderID: fmt.Sprintf("%s-c%d", run, i%300),
				MessageID: fmt.Sprintf("%s-%d", run, i), Text: "smoke",
			})
			req, _ := http.NewRequest(http.MethodPost, *url+"/webhooks/mock", bytes.NewReader(body))
			req.Header.Set(gateway.SignatureHeader, gateway.Sign([]byte(secret), body))
			t0 := time.Now()
			starts[i] = t0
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
	}
	tick.Stop()
	wg.Wait()

	after, err := scrapeHistogram(client, *url+"/metrics", ackHistogram)
	if err != nil {
		return fmt.Errorf("scrape after: %w", err)
	}
	delta := after.minus(before)
	// The offered load, from when requests actually started (not when they were
	// scheduled): n starts span n-1 intervals.
	first, last := slices.MinFunc(starts, time.Time.Compare), slices.MaxFunc(starts, time.Time.Compare)
	window := last.Sub(first).Seconds()
	achieved := 0.0 // no measurable window: the rate is unproven, so the gate fails
	if window > 0 {
		achieved = float64(n-1) / window
	}
	rep := ackSmokeReport{
		Run: run, URL: *url, Rate: *rate, Duration: dur.String(), Sent: n, Statuses: map[string]int{},
		SendSeconds: window, AchievedRate: achieved, Note: smokeNote,
		ClientP50Ms: ms(percentile(lat, 0.50)), ClientP99Ms: ms(percentile(lat, 0.99)),
		ServerCount: delta.count, GateMs: ms(*gate),
	}
	for _, c := range codes {
		rep.Statuses[strconv.Itoa(c)]++
	}
	rep.ServerP99Ms, rep.ServerP99Inf = serverP99(delta)
	// Gate (§3.3 "< 500 ms"): the server histogram only bounds p99 by its bucket's
	// inclusive upper edge, so that edge must be within the gate, and the exact
	// client-side p99 (which includes the network) must be below it. The load
	// must also really have been offered.
	rep.Pass = rep.Statuses["200"] == n && delta.count >= float64(n) &&
		!rep.ServerP99Inf && rep.ServerP99Ms <= rep.GateMs && rep.ClientP99Ms < rep.GateMs && achieved >= 0.95*float64(*rate)
	cleaned = true
	rep.JobsRemoved, err = removeSmokeJobs(*account, run)
	if err != nil {
		rep.CleanupError = err.Error()
	}

	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("%s\n", b)
	if !rep.Pass {
		return fmt.Errorf("CP1 gate not met (see %s)", *out)
	}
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

// serverP99 is the p99 bucket bound in ms, or (-1, true) when p99 lies beyond
// the largest bucket: JSON has no +Inf, and a run that misses the gate must
// still leave its report.
func serverP99(h histogram) (ms float64, beyond bool) {
	q := h.quantile(0.99)
	if math.IsInf(q, 1) {
		return -1, true
	}
	return q * 1000, false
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

// scrapeHistogram reads one histogram from a Prometheus text endpoint.
func scrapeHistogram(c *http.Client, url, name string) (histogram, error) {
	resp, err := c.Get(url)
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
