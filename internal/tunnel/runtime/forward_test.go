package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func newForwardTestDaemon(t *testing.T) *daemon {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{
		ctx: ctx, cancel: cancel, activityCh: make(chan struct{}, 1),
		shutdownCh: make(chan struct{}), lastActivity: time.Now(),
	}
	d.forwards = newForwardManager(d)
	t.Cleanup(func() {
		cancel()
		d.forwards.closeAll()
		d.forwards.wait()
	})
	return d
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("reserve local port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestForwardManagerBindPersistAndRemove(t *testing.T) {
	d := newForwardTestDaemon(t)
	// A temporarily failed authentication diagnostic must not block adding
	// listener mappings (listeners do not contact JumpServer).
	d.markAuthFailure()
	port := freeTCPPort(t)
	spec := ForwardSpec{
		LocalPort: port, TargetHost: "127.0.0.1", TargetPort: 9, MaxConnections: 2,
	}
	mappings, err := d.forwards.add([]ForwardSpec{spec}, false, nil)
	if err != nil {
		t.Fatalf("add mapping: %v", err)
	}
	if len(mappings) != 1 {
		t.Fatalf("mappings = %+v, want one", mappings)
	}
	m := mappings[0]
	if m.Bind != "127.0.0.1" || m.LocalPort != port || m.Active != 0 || m.Exposed {
		t.Fatalf("mapping = %+v, want effective loopback %s:%d", m, "127.0.0.1", port)
	}
	if d.forwardListeners != 1 || d.forwardCount != 1 {
		t.Fatalf("owner forward counters = listeners %d / count %d, want 1/1", d.forwardListeners, d.forwardCount)
	}

	// The exact explicit mapping is idempotent and does not create a second
	// listener.
	again, err := d.forwards.add([]ForwardSpec{spec}, false, nil)
	if err != nil {
		t.Fatalf("repeat add: %v", err)
	}
	if len(again) != 1 || again[0].ID != m.ID {
		t.Fatalf("repeat add = %+v, want original %s", again, m.ID)
	}
	if d.forwardListeners != 1 {
		t.Fatalf("listeners after repeat = %d, want 1", d.forwardListeners)
	}

	// A conflicting destination on the same local endpoint must fail.
	conflict := spec
	conflict.TargetPort = 10
	if _, err := d.forwards.add([]ForwardSpec{conflict}, false, nil); !errors.Is(err, ErrForward) {
		t.Fatalf("conflicting add error = %v, want ErrForward", err)
	}

	// A failed multi-mapping request rolls back its already-bound listener.
	extraPort := freeTCPPort(t)
	if _, err := d.forwards.add([]ForwardSpec{
		{Bind: "127.0.0.1", LocalPort: extraPort, TargetHost: "127.0.0.1", TargetPort: 8},
		conflict,
	}, false, nil); !errors.Is(err, ErrForward) {
		t.Fatalf("partial add error = %v, want ErrForward", err)
	}
	if got := len(d.forwards.list()); got != 1 {
		t.Fatalf("mappings after rollback = %d, want 1", got)
	}

	remaining, owners, removed, err := d.forwards.remove([]string{m.ID}, false, nil)
	if err != nil {
		t.Fatalf("remove mapping: %v", err)
	}
	if removed != 1 || len(remaining) != 0 || len(owners) != 0 {
		t.Fatalf("remove = remaining %v owners %v removed %d", remaining, owners, removed)
	}
	if d.forwardListeners != 0 {
		t.Fatalf("listeners after remove = %d, want 0", d.forwardListeners)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("removed mapping still accepts TCP connections")
	}
}

func TestForwardManagerHoldsOwnerUntilLastMappingRemoved(t *testing.T) {
	d := newForwardTestDaemon(t)
	d.idleTimeout = 30 * time.Millisecond
	d.lastActivity = time.Now().Add(-time.Hour)
	if _, err := d.forwards.add([]ForwardSpec{
		{LocalPort: 0, TargetHost: "127.0.0.1", TargetPort: 9},
	}, false, nil); err != nil {
		t.Fatalf("add mapping: %v", err)
	}
	// A failed authentication attempt does not release the listener hold.
	d.markAuthFailure()
	idleDone := make(chan struct{})
	go func() {
		d.idleLoop()
		close(idleDone)
	}()
	select {
	case <-d.shutdownCh:
		t.Fatal("owner idle-expired while a mapping was still held")
	case <-time.After(100 * time.Millisecond):
	}
	ids := make([]string, 0)
	for _, mapping := range d.forwards.list() {
		ids = append(ids, mapping.ID)
	}
	if _, _, _, err := d.forwards.remove(ids, false, nil); err != nil {
		t.Fatalf("remove last mapping: %v", err)
	}
	select {
	case <-d.shutdownCh:
	case <-time.After(time.Second):
		t.Fatal("owner did not resume idle expiry after its last mapping was removed")
	}
	<-idleDone
}

func tcpConnPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan *net.TCPConn, 1)
	go func() {
		conn, err := ln.AcceptTCP()
		if err == nil {
			accepted <- conn
		}
	}()
	clientConn, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	var serverConn *net.TCPConn
	select {
	case serverConn = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("accept timed out")
	}
	return clientConn, serverConn
}

