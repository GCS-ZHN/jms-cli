//go:build linux || darwin

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// fakeKoko is a loopback SSH server that emulates the KoKo behavior the
// runtime depends on: password auth with a JMS-{token} user, one no-PTY shell
// channel that runs a login shell (with banner and prompt), and direct-tcpip
// forwarding to the helper's loopback listener.
//
// transportssh.Dial always connects to port 2222, so the test binds
// 127.0.0.1:2222 and skips when that port is unavailable.
type fakeKoko struct {
	t  *testing.T
	ln net.Listener
	// hostKey is a test-only server key.
	cfg *xssh.ServerConfig

	mu            sync.Mutex
	conns         []xssh.Conn
	closed        bool
	users         []string
	shellsStarted int
	shellsActive  int
	directChans   int
}

func newFakeKoko(t *testing.T) (*fakeKoko, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:2222")
	if err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	signer, err := xssh.NewSignerFromKey(priv)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	f := &fakeKoko{t: t, ln: ln}
	f.cfg = &xssh.ServerConfig{
		PasswordCallback: func(c xssh.ConnMetadata, _ []byte) (*xssh.Permissions, error) {
			f.mu.Lock()
			f.users = append(f.users, c.User())
			f.mu.Unlock()
			if !strings.HasPrefix(c.User(), "JMS-") {
				return nil, errors.New("unexpected user")
			}
			return &xssh.Permissions{}, nil
		},
	}
	f.cfg.AddHostKey(signer)
	t.Cleanup(f.Close)
	go f.acceptLoop()
	return f, nil
}

func (f *fakeKoko) acceptLoop() {
	for {
		nc, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.serveConn(nc)
	}
}

func (f *fakeKoko) serveConn(nc net.Conn) {
	defer nc.Close()
	sconn, chans, reqs, err := xssh.NewServerConn(nc, f.cfg)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, sconn)
	f.mu.Unlock()
	go xssh.DiscardRequests(reqs)
	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			ch, sreqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			go f.handleSession(ch, sreqs)
		case "direct-tcpip":
			go f.handleDirect(newCh)
		default:
			_ = newCh.Reject(xssh.UnknownChannelType, "unsupported by fake koko")
		}
	}
	_ = sconn.Close()
}

// handleSession accepts exactly one shell request and runs a local login-shell
// stand-in. It emulates a banner and a prompt without a trailing newline, so
// the daemon's startup scanner must recover the helper's JSON from a
// prompt-prefixed line.
func (f *fakeKoko) handleSession(ch xssh.Channel, reqs <-chan *xssh.Request) {
	started := false
	defer func() {
		if !started {
			_ = ch.Close()
		}
	}()
	for req := range reqs {
		switch req.Type {
		case "shell":
			if started {
				_ = req.Reply(false, nil)
				continue
			}
			started = true
			_ = req.Reply(true, nil)
			go f.runShell(ch)
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (f *fakeKoko) runShell(ch xssh.Channel) {
	f.mu.Lock()
	f.shellsStarted++
	f.shellsActive++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.shellsActive--
		f.mu.Unlock()
	}()
	// Banner plus prompt without a newline, like a real login shell.
	_, _ = io.WriteString(ch, "Last login: fake koko banner\r\n")
	_, _ = io.WriteString(ch, "[user@fake-koko ~]$ ")
	br := bufio.NewReader(ch)
	line, err := br.ReadString('\n')
	if err != nil {
		_ = ch.Close()
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		_ = ch.Close()
		return
	}
	// Feed the child through an *os.File so Go's os/exec does not wait for a
	// stdin copy goroutine that could stay blocked on the still-open SSH
	// channel after the child exits (sshd/KoKo close the session on exit).
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		_ = ch.Close()
		return
	}
	go func() {
		_, _ = io.Copy(stdinW, br)
		_ = stdinW.Close()
	}()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Stdin = stdinR
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	runErr := cmd.Run()
	_ = stdinR.Close()
	_ = stdinW.Close()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		code = exitErr.ExitCode()
	} else if runErr != nil {
		code = 127
	}
	_, _ = ch.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = ch.Close()
}

