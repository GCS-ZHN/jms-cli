//go:build linux || darwin

package runtime

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestForwardThroughOwnerControlAndPersistence(t *testing.T) {
	js := newFakeJS(t)
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	req := startRequest(js, "")
	ctx := context.Background()
	owner, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("start owner: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	host, targetPort := startTCPEchoServer(t)
	mappings, err := owner.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil {
		t.Fatalf("ForwardAdd: %v", err)
	}
	if len(mappings) != 1 || mappings[0].LocalPort == 0 {
		t.Fatalf("ForwardAdd mappings = %+v", mappings)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("background forward: %v", err)
	}
	status, err := owner.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.ForwardListeners != 1 || status.ForwardCount != 1 {
		t.Fatalf("status forwarding = listeners %d / count %d, want 1/1", status.ForwardListeners, status.ForwardCount)
	}

	// A foreground attachment removes only its own mapping when the control
	// connection ends.
	fgPort := freeTCPPort(t)
	attachment, fgMappings, err := owner.ForwardAttach(ctx, []ForwardSpec{{
		LocalPort: fgPort, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil {
		t.Fatalf("ForwardAttach: %v", err)
	}
	if len(fgMappings) != 1 || !fgMappings[0].Foreground {
		t.Fatalf("ForwardAttach mappings = %+v", fgMappings)
	}
	if err := echoRoundTrip(net.JoinHostPort("127.0.0.1", strconv.Itoa(fgPort))); err != nil {
		t.Fatalf("foreground forward: %v", err)
	}
	if err := attachment.Close(); err != nil {
		t.Fatalf("close attachment: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		list, err := owner.ForwardList(ctx)
		if err != nil {
			t.Fatalf("list after attachment close: %v", err)
		}
		if len(list) == 1 && list[0].ID == mappings[0].ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mappings after attachment close = %+v, want only background mapping", list)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Removing one mapping of a foreground attachment externally ends the
	// attachment and must clean up its remaining mapping too.
	attachment, fgMappings, err = owner.ForwardAttach(ctx, []ForwardSpec{
		{LocalPort: freeTCPPort(t), TargetHost: host, TargetPort: targetPort},
		{LocalPort: freeTCPPort(t), TargetHost: host, TargetPort: targetPort},
	})
	if err != nil {
		t.Fatalf("ForwardAttach with two mappings: %v", err)
	}
	if _, err := owner.ForwardRemove(ctx, []string{fgMappings[0].ID}, false); err != nil {
		t.Fatalf("remove one foreground mapping: %v", err)
	}
	select {
	case <-attachment.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("foreground attachment did not end after external mapping removal")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		list, err := owner.ForwardList(ctx)
		if err != nil {
			t.Fatalf("list after external removal: %v", err)
		}
		if len(list) == 1 && list[0].ID == mappings[0].ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("foreground mappings leaked after external removal: %+v", list)
		}
		time.Sleep(10 * time.Millisecond)
	}

	remaining, err := owner.ForwardRemove(ctx, []string{mappings[0].ID}, false)
	if err != nil {
		t.Fatalf("ForwardRemove: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining mappings = %+v", remaining)
	}
	status, err = owner.Status(ctx)
	if err != nil {
		t.Fatalf("status after remove: %v", err)
	}
	if status.ForwardListeners != 0 {
		t.Fatalf("status forward listeners after remove = %d, want 0", status.ForwardListeners)
	}

	// Owner shutdown ends a foreground attachment and removes its listener.
	shutdownPort := freeTCPPort(t)
	attachment, _, err = owner.ForwardAttach(ctx, []ForwardSpec{{
		LocalPort: shutdownPort, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil {
		t.Fatalf("ForwardAttach before owner down: %v", err)
	}
	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("stop owner with foreground forwarding: %v", err)
	}
	select {
	case <-attachment.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("foreground attachment did not observe owner shutdown")
	}
	_ = attachment.Close()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(shutdownPort)), 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("foreground listener survived owner shutdown")
	}
}

func TestForwardTelemetryReportsRecentTrafficAndOpenLatency(t *testing.T) {
	js := newFakeJS(t)
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	req := startRequest(js, "")
	ctx := context.Background()
	owner, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("start owner: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	host, targetPort := startTCPEchoServer(t)
	mappings, err := owner.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil {
		t.Fatalf("ForwardAdd: %v", err)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("forward echo: %v", err)
	}

	const payloadBytes = uint64(len("forward-through-owner"))
	deadline := time.Now().Add(4 * time.Second)
	var stats *ForwardTelemetry
	for {
		_, telemetry, err := owner.ForwardListWithTelemetry(ctx)
		if err != nil {
			t.Fatalf("ForwardListWithTelemetry: %v", err)
		}
		if len(telemetry) == 1 && telemetry[0].ID == mappings[0].ID {
			stats = telemetry[0].Telemetry
		}
		if stats != nil && stats.Traffic.OutBytesTotal >= payloadBytes &&
			stats.Traffic.InBytesTotal >= payloadBytes && stats.Open != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mapping telemetry = %+v, want payload totals and an open sample", stats)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if stats.PeakActive < 1 || stats.Accepted < 1 {
		t.Fatalf("mapping load = peak %d accepted %d", stats.PeakActive, stats.Accepted)
	}
	if stats.Traffic.OutBytesPerSecond <= 0 || stats.Traffic.InBytesPerSecond <= 0 {
		t.Fatalf("mapping recent rates = %+v", stats.Traffic)
	}
	if stats.Open.Samples < 1 || stats.Open.P50MS < 0 {
		t.Fatalf("mapping open latency = %+v", stats.Open)
	}

	status, err := owner.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Telemetry == nil {
		t.Fatal("owner status omitted telemetry")
	}
	if status.Telemetry.Load.PeakActive < 1 || status.Telemetry.Load.PeakByKind[string(OpForward)] < 1 {
		t.Fatalf("owner load peak = %+v", status.Telemetry.Load)
	}
	if status.Telemetry.Traffic.OutBytesTotal < payloadBytes || status.Telemetry.Traffic.InBytesTotal < payloadBytes {
		t.Fatalf("owner traffic = %+v", status.Telemetry.Traffic)
	}
	if status.Telemetry.Latency == nil || status.Telemetry.Latency.Open == nil ||
		status.Telemetry.Latency.LinkSetup == nil {
		t.Fatalf("owner latency = %+v", status.Telemetry.Latency)
	}

	// A status query is a read-only snapshot. Repeating it must not lower
	// peaks or reset cumulative traffic even when no new bytes arrive.
	before := status.Telemetry
	again, err := owner.Status(ctx)
	if err != nil {
		t.Fatalf("second status: %v", err)
	}
	after := again.Telemetry
	if after == nil || after.Load.PeakActive < before.Load.PeakActive ||
		after.Traffic.OutBytesTotal < before.Traffic.OutBytesTotal ||
		after.Traffic.InBytesTotal < before.Traffic.InBytesTotal {
		t.Fatalf("status changed telemetry: before=%+v after=%+v", before, after)
	}
	if again.Telemetry.Probe != nil {
		t.Fatalf("fake opener without LinkProber reported probe data: %+v", again.Telemetry.Probe)
	}
}

func TestForwardConnectionsDoNotRevalidateHealthyLink(t *testing.T) {
	js := newFakeJS(t)
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	req := startRequest(js, "")
	ctx := context.Background()
	owner, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("start owner: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	host, targetPort := startTCPEchoServer(t)
	mappings, err := owner.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil || len(mappings) != 1 {
		t.Fatalf("ForwardAdd: %+v, %v", mappings, err)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("baseline forward: %v", err)
	}

	// Revoking the asset identity changes what a permission check would return.
	// Every new TCP connection on the healthy link must still be pure forwarding
	// and must not contact JumpServer.
	attempts := js.assetAttemptsCount()
	reqs, tokens, logins := js.counts()
	apiBefore, formBefore := js.loginCounts()
	js.set(func(f *fakeJS) { f.assetID = "asset-2" })
	for i := 0; i < 6; i++ {
		if err := echoRoundTrip(localAddr); err != nil {
			t.Fatalf("sequential forward connection %d: %v", i, err)
		}
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- echoRoundTrip(localAddr)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent forward connection: %v", err)
		}
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("healthy forward connections made %d asset API attempts, want 0", got-attempts)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqs || gotTok != tokens || gotLogin != logins {
		t.Fatalf("healthy forward API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != formBefore {
		t.Fatalf("healthy forward login counts api=%d form=%d, want unchanged", api, form)
	}
	if status, err := owner.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("status after healthy connections = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}

	// Once the link is gone, the next connections must rebuild it. That rebuild
	// validates the bound asset and fails on the revoked identity. Concurrent
	// connections share the one in-flight validation instead of replaying it
	// serially; the mapping and listener stay in place for a later retry.
	breakFakeLink(t, ctx, owner)
	js.set(func(f *fakeJS) { f.assetDelay = 500 * time.Millisecond })
	attempts = js.assetAttemptsCount()
	const failedWorkers = 8
	var failedWG sync.WaitGroup
	failedErrs := make(chan error, failedWorkers)
	for i := 0; i < failedWorkers; i++ {
		failedWG.Add(1)
		go func() {
			defer failedWG.Done()
			failedErrs <- echoRoundTrip(localAddr)
		}()
	}
	failedWG.Wait()
	close(failedErrs)
	for err := range failedErrs {
		if err == nil {
			t.Fatal("forward connection succeeded while link rebuild was rejected")
		}
	}
	if got := js.assetAttemptsCount(); got != attempts+2 {
		t.Fatalf("concurrent failed rebuild asset attempts = %d, want %d (one shared search + detail)", got, attempts+2)
	}
	remaining, err := owner.ForwardList(ctx)
	if err != nil || len(remaining) != 1 || remaining[0].ID != mappings[0].ID {
		t.Fatalf("mapping after failed rebuild = %+v, %v", remaining, err)
	}

	js.set(func(f *fakeJS) {
		f.assetID = "asset-1"
		f.assetDelay = 0
	})
	attempts = js.assetAttemptsCount()
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("forward after restoring identity: %v", err)
	}
	if got := js.assetAttemptsCount(); got != attempts+2 {
		t.Fatalf("rebuilt link asset attempts = %d, want %d", got, attempts+2)
	}
	if status, err := owner.Status(ctx); err != nil {
		t.Fatalf("Status after rebuild: %v", err)
	} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("status after rebuild = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}
}
