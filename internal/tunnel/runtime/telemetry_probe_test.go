//go:build linux || darwin

package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// probeTestOpener wraps the in-process fake with an observational probe and
// counts any Ensure calls, which a probe must never make.
type probeTestOpener struct {
	*fakeOpener
	probes  atomic.Int64
	ensures atomic.Int64
	fail    atomic.Bool
}

func (p *probeTestOpener) Ensure(ctx context.Context, asset jumpserver.Asset) (LinkInfo, error) {
	p.ensures.Add(1)
	return p.fakeOpener.Ensure(ctx, asset)
}

func (p *probeTestOpener) Probe(ctx context.Context) error {
	p.probes.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.fail.Load() {
		return errors.New("test probe failure")
	}
	return nil
}

func TestLinkProbeIsObservationalAndNeedsNoLinkSetup(t *testing.T) {
	helperCfg := HelperConfig{
		Command: "fake", BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion,
	}
	base := &fakeOpener{helper: helperCfg}
	opener := &probeTestOpener{fakeOpener: base}
	if _, err := opener.fakeOpener.Ensure(context.Background(), jumpserver.Asset{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &daemon{
		ctx:          ctx,
		opener:       opener,
		telemetry:    &daemonTelemetry{},
		lastActivity: time.Now().Add(-time.Minute),
		shutdownCh:   make(chan struct{}),
	}
	beforeActivity := d.lastActivity

	d.startLinkProbe()
	d.waitTelemetry()
	if got := opener.probes.Load(); got != 1 {
		t.Fatalf("probes = %d, want 1", got)
	}
	if got := opener.ensures.Load(); got != 0 {
		t.Fatalf("probe called Ensure %d times", got)
	}
	stats := d.telemetry.probeStats()
	if stats == nil || stats.LastAttemptFailed || stats.Recent == nil || stats.Recent.Samples != 1 {
		t.Fatalf("successful probe stats = %+v", stats)
	}
	d.mu.Lock()
	active, pending, last := d.activeOps, d.pendingOpens, d.lastActivity
	counts := len(d.operationCounts)
	d.mu.Unlock()
	if active != 0 || pending != 0 || !last.Equal(beforeActivity) || counts != 0 {
		t.Fatalf("probe became tunnel activity: active=%d pending=%d last=%v counts=%d", active, pending, last, counts)
	}

	// A failed probe records only its own observation. It must not change
	// tunnel state, authentication diagnostics or idle accounting.
	opener.fail.Store(true)
	d.startLinkProbe()
	d.waitTelemetry()
	stats = d.telemetry.probeStats()
	if stats == nil || !stats.LastAttemptFailed || stats.ConsecutiveFailures != 1 {
		t.Fatalf("failed probe stats = %+v", stats)
	}
	d.mu.Lock()
	lastAfterFailure := d.lastActivity
	activeAfterFailure := d.activeOps
	d.mu.Unlock()
	if !lastAfterFailure.Equal(beforeActivity) || activeAfterFailure != 0 {
		t.Fatalf("failed probe changed activity: active=%d last=%v", activeAfterFailure, lastAfterFailure)
	}
	if opener.LinkInfo().Up != true {
		t.Fatal("failed probe changed link state")
	}

	// While the link is down the sampler skips probing entirely; it must not
	// create a probe attempt or call Ensure to wake the link.
	base.markDead()
	probes := opener.probes.Load()
	d.startLinkProbe()
	d.waitTelemetry()
	if opener.probes.Load() != probes || opener.ensures.Load() != 0 {
		t.Fatalf("down-link probe activity = probes %d -> %d, ensures %d",
			probes, opener.probes.Load(), opener.ensures.Load())
	}
}
