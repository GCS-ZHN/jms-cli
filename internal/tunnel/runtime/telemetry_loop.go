package runtime

import (
	"context"
	"time"
)

// startTelemetry begins the owner's fixed-cadence traffic sampling and
// observational link probing. It is started only after the initial link and
// local endpoint are ready, and it does not count as tunnel activity.
func (d *daemon) startTelemetry() {
	if d.telemetry == nil || d.ctx == nil {
		return
	}
	d.telemetryWG.Add(1)
	go d.telemetryLoop()
}

func (d *daemon) telemetryLoop() {
	defer d.telemetryWG.Done()
	ticker := time.NewTicker(telemetrySampleInterval)
	defer ticker.Stop()
	probeTicker := time.NewTicker(telemetryProbeInterval)
	defer probeTicker.Stop()

	d.sampleTelemetry(time.Now())
	d.startLinkProbe()
	for {
		select {
		case now := <-ticker.C:
			d.sampleTelemetry(now)
		case <-probeTicker.C:
			d.startLinkProbe()
		case <-d.shutdownCh:
			return
		case <-d.ctx.Done():
			return
		}
	}
}

func (d *daemon) sampleTelemetry(now time.Time) {
	d.telemetry.traffic.sample(now)
	if d.forwards != nil {
		d.forwards.sampleTelemetry(now)
	}
}

// startLinkProbe runs at most one bounded probe at a time. It checks only the
// already available link and never calls ensureLink, so a failed or skipped
// probe cannot change tunnel state, authentication, idle expiry or logging.
func (d *daemon) startLinkProbe() {
	if d.telemetry == nil || d.pausedForProbe() || !d.probeInFlight.CompareAndSwap(false, true) {
		return
	}
	opener := d.opener
	if opener == nil || !opener.LinkInfo().Up {
		d.probeInFlight.Store(false)
		return
	}
	prober, ok := opener.(LinkProber)
	if !ok {
		d.probeInFlight.Store(false)
		return
	}
	d.probeWG.Add(1)
	go func() {
		defer d.probeWG.Done()
		defer d.probeInFlight.Store(false)
		ctx, cancel := context.WithTimeout(d.ctx, telemetryProbeTimeout)
		defer cancel()
		start := time.Now()
		err := prober.Probe(ctx)
		d.telemetry.recordProbe(time.Now(), time.Since(start), err)
	}()
}

func (d *daemon) pausedForProbe() bool {
	if d.ctx == nil || d.ctx.Err() != nil {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.shuttingDown
}

// waitTelemetry waits for the sampler and any in-flight probe after shutdown
// has cancelled the daemon context. The probe uses a bounded context, so this
// wait does not make shutdown depend on an asset response.
func (d *daemon) waitTelemetry() {
	d.telemetryWG.Wait()
	d.probeWG.Wait()
}