// directTCPIPPayload is the RFC 4254 direct-tcpip channel payload.
type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (f *fakeKoko) handleDirect(newCh xssh.NewChannel) {
	var p directTCPIPPayload
	if err := xssh.Unmarshal(newCh.ExtraData(), &p); err != nil {
		_ = newCh.Reject(xssh.ConnectionFailed, "bad direct-tcpip payload")
		return
	}
	if p.DestAddr != "127.0.0.1" && p.DestAddr != "::1" && p.DestAddr != "localhost" {
		_ = newCh.Reject(xssh.Prohibited, "fake koko only forwards loopback")
		return
	}
	target, err := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 3*time.Second)
	if err != nil {
		_ = newCh.Reject(xssh.ConnectionFailed, "dial failed")
		return
	}
	ch, reqs, err := newCh.Accept()
	if err != nil {
		_ = target.Close()
		return
	}
	f.mu.Lock()
	f.directChans++
	f.mu.Unlock()
	go xssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(target, ch)
		if tc, ok := target.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, target)
		_ = ch.CloseWrite()
	}()
	wg.Wait()
	_ = ch.Close()
	_ = target.Close()
}

// stats returns users, started/active shells and direct-tcpip channel count.
func (f *fakeKoko) stats() (users []string, shellsStarted, shellsActive, directChans int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.users...), f.shellsStarted, f.shellsActive, f.directChans
}

// Close closes the listener and all SSH connections.
func (f *fakeKoko) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	conns := append([]xssh.Conn(nil), f.conns...)
	f.mu.Unlock()
	_ = f.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

// opStream adapts an Operation to io.ReadWriteCloser for pkg/sftp.
type opStream struct {
	op *Operation
}

func (s opStream) Read(p []byte) (int, error)  { return s.op.Stdout().Read(p) }
func (s opStream) Write(p []byte) (int, error) { return s.op.Stdin().Write(p) }
func (s opStream) Close() error {
	_ = s.op.Stdin().Close()
	return s.op.Close()
}

