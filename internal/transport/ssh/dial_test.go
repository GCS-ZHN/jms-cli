package ssh

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

func TestDialOptionsDefaults(t *testing.T) {
	got := (DialOptions{}).withDefaults()
	want := DialOptions{
		Protocol:          "ssh",
		ConnectMethod:     "web_cli",
		ConnectTimeout:    DefaultConnectTimeout,
		KeepaliveInterval: DefaultKeepaliveInterval,
	}
	if got != want {
		t.Fatalf("DialOptions{}.withDefaults() = %+v, want %+v", got, want)
	}
	if got.ConnectTimeout != 15*time.Second || got.KeepaliveInterval != 30*time.Second {
		t.Fatalf("unexpected defaults: connect=%v keepalive=%v", got.ConnectTimeout, got.KeepaliveInterval)
	}

	// Explicit values must be preserved, including a custom connect_method with
	// an empty protocol (which still defaults to "ssh" for the SFTP case).
	custom := (DialOptions{ConnectMethod: "web_sftp", ConnectTimeout: 2 * time.Second, KeepaliveInterval: 5 * time.Second}).withDefaults()
	if custom.Protocol != "ssh" || custom.ConnectMethod != "web_sftp" ||
		custom.ConnectTimeout != 2*time.Second || custom.KeepaliveInterval != 5*time.Second {
		t.Fatalf("custom options normalized to %+v", custom)
	}
}

func TestDialDefaultsAndRawClientUse(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		if ex.command != "ping" {
			ex.writeErr("unexpected command\n")
			ex.exitCode = 2
			return
		}
		ex.write("pong\n")
	})

	sess := newFakeSession("https://jump.example.com:443")
	opts := defaultOpenOptions()
	// The default Host/port path must ask for port 2222, not the HTTP(S) port.
	opts.dial = srv.dialerExpecting(t, "tcp", "jump.example.com:2222")

	conn, err := dialConn(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("dialConn: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("Cleanup Close: %v", err)
		}
	})

	if conn.Client == nil {
		t.Fatal("Conn.Client is nil")
	}
	if conn.keepaliveInterval != DefaultKeepaliveInterval {
		t.Errorf("keepaliveInterval = %v, want %v", conn.keepaliveInterval, DefaultKeepaliveInterval)
	}

	snap := sess.snapshot()
	if snap.calls != 1 {
		t.Fatalf("token calls = %d, want 1", snap.calls)
	}
	if snap.protocols[0] != "ssh" || snap.connectMethods[0] != "web_cli" {
		t.Errorf("token request = (%q, %q), want (ssh, web_cli)", snap.protocols[0], snap.connectMethods[0])
	}
	if snap.assets[0] != testAsset {
		t.Errorf("token asset = %+v, want %+v", snap.assets[0], testAsset)
	}

	records := srv.authRecords()
	if len(records) != 1 || records[0].user != "JMS-token-1" || records[0].password != "secret-1" {
		t.Errorf("auth records = %+v, want JMS-token-1/secret-1", records)
	}

	// The raw client is usable directly by SFTP/ssh-pipe style callers.
	session, err := conn.Client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	out, err := session.Output("ping")
	_ = session.Close()
	if err != nil {
		t.Fatalf("session.Output: %v", err)
	}
	if string(out) != "pong\n" {
		t.Errorf("Output = %q, want %q", out, "pong\n")
	}

	// Close is idempotent and releases keepalive state.
	if err := conn.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-conn.done:
	default:
		t.Error("Conn.done is not closed after Close")
	}
	select {
	case <-conn.connClosed:
	case <-time.After(2 * time.Second):
		t.Error("Conn.connClosed did not close after Close")
	}
	if _, err := conn.Client.NewSession(); err == nil {
		t.Error("NewSession succeeded after Conn.Close")
	}
}

