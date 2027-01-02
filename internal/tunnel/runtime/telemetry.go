package runtime

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// telemetrySampleInterval is how often the owner snapshots per-flow byte
	// counters into its rolling traffic history.
	telemetrySampleInterval = time.Second
	// telemetryRateWindow bounds the recent throughput average.
	telemetryRateWindow = 5 * time.Second
	// telemetryLatencyWindow bounds how long an open/probe sample remains
	// relevant to status. Samples outside the window are reported as stale,
	// not as current latency.
	telemetryLatencyWindow = 60 * time.Second
	// telemetryLatencySamples bounds memory and work independent of traffic.
	telemetryLatencySamples = 128

	telemetryProbeInterval = 10 * time.Second
	telemetryProbeTimeout  = 3 * time.Second
)

// LatencySummary is a summary of recent successful observations. Last is the
// newest sample in the window; percentiles cover all samples in that window.
type LatencySummary struct {
	LastMS  float64 `json:"last_ms"`
	P50MS   float64 `json:"p50_ms"`
	P95MS   float64 `json:"p95_ms"`
	MaxMS   float64 `json:"max_ms"`
	Samples int     `json:"samples"`
}

// LatencyStats summarizes recent control-path latency. The open series covers
// successful operation and forward connection setup. LinkSetup covers actual
// link establishment attempts, not callers that merely waited for one.
type LatencyStats struct {
	Open      *LatencySummary `json:"open,omitempty"`
	LinkSetup *LatencySummary `json:"link_setup,omitempty"`
}

// LoadStats reports owner-lifetime concurrency peaks. Current counts remain
// in the existing Status active fields.
type LoadStats struct {
	PeakActive int            `json:"peak_active"`
	PeakByKind map[string]int `json:"peak_by_kind,omitempty"`
}

// TrafficStats describes payload throughput observed at the owner's relay
// boundaries. Out is local-to-asset and In is asset-to-local. Framing,
// transport overhead, retransmissions and probe traffic are excluded.
type TrafficStats struct {
	OutBytesPerSecond float64 `json:"out_bytes_per_second"`
	InBytesPerSecond  float64 `json:"in_bytes_per_second"`
	OutBytesTotal     uint64  `json:"out_bytes_total"`
	InBytesTotal      uint64  `json:"in_bytes_total"`
	RateWindowSeconds float64 `json:"rate_window_seconds"`
	SampleAgeSeconds  float64 `json:"sample_age_seconds"`
}

// ProbeStats describes the lightweight helper round-trip started by the owner
// on an already established link. Recent contains successful probes from the
// same bounded window as other latency summaries. A timeout or failed probe
// has no latency value.
type ProbeStats struct {
	Recent                *LatencySummary `json:"recent,omitempty"`
	LastSuccessAgeSeconds *float64        `json:"last_success_age_seconds,omitempty"`
	LastAttemptAgeSeconds float64         `json:"last_attempt_age_seconds"`
	LastAttemptFailed     bool            `json:"last_attempt_failed"`
	ConsecutiveFailures   int             `json:"consecutive_failures,omitempty"`
}

// Telemetry is the optional owner-level real-time snapshot in Status.
type Telemetry struct {
	Load    LoadStats     `json:"load"`
	Latency *LatencyStats `json:"latency,omitempty"`
	Traffic TrafficStats  `json:"traffic"`
	Probe   *ProbeStats   `json:"probe,omitempty"`
}

// ForwardTelemetry is the optional live view of one forwarding mapping.
type ForwardTelemetry struct {
	PeakActive int             `json:"peak_active"`
	Accepted   uint64          `json:"accepted_total"`
	Open       *LatencySummary `json:"open,omitempty"`
	Traffic    TrafficStats    `json:"traffic"`
}

// ForwardMappingTelemetry associates one list snapshot with a mapping. It is
// separate from ForwardMapping so mapping identity and configuration remain
// unchanged for older clients and for add/remove responses.
type ForwardMappingTelemetry struct {
	ID        string            `json:"id"`
	Telemetry *ForwardTelemetry `json:"telemetry"`
}