func TestBridgeForwardIndependentHalfClose(t *testing.T) {
	for _, targetFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "local-first", true: "target-first"}[targetFirst], func(t *testing.T) {
			localApp, localBridge := tcpConnPair(t)
			targetBridge, targetApp := tcpConnPair(t)
			defer localApp.Close()
			defer targetApp.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				bridgeForward(ctx, localBridge, targetBridge)
				close(done)
			}()

			if targetFirst {
				if _, err := targetApp.Write([]byte("response")); err != nil {
					t.Fatalf("target write: %v", err)
				}
				if err := targetApp.CloseWrite(); err != nil {
					t.Fatalf("target CloseWrite: %v", err)
				}
				got, err := io.ReadAll(localApp)
				if err != nil {
					t.Fatalf("local read response: %v", err)
				}
				if string(got) != "response" {
					t.Fatalf("local read = %q, want response", got)
				}
				if _, err := localApp.Write([]byte("late-request")); err != nil {
					t.Fatalf("local write after target half-close: %v", err)
				}
				if err := localApp.CloseWrite(); err != nil {
					t.Fatalf("local CloseWrite: %v", err)
				}
				got, err = io.ReadAll(targetApp)
				if err != nil {
					t.Fatalf("target read late request: %v", err)
				}
				if string(got) != "late-request" {
					t.Fatalf("target read = %q, want late-request", got)
				}
			} else {
				if _, err := localApp.Write([]byte("request")); err != nil {
					t.Fatalf("local write: %v", err)
				}
				if err := localApp.CloseWrite(); err != nil {
					t.Fatalf("local CloseWrite: %v", err)
				}
				got, err := io.ReadAll(targetApp)
				if err != nil {
					t.Fatalf("target read request: %v", err)
				}
				if string(got) != "request" {
					t.Fatalf("target read = %q, want request", got)
				}
				if _, err := targetApp.Write([]byte("response")); err != nil {
					t.Fatalf("target write: %v", err)
				}
				if err := targetApp.CloseWrite(); err != nil {
					t.Fatalf("target CloseWrite: %v", err)
				}
				got, err = io.ReadAll(localApp)
				if err != nil {
					t.Fatalf("local read response: %v", err)
				}
				if string(got) != "response" {
					t.Fatalf("local read = %q, want response", got)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("bridge did not finish after both directions ended")
			}
		})
	}
}

func TestBridgeForwardContextCancellationClosesBothEnds(t *testing.T) {
	localApp, localBridge := tcpConnPair(t)
	targetBridge, targetApp := tcpConnPair(t)
	defer localApp.Close()
	defer targetApp.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		bridgeForward(ctx, localBridge, targetBridge)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bridge did not finish after cancellation")
	}
	_ = localApp.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := localApp.Read(make([]byte, 1)); err == nil {
		t.Fatal("local peer still readable after cancellation")
	}
}

func TestNormalizeForwardSpecRejectsInvalidMappings(t *testing.T) {
	good := ForwardSpec{LocalPort: 0, TargetHost: "localhost", TargetPort: 5432}
	normalized, err := NormalizeForwardSpec(good)
	if err != nil {
		t.Fatalf("normalize good spec: %v", err)
	}
	if normalized.Bind != "127.0.0.1" || normalized.MaxConnections != DefaultForwardMaxConnections {
		t.Fatalf("normalized = %+v", normalized)
	}
	bad := []ForwardSpec{
		{LocalPort: 1, TargetHost: "", TargetPort: 1},
		{LocalPort: 1, TargetHost: "127.0.0.1", TargetPort: 0},
		{LocalPort: 1, TargetHost: "bad\nhost", TargetPort: 1},
		{LocalPort: 1, TargetHost: "127.0.0.1", TargetPort: 1, MaxConnections: -1},
		{Bind: "example.com", LocalPort: 1, TargetHost: "127.0.0.1", TargetPort: 1},
	}
	for _, spec := range bad {
		if _, err := NormalizeForwardSpec(spec); !errors.Is(err, ErrForward) {
			t.Errorf("normalize(%+v) error = %v, want ErrForward", spec, err)
		}
	}
}

func startTCPEchoServer(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func echoRoundTrip(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("forward-through-owner")); err != nil {
		return err
	}
	buf := make([]byte, len("forward-through-owner"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return err
	}
	if string(buf) != "forward-through-owner" {
		return fmt.Errorf("echo = %q", buf)
	}
	return nil
}