func TestDialCustomProtocolConnectMethodAndKeepalive(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), nil)

	sess := newFakeSession("https://jump.example.com")
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()
	// SFTP uses Protocol "ssh" with ConnectMethod "web_sftp". Leave Protocol
	// empty here to prove it still defaults to "ssh".
	opts.DialOptions = DialOptions{
		ConnectMethod:     "web_sftp",
		KeepaliveInterval: 10 * time.Millisecond,
	}

	conn, err := dialConn(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("dialConn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	snap := sess.snapshot()
	if snap.calls != 1 {
		t.Fatalf("token calls = %d, want 1", snap.calls)
	}
	if snap.protocols[0] != "ssh" || snap.connectMethods[0] != "web_sftp" {
		t.Errorf("token request = (%q, %q), want (ssh, web_sftp)", snap.protocols[0], snap.connectMethods[0])
	}
	if snap.assets[0] != testAsset {
		t.Errorf("token asset = %+v, want %+v", snap.assets[0], testAsset)
	}
	if conn.keepaliveInterval != 10*time.Millisecond {
		t.Errorf("keepaliveInterval = %v, want 10ms", conn.keepaliveInterval)
	}

	// The connection-level keepalive runs at the configured interval even with
	// no active channels, and the server's failure reply does not kill it.
	waitFor(t, 3*time.Second, func() bool { return srv.keepaliveCount() >= 3 })

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Allow any already-sent packet to reach the server before sampling.
	time.Sleep(50 * time.Millisecond)
	stoppedAt := srv.keepaliveCount()
	time.Sleep(100 * time.Millisecond)
	if got := srv.keepaliveCount(); got != stoppedAt {
		t.Errorf("keepalive continued after Conn.Close: count %d -> %d", stoppedAt, got)
	}
}

func TestDialRetriesWithFreshToken(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), nil)
	srv.failNextConnections(1)

	sess := newFakeSession("https://jump.example.com")
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()

	conn, err := dialConn(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("dialConn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	snap := sess.snapshot()
	if snap.calls != 2 {
		t.Fatalf("token calls = %d, want 2", snap.calls)
	}
	if snap.tokens[0].ID == snap.tokens[1].ID || snap.tokens[0].Value == snap.tokens[1].Value {
		t.Errorf("tokens were reused across attempts: %+v", snap.tokens)
	}
	for i := range snap.protocols {
		if snap.protocols[i] != "ssh" || snap.connectMethods[i] != "web_cli" {
			t.Errorf("attempt %d token request = (%q, %q), want (ssh, web_cli)",
				i, snap.protocols[i], snap.connectMethods[i])
		}
	}

	records := srv.authRecords()
	if len(records) != 1 {
		t.Fatalf("auth attempts = %d, want 1 (first TCP connection was dropped pre-handshake)", len(records))
	}
	if records[0].user != "JMS-token-2" || records[0].password != "secret-2" {
		t.Errorf("auth = %q/%q, want JMS-token-2/secret-2", records[0].user, records[0].password)
	}
}

func TestDialConnectTimeoutAndContextCancellation(t *testing.T) {
	t.Run("ConnectTimeout honored and retried", func(t *testing.T) {
		stall := newStallServer(t)
		sess := newFakeSession("https://jump.example.com")
		opts := defaultOpenOptions()
		opts.dial = stall.dialer()
		opts.DialOptions = DialOptions{ConnectTimeout: 100 * time.Millisecond}

		start := time.Now()
		_, err := dialConn(context.Background(), sess, testAsset, opts)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("dialConn succeeded against a stalled handshake")
		}
		if !errors.Is(err, ErrConnect) {
			t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("an internal ConnectTimeout must not look like a caller deadline: %v", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Errorf("token calls = %d, want 2 (fresh token per attempt)", got)
		}
		if elapsed > 5*time.Second {
			t.Errorf("two bounded attempts took %v", elapsed)
		}
		assertNoSecretLeak(t, err, "secret-1", "secret-2", "token-1", "token-2")
	})

	t.Run("shorter caller deadline wins and prevents retry", func(t *testing.T) {
		stall := newStallServer(t)
		sess := newFakeSession("https://jump.example.com")
		opts := defaultOpenOptions()
		opts.dial = stall.dialer()
		opts.DialOptions = DialOptions{ConnectTimeout: 5 * time.Second}

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := dialConn(ctx, sess, testAsset, opts)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("dialConn succeeded against a stalled handshake")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err = %v", err)
		}
		if !errors.Is(err, ErrConnect) {
			t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
		}
		if got := sess.tokenCallCount(); got != 1 {
			t.Errorf("token calls = %d, want 1 (no retry after the context ended)", got)
		}
		if elapsed > 3*time.Second {
			t.Errorf("dialConn took %v; context deadline did not bound the handshake", elapsed)
		}
	})
}