// trafficFlow is updated by one relay connection. It has no lock and is
// registered with one or two traffic meters, which read it only while taking
// their own snapshots.
type trafficFlow struct {
	out atomic.Uint64
	in  atomic.Uint64
}

func (f *trafficFlow) addOut(n int) {
	if f != nil && n > 0 {
		f.out.Add(uint64(n))
	}
}

func (f *trafficFlow) addIn(n int) {
	if f != nil && n > 0 {
		f.in.Add(uint64(n))
	}
}

// trafficMeter aggregates per-flow counters without putting a shared counter
// or mutex on the data path. pending holds bytes not yet folded into the
// cumulative totals, including final bytes from retired flows.
type trafficMeter struct {
	mu sync.Mutex

	flows   map[*trafficFlow]trafficSeen
	pending trafficSeen
	total   trafficSeen
	samples []trafficSample

	stats TrafficStats
	at    time.Time
}

type trafficSeen struct {
	out uint64
	in  uint64
}

type trafficSample struct {
	at  time.Time
	out uint64
	in  uint64
}

func (m *trafficMeter) register(flow *trafficFlow) {
	if flow == nil {
		return
	}
	m.mu.Lock()
	if m.flows == nil {
		m.flows = make(map[*trafficFlow]trafficSeen)
	}
	m.flows[flow] = trafficSeen{out: flow.out.Load(), in: flow.in.Load()}
	m.mu.Unlock()
}

func (m *trafficMeter) unregister(flow *trafficFlow) {
	if flow == nil {
		return
	}
	m.mu.Lock()
	seen, ok := m.flows[flow]
	if ok {
		current := trafficSeen{out: flow.out.Load(), in: flow.in.Load()}
		m.pending.out += current.out - seen.out
		m.pending.in += current.in - seen.in
		delete(m.flows, flow)
	}
	m.mu.Unlock()
}

// sample folds all observed bytes into the cumulative history and records one
// point for the rolling rate. It never reads or updates a flow's data from
// another goroutine except through its atomics.
func (m *trafficMeter) sample(now time.Time) {
	m.mu.Lock()
	for flow, seen := range m.flows {
		current := trafficSeen{out: flow.out.Load(), in: flow.in.Load()}
		m.pending.out += current.out - seen.out
		m.pending.in += current.in - seen.in
		m.flows[flow] = current
	}
	m.total.out += m.pending.out
	m.total.in += m.pending.in
	m.pending = trafficSeen{}

	m.samples = append(m.samples, trafficSample{at: now, out: m.total.out, in: m.total.in})
	maxSamples := int(telemetryRateWindow/telemetrySampleInterval) + 1
	if len(m.samples) > maxSamples {
		m.samples = append(m.samples[:0], m.samples[len(m.samples)-maxSamples:]...)
	}
	oldest := m.samples[0]
	elapsed := now.Sub(oldest.at)
	m.stats = TrafficStats{
		OutBytesPerSecond: rate(m.total.out-oldest.out, elapsed),
		InBytesPerSecond:  rate(m.total.in-oldest.in, elapsed),
		OutBytesTotal:     m.total.out,
		InBytesTotal:      m.total.in,
		RateWindowSeconds: seconds(elapsed),
	}
	m.at = now
	m.mu.Unlock()
}

func rate(bytes uint64, elapsed time.Duration) float64 {
	if bytes == 0 || elapsed <= 0 {
		return 0
	}
	return round(float64(bytes)/elapsed.Seconds(), 3)
}

func (m *trafficMeter) snapshot(now time.Time) TrafficStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := m.stats
	if !m.at.IsZero() {
		age := now.Sub(m.at)
		if age < 0 {
			age = 0
		}
		stats.SampleAgeSeconds = seconds(age)
	}
	return stats
}

// latencyWindow keeps at most telemetryLatencySamples observations. Its
// storage does not grow with request volume.
type latencyWindow struct {
	samples []latencySample
	next    int
}

