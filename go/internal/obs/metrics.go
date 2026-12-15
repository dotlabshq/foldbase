package obs

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The metrics are process-wide, like the log: one foldbase, one set of
// counters, zero at boot. None carries a tenant: a tenant id names an
// organisation, and one label per tenant would grow without bound.
var (
	// HTTPDuration is OpenTelemetry's http.server.request.duration in its
	// Prometheus spelling, with the buckets the convention advises. Its
	// _count is the number of requests. Event streams, /healthz and /metrics
	// are not observed.
	HTTPDuration = newHistogram("http_server_request_duration_seconds",
		"Duration of HTTP server requests.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10},
		"http_request_method", "http_route", "http_response_status_code")

	EventsAppended  = newCounter("foldbase_events_appended_total", "Events written to the log.")
	AppendReplays   = newCounter("foldbase_append_replays_total", "Appends answered from the log because their event ids were already stored (ADR-017).")
	AppendConflicts = newCounter("foldbase_append_conflicts_total", "Appends refused with 409, by kind: concurrency (the stream moved) or duplicate (an event id exists).", "kind")
	FoldFailures    = newCounter("foldbase_fold_failures_total", "Folds that failed as a whole; the events stay in the log and the next fold includes them.")
	FoldSkipped     = newCounter("foldbase_fold_skipped_events_total", "Events a projection could not apply and skipped, in a live fold or a rebuild.")
	Rebuilds        = newCounter("foldbase_rebuilds_total", "Rebuilds of a tenant's views that completed.")
	SSESubscribers  = newGauge("foldbase_sse_subscribers", "Event streams open now.")
)

var registry []interface{ write(io.Writer) }

// WriteMetrics writes every metric in the Prometheus text exposition format.
func WriteMetrics(w io.Writer) {
	for _, m := range registry {
		m.write(w)
	}
}

// series is one metric's values by label set, in first-seen order made stable
// by sorting on output.
type series struct {
	name, help, kind string
	labels           []string
	mu               sync.Mutex
	vals             map[string]float64
}

func newSeries(name, help, kind string, labels []string) *series {
	s := &series{name: name, help: help, kind: kind, labels: labels, vals: map[string]float64{}}
	if len(labels) == 0 {
		s.vals[""] = 0 // a metric without labels exists from boot, at zero
	}
	return s
}

func (s *series) key(values []string) string {
	if len(values) != len(s.labels) {
		panic(fmt.Sprintf("metric %s: %d label values for %d labels", s.name, len(values), len(s.labels)))
	}
	return labelSet(s.labels, values)
}

func labelSet(names, values []string) string {
	if len(names) == 0 {
		return ""
	}
	parts := make([]string, len(names))
	for i := range names {
		parts[i] = names[i] + `="` + escape(values[i]) + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func (s *series) add(delta float64, values []string) {
	k := s.key(values)
	s.mu.Lock()
	s.vals[k] += delta
	s.mu.Unlock()
}

func (s *series) write(w io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", s.name, s.help, s.name, s.kind)
	keys := make([]string, 0, len(s.vals))
	for k := range s.vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s%s %s\n", s.name, k, num(s.vals[k]))
	}
}

func num(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// Counter only goes up.
type Counter struct{ s *series }

func newCounter(name, help string, labels ...string) *Counter {
	c := &Counter{newSeries(name, help, "counter", labels)}
	registry = append(registry, c.s)
	return c
}

// Inc adds one; Add adds n (n >= 0). Label values come in the metric's order.
func (c *Counter) Inc(labelValues ...string)        { c.s.add(1, labelValues) }
func (c *Counter) Add(n int, labelValues ...string) { c.s.add(float64(n), labelValues) }

// Gauge goes up and down.
type Gauge struct{ s *series }

func newGauge(name, help string) *Gauge {
	g := &Gauge{newSeries(name, help, "gauge", nil)}
	registry = append(registry, g.s)
	return g
}

func (g *Gauge) Inc() { g.s.add(1, nil) }
func (g *Gauge) Dec() { g.s.add(-1, nil) }

// Histogram counts observations into cumulative buckets.
type Histogram struct {
	name, help string
	labels     []string
	bounds     []float64
	mu         sync.Mutex
	rows       map[string]*histRow
	order      map[string][]string // key → label values, for output
}

type histRow struct {
	buckets []uint64 // one per bound, not cumulative
	count   uint64
	sum     float64
}

func newHistogram(name, help string, bounds []float64, labels ...string) *Histogram {
	h := &Histogram{name: name, help: help, labels: labels, bounds: bounds,
		rows: map[string]*histRow{}, order: map[string][]string{}}
	registry = append(registry, h)
	return h
}

// Observe records one value. Label values come in the metric's order.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	if len(labelValues) != len(h.labels) {
		panic(fmt.Sprintf("metric %s: %d label values for %d labels", h.name, len(labelValues), len(h.labels)))
	}
	k := labelSet(h.labels, labelValues)
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rows[k]
	if r == nil {
		r = &histRow{buckets: make([]uint64, len(h.bounds))}
		h.rows[k] = r
		h.order[k] = append([]string(nil), labelValues...)
	}
	for i, b := range h.bounds {
		if v <= b {
			r.buckets[i]++
			break
		}
	}
	r.count++
	r.sum += v
}

func (h *Histogram) write(w io.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	keys := make([]string, 0, len(h.rows))
	for k := range h.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r, values := h.rows[k], h.order[k]
		names := append(append([]string(nil), h.labels...), "le")
		var cum uint64
		for i, b := range h.bounds {
			cum += r.buckets[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.name, labelSet(names, append(append([]string(nil), values...), num(b))), cum)
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", h.name, labelSet(names, append(append([]string(nil), values...), "+Inf")), r.count)
		fmt.Fprintf(w, "%s_sum%s %s\n", h.name, k, num(r.sum))
		fmt.Fprintf(w, "%s_count%s %d\n", h.name, k, r.count)
	}
}