func TestDialPeerCloseStopsKeepalive(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), nil)
	sess := newFakeSession("https://jump.example.com")
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()
	opts.DialOptions = DialOptions{KeepaliveInterval: 5 * time.Millisecond}

	conn, err := dialConn(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("dialConn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Ensure the connection is established and keepalive is active.
	waitFor(t, 3*time.Second, func() bool { return srv.keepaliveCount() >= 2 })

	srv.closeConnections()

	select {
	case <-conn.connClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("connection watcher did not observe the peer close")
	}

	// Both the watcher and keepalive goroutines must exit on peer close,
	// without the caller having to call Close first.
	stopped := make(chan struct{})
	go func() {
		conn.keepaliveWG.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("keepalive goroutines did not stop after peer close")
	}

	// Close after a peer close is still idempotent and reports success.
	if err := conn.Close(); err != nil {
		t.Errorf("first Close after peer close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("second Close after peer close: %v", err)
	}
}

func TestDialNoRetryAfterOperationFailure(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		switch ex.command {
		case "drop":
			ex.write("before-drop\n")
			ex.dropConn = true
		case "after":
			ex.write("ok\n")
		default:
			ex.writeErr("unexpected command\n")
			ex.exitCode = 2
		}
	})

	sess := newFakeSession("https://jump.example.com")
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()

	conn, err := dialConn(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("dialConn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	session, err := conn.Client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if err := session.Run("drop"); err == nil {
		t.Fatal("session.Run succeeded after the server dropped the connection")
	}
	_ = session.Close()

	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls after a command failure = %d, want 1 (no retry after a command was sent)", got)
	}

	// A later operation on the dead connection also reports failure without
	// triggering a reconnect or another token.
	if second, err := conn.Client.NewSession(); err == nil {
		if err := second.Run("after"); err == nil {
			t.Error("session.Run succeeded on a dead transport")
		}
		_ = second.Close()
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls after a second operation = %d, want 1", got)
	}

	if err := conn.Close(); err != nil {
		t.Errorf("Close after remote drop: %v", err)
	}
}

func TestDialExportedEntryPointRejectsInvalidBaseURL(t *testing.T) {
	sess := newFakeSession("")
	if _, err := Dial(context.Background(), sess, testAsset, DialOptions{}); err == nil {
		t.Fatal("Dial with an empty base URL succeeded, want error")
	} else if !errors.Is(err, ErrConnect) {
		t.Errorf("Dial error = %v, want ErrConnect", err)
	}
	if got := sess.tokenCallCount(); got != 0 {
		t.Errorf("token calls = %d, want 0", got)
	}
}