// TestRealSSHHelperEndToEnd exercises the production asset link: the daemon
// restores the session, revalidates the asset, creates a KoKo token, connects
// to the fake KoKo SSH server, starts the real helper package inside the
// no-PTY shell channel, verifies the announcement/ready handshake, and proxies
// exec/pty/stdio/sftp operations over direct-tcpip + RPC. Everything is local;
// no real JumpServer, credentials or keychain are involved.
func TestRealSSHHelperEndToEnd(t *testing.T) {
	js := newFakeJS(t)
	koko, err := newFakeKoko(t)
	if err != nil {
		t.Skipf("loopback port 2222 is unavailable for the fake KoKo server: %v", err)
	}
	t.Setenv("JMS_TEST_TUNNEL_REAL", "1")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command:              exe,
		Args:                 []string{fakeHelperMode},
		BuildInfo:            testBuildA,
		Protocol:             rpc.ProtocolVersion,
		RequiredCapabilities: []string{"exec", "pty", "stdio", "sftp"},
	}

	ctx := context.Background()
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start with real SSH/helper link: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != StateReady || status.Link != LinkUp {
		t.Fatalf("state = %s/%s, want ready/up", status.State, status.Link)
	}
	if status.Helper.BuildInfo != testBuildA || status.Helper.Protocol != rpc.ProtocolVersion {
		t.Fatalf("helper identity = %+v, want build %+v protocol %d", status.Helper, testBuildA, rpc.ProtocolVersion)
	}

	// The owner's observational helper probe uses the established SSH link and
	// the helper's reserved PING slot. It must succeed without being counted as
	// a business operation.
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status during probe: %v", err)
		}
		if status.Telemetry != nil && status.Telemetry.Probe != nil &&
			!status.Telemetry.Probe.LastAttemptFailed && status.Telemetry.Probe.Recent != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status probe telemetry = %+v, want a successful helper PING", status.Telemetry)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.ActiveOps != 0 {
		t.Fatalf("probe became an active operation: %d", status.ActiveOps)
	}
	if status.Helper.ServePID <= 0 || status.Helper.ServePort <= 0 || status.Helper.ServePort > 65535 {
		t.Fatalf("helper endpoint = %d/%d, want real loopback pid/port", status.Helper.ServePID, status.Helper.ServePort)
	}
	for _, want := range []string{"exec", "pty", "sftp", "stdio"} {
		if !supports(status.Capabilities, want) {
			t.Errorf("capability %q missing from %v", want, status.Capabilities)
		}
	}
	// One KoKo token and one shell channel for the single asset session.
	if assetReqs, tokenReqs, loginReqs := js.counts(); tokenReqs != 1 || loginReqs != 0 || assetReqs != 2 {
		t.Fatalf("API requests: asset=%d token=%d login=%d, want 2/1/0", assetReqs, tokenReqs, loginReqs)
	}
	users, started, _, _ := koko.stats()
	if started != 1 {
		t.Fatalf("shell channels started = %d, want 1 (one asset session)", started)
	}
	if len(users) != 1 || users[0] != "JMS-tok-1" {
		t.Fatalf("SSH auth users = %v, want [JMS-tok-1]", users)
	}

	// exec: real shell command, separate stdout/stderr, non-zero exit status.
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "printf 'hello-from-asset\\n'; printf 'err-line\\n' >&2; exit 4"})
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	out, errOut, st, werr := collectOp(t, op)
	if werr != nil || out != "hello-from-asset\n" || errOut != "err-line\n" || st.Code != 4 {
		t.Fatalf("exec = %q/%q/%+v/%v", out, errOut, st, werr)
	}

	// stdio: full-duplex stdin and half-close to a real remote process.
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "cat"})
	if err != nil {
		t.Fatalf("open stdio: %v", err)
	}
	if _, err := io.WriteString(op.Stdin(), "ping-over-real-stdio"); err != nil {
		t.Fatalf("write stdio: %v", err)
	}
	if err := op.Stdin().Close(); err != nil {
		t.Fatalf("close stdio stdin: %v", err)
	}
	out, errOut, st, werr = collectOp(t, op)
	if werr != nil || out != "ping-over-real-stdio" || errOut != "" || st.Code != 0 {
		t.Fatalf("stdio = %q/%q/%+v/%v", out, errOut, st, werr)
	}

	// stdio: separate stderr and non-zero exit.
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "printf 'out-line\\n'; printf 'err-line\\n' >&2; exit 6"})
	if err != nil {
		t.Fatalf("open stdio stderr: %v", err)
	}
	out, errOut, st, werr = collectOp(t, op)
	if werr != nil || out != "out-line\n" || errOut != "err-line\n" || st.Code != 6 {
		t.Fatalf("stdio stderr = %q/%q/%+v/%v", out, errOut, st, werr)
	}

	// A command that exits before stdout/stderr consumers keep up must not
	// turn late stdin writes/EOF into a spurious cancellation: the clean exit
	// status wins.
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "exit 0"})
	if err != nil {
		t.Fatalf("open stdio early-exit: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	_, _ = op.Stdin().Write([]byte("late stdin"))
	_ = op.Stdin().Close()
	out, errOut, st, werr = collectOp(t, op)
	if werr != nil || out != "" || errOut != "" || st.Code != 0 {
		t.Fatalf("stdio early-exit = %q/%q/%+v/%v, want clean exit 0", out, errOut, st, werr)
	}

	// pty: real PTY login shell, merged output, resize, exit status.
	op, err = client.Open(ctx, OperationSpec{Kind: OpPTY, Term: "xterm-256color", Cols: 100, Rows: 30})
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	var ptyMu sync.Mutex
	var ptyBuf bytes.Buffer
	ptyReadDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := op.Stdout().Read(buf)
			if n > 0 {
				ptyMu.Lock()
				ptyBuf.Write(buf[:n])
				ptyMu.Unlock()
			}
			if rerr != nil {
				ptyReadDone <- rerr
				return
			}
		}
	}()
	if err := op.Resize(120, 40); err != nil {
		t.Fatalf("pty Resize: %v", err)
	}
	if _, err := io.WriteString(op.Stdin(), "printf 'PTY_READY\\n'\n"); err != nil {
		t.Fatalf("write pty command: %v", err)
	}
	ptyDeadline := time.Now().Add(10 * time.Second)
	for {
		ptyMu.Lock()
		seen := strings.Contains(ptyBuf.String(), "PTY_READY")
		ptyMu.Unlock()
		if seen {
			break
		}
		if time.Now().After(ptyDeadline) {
			ptyMu.Lock()
			got := ptyBuf.String()
			ptyMu.Unlock()
			t.Fatalf("pty output did not contain PTY_READY; got %q", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := io.WriteString(op.Stdin(), "exit 0\n"); err != nil {
		t.Fatalf("write pty exit: %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 15*time.Second)
	st, werr = op.Wait(waitCtx)
	cancelWait()
	if werr != nil || st.Code != 0 {
		t.Fatalf("pty Wait = %+v, %v", st, werr)
	}
	select {
	case <-ptyReadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("pty stdout reader did not finish")
	}
	// Stderr of a PTY operation is merged and empty.
	if b, err := io.ReadAll(op.Stderr()); err != nil || len(b) != 0 {
		t.Fatalf("pty stderr = %q, %v (want empty EOF)", b, err)
	}
	_ = op.Close()

	// sftp: real system sftp-server through the helper's stdio bridge.
	if _, err := rpc.ResolveSFTPPath(""); err != nil {
		t.Logf("sftp-server unavailable on this host; skipping sftp subtest: %v", err)
	} else {
		op, err = client.Open(ctx, OperationSpec{Kind: OpSFTP})
		if err != nil {
			t.Fatalf("open sftp: %v", err)
		}
		// Drain stderr concurrently so a non-empty drained tail cannot block
		// the daemon's stderr pump.
		sftpErrCh := make(chan error, 1)
		go func() {
			_, rerr := io.Copy(io.Discard, op.Stderr())
			sftpErrCh <- rerr
		}()
		sftpClient, err := sftp.NewClientPipe(op.Stdout(), op.Stdin())
		if err != nil {
			_ = op.Close()
			t.Fatalf("sftp.NewClientPipe: %v", err)
		}
		wd, err := sftpClient.Getwd()
		if err != nil {
			_ = sftpClient.Close()
			_ = op.Close()
			t.Fatalf("sftp Getwd: %v", err)
		}
		if wd == "" {
			t.Errorf("sftp Getwd returned an empty path")
		}
		if err := sftpClient.Close(); err != nil {
			t.Logf("sftp client Close: %v", err)
		}
		waitCtx, cancelWait = context.WithTimeout(context.Background(), 15*time.Second)
		st, werr = op.Wait(waitCtx)
		cancelWait()
		if werr != nil || st.Code != 0 {
			t.Fatalf("sftp Wait = %+v, %v", st, werr)
		}
		select {
		case err := <-sftpErrCh:
			if err != nil {
				t.Fatalf("sftp stderr drain: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("sftp stderr drain did not finish")
		}
		_ = op.Close()
	}

	// The single asset session stayed one shell channel; direct-tcpip channels
	// carried the operations.
	users, started, active, direct := koko.stats()
	if started != 1 {
		t.Fatalf("shell channels started = %d after operations, want 1", started)
	}
	if active != 1 {
		t.Fatalf("active shell channels = %d while owner ready, want 1", active)
	}
	if direct < 5 {
		t.Fatalf("direct-tcpip channels = %d, want at least 5 (exec/stdio/ptty/sftp)", direct)
	}
	if len(users) != 1 {
		t.Fatalf("SSH auth attempts = %v, want a single token-auth connection", users)
	}
	if _, tokenReqs, loginReqs := js.counts(); tokenReqs != 1 || loginReqs != 0 {
		t.Fatalf("after operations: token=%d login=%d, want 1/0", tokenReqs, loginReqs)
	}

	// Down closes helper stdin, the helper exits, and the shell channel ends.
	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("Down: %v", err)
	}
	waitFor(t, 8*time.Second, "helper shell channel to end after Down", func() bool {
		_, _, activeShells, _ := koko.stats()
		return activeShells == 0
	})
	if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find after Down = %v, want ErrNotFound", err)
	}
}

// TestRealSSHForwardUsesHelperTCPRPC verifies that a port mapping on an owner
// with a real SSH transport uses the helper TCP operation and a direct-tcpip
// channel to the helper. The helper, not KoKo's channel EOF, dials the target
// and carries half-close. The local fake KoKo is protocol regression only, not
// real JumpServer acceptance evidence.
func TestRealSSHForwardUsesHelperTCPRPC(t *testing.T) {
	js := newFakeJS(t)
	koko, err := newFakeKoko(t)
	if err != nil {
		t.Skipf("loopback port 2222 is unavailable for the fake KoKo server: %v", err)
	}
	t.Setenv("JMS_TEST_TUNNEL_REAL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command: exe, Args: []string{fakeHelperMode},
		BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion,
		RequiredCapabilities: []string{"exec", "pty", "stdio", "sftp"},
	}
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	ctx := context.Background()
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("start owner with SSH: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	host, targetPort := startTCPEchoServer(t)
	mappings, err := client.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil {
		t.Fatalf("ForwardAdd over SSH owner: %v", err)
	}
	if len(mappings) != 1 || mappings[0].LocalPort == 0 {
		t.Fatalf("ForwardAdd mappings = %+v", mappings)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("helper TCP RPC forwarding: %v", err)
	}
	_, started, _, direct := koko.stats()
	if started != 1 || direct < 1 {
		t.Fatalf("fake KoKo stats = shells %d direct %d, want one shell and at least one direct channel", started, direct)
	}
	if _, err := client.ForwardRemove(ctx, []string{mappings[0].ID}, false); err != nil {
		t.Fatalf("remove mapping: %v", err)
	}
}

// TestRealSSHHelperRejectsMismatchedAnnouncement verifies that a helper whose
// build identity does not match the configured expectation is rejected before
// the RPC token is sent and before any direct-tcpip channel is opened.
func TestRealSSHHelperRejectsMismatchedAnnouncement(t *testing.T) {
	js := newFakeJS(t)
	koko, err := newFakeKoko(t)
	if err != nil {
		t.Skipf("loopback port 2222 is unavailable for the fake KoKo server: %v", err)
	}
	t.Setenv("JMS_TEST_TUNNEL_REAL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command:   exe,
		Args:      []string{fakeHelperMode},
		BuildInfo: testBuildB, // helper announces testBuildA
		Protocol:  rpc.ProtocolVersion,
	}
	_, err = mgr.Start(context.Background(), req)
	if !errors.Is(err, ErrHelper) {
		t.Fatalf("Start with mismatched helper build error = %v, want ErrHelper", err)
	}
	if !strings.Contains(err.Error(), "announcement") {
		t.Fatalf("error does not mention the announcement check: %v", err)
	}
	// A KoKo connection token was created for the SSH attempt, but no RPC
	// channel or helper session was ever established.
	waitFor(t, 5*time.Second, "failed helper to exit", func() bool {
		_, _, active, _ := koko.stats()
		return active == 0
	})
	if _, tokenReqs, loginReqs := js.counts(); tokenReqs != 1 || loginReqs != 0 {
		t.Fatalf("API requests after rejected helper: token=%d login=%d, want 1/0", tokenReqs, loginReqs)
	}
	_, _, _, direct := koko.stats()
	if direct != 0 {
		t.Fatalf("direct-tcpip channels after rejected helper = %d, want 0 (token must not be sent)", direct)
	}
	if _, err := mgr.Find(context.Background(), queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected helper left an owner: %v", err)
	}
	// The per-target lock must be released so a correct configuration works.
	req.Helper.BuildInfo = testBuildA
	client, err := mgr.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start with correct helper build after rejection: %v", err)
	}
	_ = mgr.Down(context.Background(), queryFor(req, testBuildA))
	_ = client
}

// TestRealSSHHelperMissingCommand verifies that a failing helper command is
// reported as ErrHelper with no leftover owner.
func TestRealSSHHelperMissingCommand(t *testing.T) {
	js := newFakeJS(t)
	koko, err := newFakeKoko(t)
	if err != nil {
		t.Skipf("loopback port 2222 is unavailable for the fake KoKo server: %v", err)
	}
	t.Setenv("JMS_TEST_TUNNEL_REAL", "1")
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command:   "/nonexistent/jms-helper-for-test",
		Args:      []string{"serve"},
		BuildInfo: testBuildA,
		Protocol:  rpc.ProtocolVersion,
	}
	_, err = mgr.Start(context.Background(), req)
	if !errors.Is(err, ErrHelper) {
		t.Fatalf("Start with missing helper command error = %v, want ErrHelper", err)
	}
	waitFor(t, 5*time.Second, "failed helper shell to exit", func() bool {
		_, _, active, _ := koko.stats()
		return active == 0
	})
	if _, err := mgr.Find(context.Background(), queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed helper command left an owner: %v", err)
	}
}

// TestRealSSHHelperCancelAndDeath exercises real cancellation of a running
// asset command, helper death detected by the daemon, and re-establishment of
// the link with fresh one-use tokens for the next operation.
func TestRealSSHHelperCancelAndDeath(t *testing.T) {
	js := newFakeJS(t)
	koko, err := newFakeKoko(t)
	if err != nil {
		t.Skipf("loopback port 2222 is unavailable for the fake KoKo server: %v", err)
	}
	t.Setenv("JMS_TEST_TUNNEL_REAL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command:   exe,
		Args:      []string{fakeHelperMode},
		BuildInfo: testBuildA,
		Protocol:  rpc.ProtocolVersion,
	}
	ctx := context.Background()
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	// Cancel a real long-running command: rpc CANCEL must terminate the
	// helper's process group and report cancellation without ending the owner.
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "sleep 30"})
	if err != nil {
		t.Fatalf("open sleep: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	op.Cancel()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 15*time.Second)
	_, werr := op.Wait(waitCtx)
	cancelWait()
	if !errors.Is(werr, ErrCancelled) {
		t.Fatalf("cancelled exec error = %v, want ErrCancelled", werr)
	}
	_ = op.Close()
	afterCancel, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after cancel: %v", err)
	}
	if afterCancel.State != StateReady || afterCancel.ActiveOps != 0 {
		t.Fatalf("status after cancel = %s active=%d, want ready/0", afterCancel.State, afterCancel.ActiveOps)
	}

	// Kill the real helper process: the daemon must observe link death.
	oldPid := afterCancel.Helper.ServePID
	if oldPid <= 0 {
		t.Fatal("helper serve pid missing before death")
	}
	proc, err := os.FindProcess(oldPid)
	if err != nil {
		t.Fatalf("FindProcess(%d): %v", oldPid, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill helper %d: %v", oldPid, err)
	}
	waitFor(t, 10*time.Second, "daemon to observe helper death", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.State == StateDegraded && st.Link == LinkDown && st.Helper.ServePID == 0
	})

	// The next new operation re-establishes the link with a fresh token and a
	// new helper process, then succeeds.
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "printf 'recovered\\n'"})
	if err != nil {
		t.Fatalf("open after helper death: %v", err)
	}
	out, errOut, st, werr := collectOp(t, op)
	if werr != nil || out != "recovered\n" || errOut != "" || st.Code != 0 {
		t.Fatalf("exec after helper death = %q/%q/%+v/%v", out, errOut, st, werr)
	}
	recovered, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after re-ensure: %v", err)
	}
	if recovered.State != StateReady || recovered.Link != LinkUp {
		t.Fatalf("state after re-ensure = %s/%s, want ready/up", recovered.State, recovered.Link)
	}
	if recovered.Helper.ServePID == 0 || recovered.Helper.ServePID == oldPid {
		t.Fatalf("serve pid after re-ensure = %d, want a new live helper (old %d)", recovered.Helper.ServePID, oldPid)
	}
	if _, tokenReqs, loginReqs := js.counts(); tokenReqs != 2 || loginReqs != 0 {
		t.Fatalf("after re-ensure: token=%d login=%d, want 2/0 (fresh token, no login)", tokenReqs, loginReqs)
	}
	users, started, _, _ := koko.stats()
	if started != 2 || len(users) != 2 {
		t.Fatalf("shell channels=%d auth=%d, want 2/2 (initial + re-ensure)", started, len(users))
	}

	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("Down: %v", err)
	}
	waitFor(t, 8*time.Second, "remaining helper shell to end", func() bool {
		_, _, active, _ := koko.stats()
		return active == 0
	})
}
