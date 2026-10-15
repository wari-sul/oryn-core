package obs

import (
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
)

// The metrics registry is deliberately small: histograms and counters exported
// in the Prometheus text format (version 0.0.4), with no client library.

// DefaultLatencyBuckets are upper bounds in seconds, sized around the webhook
// ACK budget (CP1: p99 < 500ms).
var DefaultLatencyBuckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}

// Registry holds metrics and serves them.
type Registry struct {
	mu      sync.Mutex
	metrics []metric
	names   map[string]bool
}

type metric interface {
	name() string
	write(w io.Writer)
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{names: map[string]bool{}} }

func (r *Registry) add(m metric) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[m.name()] {
		panic("obs: duplicate metric " + m.name())
	}
	r.names[m.name()] = true
	r.metrics = append(r.metrics, m)
}

// Handler serves every registered metric in the Prometheus text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.Write(w)
	})
}

// Write writes every registered metric in the Prometheus text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	ms := slices.Clone(r.metrics)
	r.mu.Unlock()
	for _, m := range ms {
		m.write(w)
	}
}

// Histogram counts observations into cumulative buckets.
type Histogram struct {
	n, help string
	bounds  []float64

	mu     sync.Mutex
	counts []uint64 // per bucket, non-cumulative; the last is +Inf
	sum    float64
	count  uint64
}

// NewHistogram registers a histogram with the given ascending upper bounds.
func (r *Registry) NewHistogram(name, help string, bounds []float64) *Histogram {
	if !slices.IsSorted(bounds) {
		panic("obs: histogram bounds must be ascending: " + name)
	}
	h := &Histogram{n: name, help: help, bounds: slices.Clone(bounds), counts: make([]uint64, len(bounds)+1)}
	r.add(h)
	return h
}

// Observe records one value (seconds, for latency histograms).
func (h *Histogram) Observe(v float64) {
	i, _ := slices.BinarySearch(h.bounds, v) // first bound >= v, or len = +Inf
	h.mu.Lock()
	h.counts[i]++
	h.sum += v
	h.count++
	h.mu.Unlock()
}

// Count returns the number of observations.
func (h *Histogram) Count() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

// Quantile estimates the q-quantile (0 < q <= 1) as the upper bound of the
// bucket that contains it — an upper estimate, the conservative side for a
// latency budget. It returns +Inf if that is the overflow bucket and 0 with no
// observations.
func (h *Histogram) Quantile(q float64) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count == 0 {
		return 0
	}
	rank := q * float64(h.count)
	var cum uint64
	for i, c := range h.counts {
		cum += c
		if float64(cum) >= rank {
			if i == len(h.bounds) {
				break
			}
			return h.bounds[i]
		}
	}
	return math.Inf(1)
}

func (h *Histogram) name() string { return h.n }

func (h *Histogram) write(w io.Writer) {
	h.mu.Lock()
	counts, sum, count := slices.Clone(h.counts), h.sum, h.count
	h.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.n, h.help, h.n)
	var cum uint64
	for i, b := range h.bounds {
		cum += counts[i]
		fmt.Fprintf(w, "%s_bucket{le=%q} %d\n", h.n, strconv.FormatFloat(b, 'g', -1, 64), cum)
	}
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %s\n%s_count %d\n", h.n, count, h.n, strconv.FormatFloat(sum, 'g', -1, 64), h.n, count)
}

// CounterVec is a counter with one label.
type CounterVec struct {
	n, help, label string

	mu     sync.Mutex
	values map[string]uint64
}

// NewCounterVec registers a counter with a single label.
func (r *Registry) NewCounterVec(name, help, label string) *CounterVec {
	c := &CounterVec{n: name, help: help, label: label, values: map[string]uint64{}}
	r.add(c)
	return c
}

// Inc adds one to the counter for value.
func (c *CounterVec) Inc(value string) {
	c.mu.Lock()
	c.values[value]++
	c.mu.Unlock()
}

// Get returns the counter for value.
func (c *CounterVec) Get(value string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values[value]
}

func (c *CounterVec) name() string { return c.n }

func (c *CounterVec) write(w io.Writer) {
	c.mu.Lock()
	keys := slices.Sorted(maps.Keys(c.values))
	vals := make([]uint64, len(keys))
	for i, k := range keys {
		vals[i] = c.values[k]
	}
	c.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", c.n, c.help, c.n)
	for i, k := range keys {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", c.n, c.label, k, vals[i])
	}
}
