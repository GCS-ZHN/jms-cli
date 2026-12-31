//go:build linux || darwin

package runtime

import (
	"context"
	"net"
	"strconv"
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
