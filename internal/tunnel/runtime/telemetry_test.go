package runtime

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLatencyWindowUsesRecentBoundedSamples(t *testing.T) {
	now := time.Now()
	var window latencyWindow
	for i := 1; i <= 100; i++ {
		window.record(now.Add(time.Duration(i)*time.Millisecond), time.Duration(i)*time.Millisecond)
	}
	summary := window.summary(now.Add(101 * time.Millisecond))
	if summary == nil {
		t.Fatal("expected a summary")
	}
	if summary.Samples != 100 || summary.P50MS != 50 || summary.P95MS != 95 ||
		summary.LastMS != 100 || summary.MaxMS != 100 {
		t.Fatalf("summary = %+v, want p50=50 p95=95 last=100 max=100 n=100", summary)
	}

	for i := 1; i <= 200; i++ {
		window.record(now.Add(time.Duration(i)*time.Microsecond), time.Duration(i)*time.Millisecond)
	}
	summary = window.summary(now.Add(200 * time.Microsecond))
	if summary.Samples != telemetryLatencySamples || summary.P50MS != 136 || summary.MaxMS != 200 || summary.LastMS != 200 {
		t.Fatalf("overflow summary = %+v, want n=128 p50=136 max=200", summary)
	}
	if old := window.summary(now.Add(telemetryLatencyWindow + time.Second)); old != nil {
		t.Fatalf("stale window still reported %+v", old)
	}
}

func TestLatencyWindowRecordsRealZeroDuration(t *testing.T) {
	now := time.Now()
	var window latencyWindow
	window.record(now, 0)
	summary := window.summary(now)
	if summary == nil || summary.Samples != 1 || summary.P50MS != 0 || summary.LastMS != 0 {
		t.Fatalf("zero-duration sample = %+v", summary)
	}
}

func TestTrafficMeterCountsOnlySuccessfulAcceptedBytes(t *testing.T) {
	now := time.Now()
	var owner, mapping trafficMeter
	flow := &trafficFlow{}
	owner.register(flow)
	mapping.register(flow)
	owner.sample(now)
	mapping.sample(now)

	flow.addOut(100)
	flow.addIn(40)
	owner.sample(now.Add(time.Second))
	mapping.sample(now.Add(time.Second))
	stats := owner.snapshot(now.Add(time.Second + 250*time.Millisecond))
	if stats.OutBytesTotal != 100 || stats.InBytesTotal != 40 ||
		stats.OutBytesPerSecond != 100 || stats.InBytesPerSecond != 40 ||
		stats.RateWindowSeconds != 1 || stats.SampleAgeSeconds != 0.25 {
		t.Fatalf("owner traffic = %+v", stats)
	}
	if mapped := mapping.snapshot(now.Add(time.Second)); mapped.OutBytesTotal != 100 || mapped.InBytesTotal != 40 {
		t.Fatalf("mapping traffic = %+v", mapped)
	}

	// Final bytes from a retired flow must be folded into the next sample
	// exactly once, without requiring a snapshot to see the flow.
	flow.addOut(300)
	owner.unregister(flow)
	mapping.unregister(flow)
	owner.sample(now.Add(2 * time.Second))
	stats = owner.snapshot(now.Add(2 * time.Second))
	if stats.OutBytesTotal != 400 || stats.InBytesTotal != 40 {
		t.Fatalf("retired flow totals = %+v", stats)
	}

	for i := 3; i <= 12; i++ {
		owner.sample(now.Add(time.Duration(i) * time.Second))
	}
	stats = owner.snapshot(now.Add(12 * time.Second))
	if stats.OutBytesPerSecond != 0 || stats.InBytesPerSecond != 0 {
		t.Fatalf("quiet rolling window = %+v, want zero rates", stats)
	}
	if stats.OutBytesTotal != 400 || stats.InBytesTotal != 40 {
		t.Fatalf("cumulative totals changed: %+v", stats)
	}
}

func TestTrafficWriterCountsDestinationAcceptedBytes(t *testing.T) {
	flow := &trafficFlow{}
	writer := &trafficWriter{w: &shortWriter{n: 3, err: errors.New("short write")}, flow: flow, out: true}
	n, err := writer.Write([]byte("payload"))
	if n != 3 || err == nil {
		t.Fatalf("write = %d, %v", n, err)
	}
	if got := flow.out.Load(); got != 3 {
		t.Fatalf("counted out bytes = %d, want 3", got)
	}
	if flow.in.Load() != 0 {
		t.Fatalf("unexpected in bytes: %d", flow.in.Load())
	}
}

type shortWriter struct {
	n   int
	err error
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if w.n > len(p) {
		return len(p), nil
	}
	return w.n, w.err
}

func TestProbeStatsAgeFailuresAndWindow(t *testing.T) {
	now := time.Now()
	var telemetry daemonTelemetry
	if stats := telemetry.probeStats(); stats != nil {
		t.Fatalf("probe before any attempt = %+v", stats)
	}
	telemetry.recordProbe(now, 25*time.Millisecond, nil)
	telemetry.recordProbe(now.Add(10*time.Second), time.Second, errors.New("timeout"))
	stats := telemetry.probeStats()
	if stats == nil || !stats.LastAttemptFailed || stats.ConsecutiveFailures != 1 ||
		stats.LastSuccessAgeSeconds == nil || stats.Recent == nil || stats.Recent.LastMS != 25 {
		t.Fatalf("failed probe stats = %+v", stats)
	}
	if stats.LastAttemptAgeSeconds < 0 || stats.LastAttemptAgeSeconds > 1 {
		t.Fatalf("last attempt age = %v", stats.LastAttemptAgeSeconds)
	}

	// The recent summary expires even though the last successful timestamp is
	// retained for a truthful age display.
	stats = telemetry.probeStats()
	telemetry.mu.Lock()
	telemetry.lastTry = now.Add(-2 * time.Minute)
	telemetry.lastOK = now.Add(-2 * time.Minute)
	for i := range telemetry.probe.samples {
		telemetry.probe.samples[i].at = now.Add(-2 * time.Minute)
	}
	telemetry.mu.Unlock()
	stats = telemetry.probeStats()
	if stats.Recent != nil {
		t.Fatalf("stale probe sample remained recent: %+v", stats.Recent)
	}
	if stats.LastSuccessAgeSeconds == nil || *stats.LastSuccessAgeSeconds < 100 {
		t.Fatalf("last success age = %+v", stats.LastSuccessAgeSeconds)
	}

	telemetry.recordProbe(now, 20*time.Millisecond, nil)
	stats = telemetry.probeStats()
	if stats.LastAttemptFailed || stats.ConsecutiveFailures != 0 {
		t.Fatalf("success did not clear failure streak: %+v", stats)
	}
}

func TestOpStartedTracksLifetimePeakByKind(t *testing.T) {
	d := &daemon{ctx: context.Background(), telemetry: &daemonTelemetry{}}
	d.opStarted(OpForward)
	d.opStarted(OpForward)
	d.opFinished(OpForward)
	d.opStarted(OpExec)
	d.opFinished(OpExec)
	d.opFinished(OpForward)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.peakOps != 2 || d.peakByKind[OpForward] != 2 || d.peakByKind[OpExec] != 1 {
		t.Fatalf("peaks = total %d / %+v", d.peakOps, d.peakByKind)
	}
	if d.activeOps != 0 {
		t.Fatalf("active operations = %d", d.activeOps)
	}
}