// TestExportedDialAndOpenOnDefaultPort exercises the exported Dial/Open
// entry points through the real network dialer and the fixed KoKo port 2222.
// It binds an in-process stand-in on 127.0.0.1:2222 and skips cleanly if that
// port is already in use, so it never talks to a real JumpServer.
func TestExportedDialAndOpenOnDefaultPort(t *testing.T) {
	if _, err := newTestServerOn(t, "127.0.0.1:2222", acceptTokenCall(nil), func(ex *testExec) {
		ex.write("open-ok\n")
	}); err != nil {
		t.Skipf("cannot bind 127.0.0.1:2222 for a local KoKo stand-in: %v", err)
	}

	// Exported Dial: options plumbing, raw client use and default-port dialing.
	dialSess := newFakeSession("https://127.0.0.1:443")
	conn, err := Dial(context.Background(), dialSess, testAsset, DialOptions{
		Protocol:          "ssh",
		ConnectMethod:     "web_sftp",
		ConnectTimeout:    3 * time.Second,
		KeepaliveInterval: time.Second,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	snap := dialSess.snapshot()
	if snap.calls != 1 || len(snap.protocols) != 1 || len(snap.connectMethods) != 1 ||
		snap.protocols[0] != "ssh" || snap.connectMethods[0] != "web_sftp" {
		t.Errorf("Dial token request = calls %d, protocols %v, methods %v; want 1, ssh, web_sftp",
			snap.calls, snap.protocols, snap.connectMethods)
	}
	if conn.Client == nil {
		t.Error("Dial returned a nil Client")
	}
	if err := conn.Close(); err != nil {
		t.Errorf("first Conn.Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("second Conn.Close: %v", err)
	}

	// Exported Open: default token values and fixed KoKo port 2222 even though
	// the base URL carries a different HTTP port.
	openSess := newFakeSession("http://127.0.0.1:8080/base")
	term, err := Open(context.Background(), openSess, testAsset)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := term.Close(); err != nil {
			t.Errorf("terminal Close: %v", err)
		}
	})
	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if string(res.Stdout) != "open-ok\n" {
		t.Errorf("Stdout = %q, want open-ok\\n", res.Stdout)
	}
	openSnap := openSess.snapshot()
	if openSnap.calls != 1 || len(openSnap.protocols) != 1 || len(openSnap.connectMethods) != 1 ||
		openSnap.protocols[0] != "ssh" || openSnap.connectMethods[0] != "web_cli" {
		t.Errorf("Open token request = calls %d, protocols %v, methods %v; want 1, ssh, web_cli",
			openSnap.calls, openSnap.protocols, openSnap.connectMethods)
	}

	// Registry routing uses the same default connection path.
	regSess := newFakeSession("https://127.0.0.1")
	regTerm, err := transport.OpenBackend(context.Background(), "ssh", regSess, testAsset)
	if err != nil {
		t.Fatalf("OpenBackend(ssh): %v", err)
	}
	if err := regTerm.Close(); err != nil {
		t.Errorf("registry terminal Close: %v", err)
	}
	if got := regSess.tokenCallCount(); got != 1 {
		t.Errorf("registry OpenBackend token calls = %d, want 1", got)
	}
}

func TestBackendRegistration(t *testing.T) {
	names := transport.ListBackends()
	found := false
	for _, name := range names {
		if name == "ssh" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("transport.ListBackends() = %v, want it to contain ssh", names)
	}

	caps := transport.BackendCapabilities("ssh")
	wantCaps := []transport.Capability{transport.CapabilityExec, transport.CapabilityInteractive}
	if !reflect.DeepEqual(caps, wantCaps) {
		t.Fatalf("BackendCapabilities(ssh) = %v, want %v", caps, wantCaps)
	}

	// The registered factory must be Open: routing through the registry with
	// an unusable base URL returns Open's ErrConnect before any token call.
	sess := newFakeSession("")
	if _, err := transport.OpenBackend(context.Background(), "ssh", sess, testAsset); !errors.Is(err, ErrConnect) {
		t.Errorf("registry OpenBackend(ssh) error = %v, want ErrConnect", err)
	}
	if got := sess.tokenCallCount(); got != 0 {
		t.Errorf("registry OpenBackend(ssh) token calls = %d, want 0", got)
	}

	autoSess := newFakeSession("")
	if _, err := transport.OpenBackend(context.Background(), "auto", autoSess, testAsset); !errors.Is(err, ErrConnect) {
		t.Errorf("registry OpenBackend(auto) error = %v, want ErrConnect from ssh backend", err)
	}
}