type latencySample struct {
	at time.Time
	d  time.Duration
}

func (w *latencyWindow) record(at time.Time, d time.Duration) {
	if d < 0 {
		d = 0
	}
	sample := latencySample{at: at, d: d}
	if len(w.samples) < telemetryLatencySamples {
		w.samples = append(w.samples, sample)
		return
	}
	w.samples[w.next] = sample
	w.next = (w.next + 1) % telemetryLatencySamples
}

func (w *latencyWindow) summary(now time.Time) *LatencySummary {
	cutoff := now.Add(-telemetryLatencyWindow)
	recent := make([]time.Duration, 0, len(w.samples))
	var lastAt time.Time
	var last time.Duration
	for _, sample := range w.samples {
		if sample.at.Before(cutoff) {
			continue
		}
		recent = append(recent, sample.d)
		if lastAt.IsZero() || sample.at.After(lastAt) {
			lastAt = sample.at
			last = sample.d
		}
	}
	if len(recent) == 0 {
		return nil
	}
	sort.Slice(recent, func(i, j int) bool { return recent[i] < recent[j] })
	n := len(recent)
	return &LatencySummary{
		LastMS:  milliseconds(last),
		P50MS:   milliseconds(percentile(recent, 50)),
		P95MS:   milliseconds(percentile(recent, 95)),
		MaxMS:   milliseconds(recent[n-1]),
		Samples: n,
	}
}

// percentile uses the nearest-rank definition over an ascending slice.
func percentile(sorted []time.Duration, p int) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	rank := (p*n + 99) / 100
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}

func milliseconds(d time.Duration) float64 {
	return round(float64(d)/float64(time.Millisecond), 3)
}

func seconds(d time.Duration) float64 {
	if d < 0 {
		d = 0
	}
	return round(d.Seconds(), 3)
}

func round(value float64, places int) float64 {
	scale := math.Pow10(places)
	return math.Round(value*scale) / scale
}

// daemonTelemetry holds owner-level samples and probe state. Traffic has its
// own lock because sampling reads the flow table; latency recording and
// snapshots only run on control paths.
type daemonTelemetry struct {
	traffic trafficMeter

	mu       sync.Mutex
	open     latencyWindow
	link     latencyWindow
	probe    latencyWindow
	attempts bool
	lastTry  time.Time
	lastOK   time.Time
	failed   bool
	failures int
}

func (t *daemonTelemetry) recordOpen(at time.Time, d time.Duration) {
	t.mu.Lock()
	t.open.record(at, d)
	t.mu.Unlock()
}

func (t *daemonTelemetry) recordLinkSetup(at time.Time, d time.Duration) {
	t.mu.Lock()
	t.link.record(at, d)
	t.mu.Unlock()
}

func (t *daemonTelemetry) recordProbe(at time.Time, d time.Duration, err error) {
	t.mu.Lock()
	t.attempts = true
	t.lastTry = at
	t.failed = err != nil
	if err != nil {
		t.failures++
	} else {
		t.probe.record(at, d)
		t.lastOK = at
		t.failures = 0
	}
	t.mu.Unlock()
}

func (t *daemonTelemetry) latency() *LatencyStats {
	now := time.Now()
	t.mu.Lock()
	open := t.open.summary(now)
	link := t.link.summary(now)
	t.mu.Unlock()
	if open == nil && link == nil {
		return nil
	}
	return &LatencyStats{Open: open, LinkSetup: link}
}

func (t *daemonTelemetry) probeStats() *ProbeStats {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.attempts {
		return nil
	}
	stats := &ProbeStats{
		Recent:                t.probe.summary(now),
		LastAttemptAgeSeconds: seconds(now.Sub(t.lastTry)),
		LastAttemptFailed:     t.failed,
		ConsecutiveFailures:   t.failures,
	}
	if !t.lastOK.IsZero() {
		age := seconds(now.Sub(t.lastOK))
		stats.LastSuccessAgeSeconds = &age
	}
	return stats
}
