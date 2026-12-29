//go:build linux || darwin

package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// safeBuffer is a concurrency-safe bytes.Buffer.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lineReader delivers helper stdout lines and keeps a history for leak checks.
type lineReader struct {
	ch      chan string
	mu      sync.Mutex
	history []string
}

func startLineReader(r io.Reader) *lineReader {
	lr := &lineReader{ch: make(chan string, 64)}
	go func() {
		defer close(lr.ch)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if len(line) > 0 {
				text := strings.TrimRight(line, "\r\n")
				lr.mu.Lock()
				lr.history = append(lr.history, text)
				lr.mu.Unlock()
				lr.ch <- text
			}
			if err != nil {
				return
			}
		}
	}()
	return lr
}

func (lr *lineReader) next(t *testing.T, timeout time.Duration) string {
	t.Helper()
	select {
	case line, ok := <-lr.ch:
		if !ok {
			t.Fatal("helper stdout closed while waiting for a startup line")
		}
		return line
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a helper stdout line")
		return ""
	}
}

func (lr *lineReader) tryNext(timeout time.Duration) (string, bool) {
	select {
	case line, ok := <-lr.ch:
		return line, ok
	case <-time.After(timeout):
		return "", false
	}
}

func (lr *lineReader) all() string {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	return strings.Join(lr.history, "\n")
}

// collector drains a reader in the background.
type collector struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	done chan struct{}
	err  error
}

func collect(r io.Reader) *collector {
	c := &collector{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				c.mu.Lock()
				c.buf.Write(buf[:n])
				c.mu.Unlock()
			}
			if err != nil {
				c.mu.Lock()
				c.err = err
				c.mu.Unlock()
				return
			}
		}
	}()
	return c
}

func (c *collector) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func (c *collector) WaitFor(t *testing.T, substr string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data := c.Bytes()
		if bytes.Contains(data, []byte(substr)) {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in %q", substr, data)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *collector) WaitDone(t *testing.T, timeout time.Duration) ([]byte, error) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for reader; have %q", c.Bytes())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...), c.err
}

// helperRun drives one in-process helper over real pipes and loopback TCP.
type helperRun struct {
	t       *testing.T
	srv     *Server
	stdinW  *io.PipeWriter
	lines   *lineReader
	stderr  *safeBuffer
	ctx     context.Context
	cancel  context.CancelFunc
	runDone chan struct{}
	runErr  error
	ready   Ready
}

// startHelper starts a helper with default test configuration. The optional
// mutate callback adjusts the Config before NewServer.
func startHelper(t *testing.T, mutate func(*Config)) *helperRun {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stderr := &safeBuffer{}
	cfg := Config{
		Listen:           "127.0.0.1:0",
		Build:            testHelperBuild,
		Shell:            "/bin/sh",
		TerminateGrace:   500 * time.Millisecond,
		HandshakeTimeout: 2 * time.Second,
		Stdin:            stdinR,
		Stdout:           stdoutW,
		Stderr:           stderr,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		_ = stdinW.Close()
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = stdoutR.Close()
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &helperRun{
		t:       t,
		srv:     srv,
		stdinW:  stdinW,
		stderr:  stderr,
		ctx:     ctx,
		cancel:  cancel,
		runDone: make(chan struct{}),
	}
	h.lines = startLineReader(stdoutR)
	go func() {
		h.runErr = srv.Run(ctx)
		close(h.runDone)
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		cancel()
		select {
		case <-h.runDone:
		case <-time.After(12 * time.Second):
			t.Errorf("helper Run did not return during cleanup")
		}
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stdinR.Close()
	})
	return h
}

func (h *helperRun) waitRun(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-h.runDone:
		return h.runErr
	case <-time.After(timeout):
		t.Fatal("helper Run did not return")
		return nil
	}
}

func (h *helperRun) readAnnouncement(t *testing.T) Announcement {
	t.Helper()
	line := h.lines.next(t, 6*time.Second)
	ann, err := ParseAnnouncement([]byte(line))
	if err != nil {
		t.Fatalf("ParseAnnouncement(%q): %v", line, err)
	}
	return ann
}

func (h *helperRun) expectPrompt(t *testing.T) string {
	t.Helper()
	line := h.lines.next(t, 6*time.Second)
	if !IsTokenPrompt([]byte(line)) {
		t.Fatalf("startup line = %q, want token prompt %q", line, TokenPrompt)
	}
	return line
}

func (h *helperRun) sendToken(t *testing.T, token string) {
	t.Helper()
	if _, err := io.WriteString(h.stdinW, token+"\n"); err != nil {
		t.Fatalf("write token to helper stdin: %v", err)
	}
}

func (h *helperRun) readReady(t *testing.T) Ready {
	t.Helper()
	line := h.lines.next(t, 6*time.Second)
	ready, err := ParseReady([]byte(line))
	if err != nil {
		t.Fatalf("ParseReady(%q): %v", line, err)
	}
	return ready
}

// handshake performs the full happy-path startup sequence and stores ready.
func (h *helperRun) handshake(t *testing.T) (Announcement, Ready) {
	t.Helper()
	ann := h.readAnnouncement(t)
	if err := CheckAnnouncement(ann, testHelperBuild, rpc.CapExec, rpc.CapPTY, rpc.CapStdio, rpc.CapSFTP); err != nil {
		t.Fatalf("CheckAnnouncement: %v", err)
	}
	h.expectPrompt(t)
	h.sendToken(t, testHelperToken)
	ready := h.readReady(t)
	if err := CheckReady(ready, ann, testHelperBuild); err != nil {
		t.Fatalf("CheckReady: %v", err)
	}
	h.ready = ready
	return ann, ready
}

func (h *helperRun) address() string {
	return net.JoinHostPort(h.ready.Host, strconv.Itoa(h.ready.Port))
}

// dialRPC opens one loopback TCP RPC connection with the given token.
func (h *helperRun) dialRPC(t *testing.T, token string, mutate func(*rpc.ClientConfig)) *rpc.Client {
	t.Helper()
	if h.ready.Port == 0 {
		t.Fatal("helper is not ready")
	}
	conn, err := net.DialTimeout("tcp", h.address(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial helper %s: %v", h.address(), err)
	}
	cfg := rpc.ClientConfig{
		Token:            token,
		Build:            testHelperBuild,
		HandshakeTimeout: 2 * time.Second,
		CancelGrace:      2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	client, err := rpc.NewClient(conn, cfg)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("rpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// waitPing polls until a fresh client can authenticate and ping the helper.
func (h *helperRun) waitPing(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", h.address(), 500*time.Millisecond)
		if err != nil {
			lastErr = err
			time.Sleep(20 * time.Millisecond)
			continue
		}
		client, err := rpc.NewClient(conn, rpc.ClientConfig{
			Token:            testHelperToken,
			Build:            testHelperBuild,
			HandshakeTimeout: 2 * time.Second,
		})
		if err != nil {
			_ = conn.Close()
			lastErr = err
			time.Sleep(20 * time.Millisecond)
			continue
		}
		perr := client.Ping(context.Background())
		_ = client.Close()
		if perr == nil {
			return
		}
		lastErr = perr
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("helper did not accept a ping within %s: %v", timeout, lastErr)
}

func (h *helperRun) mustDialFail(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", h.address(), 300*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("helper listener still accepted a connection after stop")
	}
}

func writeTestScript(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return path
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func pidGroupCommand(pidFile, childFile string) string {
	return fmt.Sprintf("echo $$ > %s; sleep 30 & echo $! > %s; wait", shQuote(pidFile), shQuote(childFile))
}

func processGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	if err := unix.Kill(pid, 0); err != nil {
		return errors.Is(err, unix.ESRCH)
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return true
	}
	stat := strings.TrimSpace(string(out))
	return stat == "" || strings.HasPrefix(stat, "Z")
}

func waitProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if processGone(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive after %s", pid, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitPIDFiles(t *testing.T, paths ...string) []int {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	pids := make([]int, len(paths))
	for i, path := range paths {
		for {
			data, err := os.ReadFile(path)
			if err == nil {
				text := strings.TrimSpace(string(data))
				if pid, perr := strconv.Atoi(text); perr == nil && pid > 0 {
					pids[i] = pid
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for PID file %s", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return pids
}

// startStdioGroup opens a stdio session that records its process group.
func startStdioGroup(t *testing.T, h *helperRun, pidFile, childFile string) *rpc.StdioSession {
	t.Helper()
	client := h.dialRPC(t, testHelperToken, nil)
	sess, err := client.OpenStdio(context.Background(), rpc.StdioRequest{
		Command:    pidGroupCommand(pidFile, childFile),
		LoginShell: false,
	})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestHelperStartupSequenceAndShutdown(t *testing.T) {
	h := startHelper(t, nil)
	ann := h.readAnnouncement(t)
	if !ann.Announce {
		t.Fatal("announcement flag not set")
	}
	if ann.StartupProtocol != StartupProtocolVersion {
		t.Errorf("startup_protocol = %d, want %d", ann.StartupProtocol, StartupProtocolVersion)
	}
	if ann.RPCProtocol != rpc.ProtocolVersion {
		t.Errorf("rpc_protocol = %d, want %d", ann.RPCProtocol, rpc.ProtocolVersion)
	}
	if ann.Build != testHelperBuild {
		t.Errorf("build = %+v, want %+v", ann.Build, testHelperBuild)
	}
	if strings.Join(ann.Capabilities, ",") != strings.Join(rpc.Capabilities(), ",") {
		t.Errorf("capabilities = %v, want %v", ann.Capabilities, rpc.Capabilities())
	}
	if ann.PID != os.Getpid() {
		t.Errorf("announcement PID = %d, want real serve PID %d", ann.PID, os.Getpid())
	}
	if err := CheckAnnouncement(ann, testHelperBuild, rpc.CapExec, rpc.CapPTY, rpc.CapStdio, rpc.CapSFTP); err != nil {
		t.Fatalf("CheckAnnouncement: %v", err)
	}

	// Version-first enforcement: a mismatched client build rejects before the
	// token is sent, and the helper is still waiting for the token.
	if err := CheckAnnouncement(ann, otherHelperBuild); !errors.Is(err, rpc.ErrBuildMismatch) {
		t.Fatalf("CheckAnnouncement(other build) = %v, want ErrBuildMismatch", err)
	}
	if err := CheckAnnouncement(ann, testHelperBuild, "capability-that-does-not-exist"); !errors.Is(err, ErrCapability) {
		t.Fatalf("CheckAnnouncement(unknown capability) = %v, want ErrCapability", err)
	}
	if ready, ok := h.srv.Ready(); ok {
		t.Fatalf("helper reported ready before the prompt/token: %+v", ready)
	}

	promptLine := h.expectPrompt(t)
	if strings.Contains(promptLine, testHelperToken) {
		t.Fatal("token prompt contains the token")
	}
	// Nothing (especially no ready line) may appear before the token.
	if line, ok := h.lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("helper printed %q before receiving the token", line)
	}
	if _, ok := h.srv.Ready(); ok {
		t.Fatal("helper reported ready before receiving the token")
	}

	h.sendToken(t, testHelperToken)
	ready := h.readReady(t)
	h.ready = ready
	if err := CheckReady(ready, ann, testHelperBuild); err != nil {
		t.Fatalf("CheckReady: %v", err)
	}
	if !ready.Ready || ready.StartupProtocol != StartupProtocolVersion || ready.RPCProtocol != rpc.ProtocolVersion {
		t.Errorf("ready metadata = %+v", ready)
	}
	if ready.PID != os.Getpid() || ready.PID != ann.PID {
		t.Errorf("ready PID = %d, want %d", ready.PID, os.Getpid())
	}
	if ip := net.ParseIP(ready.Host); ip == nil || !ip.IsLoopback() {
		t.Errorf("ready host = %q, want loopback IP literal", ready.Host)
	}
	if ready.Port <= 0 || ready.Port > 65535 {
		t.Errorf("ready port = %d, want real listener port", ready.Port)
	}
	stored, ok := h.srv.Ready()
	if !ok || stored.Port != ready.Port || stored.Host != ready.Host || stored.PID != ready.PID || stored.Build != ready.Build {
		t.Fatalf("Server.Ready() = (%+v, %v), want %+v", stored, ok, ready)
	}
	stored.Capabilities[0] = "mutated"
	if again, _ := h.srv.Ready(); again.Capabilities[0] == "mutated" {
		t.Error("Server.Ready exposes its internal capabilities slice")
	}
	if line, ok := h.lines.tryNext(100 * time.Millisecond); ok {
		t.Fatalf("unexpected helper stdout line after ready: %q", line)
	}
	if s := h.stderr.String(); s != "" {
		t.Fatalf("helper stderr on a clean startup = %q, want empty", s)
	}

	// Ping and a graceful RPC shutdown over the real loopback listener.
	h.waitPing(t, 5*time.Second)
	shutdownClient := h.dialRPC(t, testHelperToken, nil)
	if err := shutdownClient.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.waitRun(t, 10*time.Second); err != nil {
		t.Fatalf("helper Run error after RPC shutdown = %v, want nil", err)
	}
	h.mustDialFail(t)
	if line, ok := h.lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("unexpected helper stdout line after shutdown: %q", line)
	}
	history := h.lines.all()
	if strings.Contains(history, testHelperToken) {
		t.Fatalf("helper stdout contains the RPC token: %q", history)
	}
	if strings.Contains(h.stderr.String(), testHelperToken) {
		t.Fatalf("helper stderr contains the RPC token: %q", h.stderr.String())
	}
	if s := h.stderr.String(); s != "" {
		t.Fatalf("helper stderr after clean shutdown = %q, want empty", s)
	}
}

func TestHelperRejectsVersionBeforeToken(t *testing.T) {
	h := startHelper(t, nil)
	ann := h.readAnnouncement(t)
	// Simulate a client whose build does not match: it rejects the
	// announcement and therefore never sends the token.
	if err := CheckAnnouncement(ann, otherHelperBuild); !errors.Is(err, rpc.ErrBuildMismatch) {
		t.Fatalf("CheckAnnouncement(other build) = %v, want ErrBuildMismatch", err)
	}
	if err := CheckAnnouncement(ann, testHelperBuild, "unsupported-capability"); !errors.Is(err, ErrCapability) {
		t.Fatalf("CheckAnnouncement(missing capability) = %v, want ErrCapability", err)
	}
	h.expectPrompt(t)
	if line, ok := h.lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("helper printed %q before receiving a token", line)
	}
	if _, ok := h.srv.Ready(); ok {
		t.Fatal("helper became ready without receiving a token")
	}
	// Closing stdin without sending a token makes the helper fail without
	// ever exposing a listener or ready line.
	_ = h.stdinW.Close()
	if err := h.waitRun(t, 10*time.Second); err == nil {
		t.Fatal("helper Run succeeded without a token")
	} else if errors.Is(err, context.Canceled) {
		t.Fatalf("helper Run error = %v, want a token error", err)
	}
	if _, ok := h.srv.Ready(); ok {
		t.Fatal("helper became ready without a token")
	}
	if line, ok := h.lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("helper printed %q without a token", line)
	}
	if s := h.stderr.String(); !strings.Contains(s, "no authentication token") && !strings.Contains(s, "cannot read authentication token") {
		t.Errorf("helper stderr = %q, want a missing-token diagnostic", s)
	}
	if strings.Contains(h.lines.all(), testHelperToken) || strings.Contains(h.stderr.String(), testHelperToken) {
		t.Fatal("token appeared in helper output without being sent")
	}
}

func TestHelperRejectsBadToken(t *testing.T) {
	cases := []struct {
		name  string
		token string
	}{
		{name: "too-short", token: "short"},
		{name: "too-long", token: strings.Repeat("a", rpc.MaxTokenLength+10)},
		{name: "contains-space", token: "abcdefghijklmnop qrst"},
		{name: "control-character", token: "abcdefghijklmnop\x01"},
		{name: "empty", token: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startHelper(t, nil)
			h.readAnnouncement(t)
			h.expectPrompt(t)
			if _, err := io.WriteString(h.stdinW, tc.token+"\n"); err != nil {
				t.Fatalf("write token: %v", err)
			}
			err := h.waitRun(t, 10*time.Second)
			if err == nil {
				t.Fatal("helper Run succeeded with an invalid token")
			}
			if _, ok := h.srv.Ready(); ok {
				t.Fatal("helper became ready with an invalid token")
			}
			if line, ok := h.lines.tryNext(200 * time.Millisecond); ok {
				t.Fatalf("helper printed %q with an invalid token", line)
			}
			history := h.lines.all()
			stderr := h.stderr.String()
			if tc.token != "" {
				if strings.Contains(err.Error(), tc.token) || strings.Contains(history, tc.token) || strings.Contains(stderr, tc.token) {
					t.Fatal("invalid token echoed in helper error or output")
				}
			}
			if stderr == "" {
				t.Error("helper did not write an invalid-token diagnostic to stderr")
			}
		})
	}
}

func TestHelperRejectsEOFToken(t *testing.T) {
	h := startHelper(t, nil)
	h.readAnnouncement(t)
	h.expectPrompt(t)
	_ = h.stdinW.Close()
	if err := h.waitRun(t, 10*time.Second); err == nil {
		t.Fatal("helper Run succeeded without a token")
	} else if errors.Is(err, context.Canceled) {
		t.Fatalf("helper Run error = %v, want a token error", err)
	}
	if _, ok := h.srv.Ready(); ok {
		t.Fatal("helper became ready after stdin EOF without a token")
	}
	if line, ok := h.lines.tryNext(200 * time.Millisecond); ok {
		t.Fatalf("helper printed %q after EOF without a token", line)
	}
}

func TestHelperRPCRejectsWrongTokenBuildAndProtocol(t *testing.T) {
	h := startHelper(t, nil)
	h.handshake(t)

	// Wrong token at the RPC layer.
	wrongToken := strings.Repeat("b", 64)
	bad := h.dialRPC(t, wrongToken, nil)
	err := bad.Ping(context.Background())
	if !errors.Is(err, rpc.ErrAuth) {
		t.Fatalf("Ping with wrong token error = %v, want rpc.ErrAuth", err)
	}
	if strings.Contains(err.Error(), wrongToken) || strings.Contains(err.Error(), testHelperToken) {
		t.Fatalf("client error leaks a token: %v", err)
	}

	// Mismatched expected build at the RPC layer.
	buildBad := h.dialRPC(t, testHelperToken, func(cfg *rpc.ClientConfig) {
		cfg.Build = otherHelperBuild
	})
	if err := buildBad.Ping(context.Background()); !errors.Is(err, rpc.ErrBuildMismatch) {
		t.Fatalf("Ping with mismatched build error = %v, want rpc.ErrBuildMismatch", err)
	}

	// Raw wrong protocol and unknown op over TCP.
	for _, tc := range []struct {
		name     string
		payload  string
		wantCode string
	}{
		{
			name:     "wrong-protocol",
			payload:  fmt.Sprintf(`{"protocol":1,"token":%q,"op":"ping"}`, testHelperToken),
			wantCode: "protocol_mismatch",
		},
		{
			name:     "unknown-op",
			payload:  fmt.Sprintf(`{"protocol":%d,"token":%q,"op":"bogus"}`, rpc.ProtocolVersion, testHelperToken),
			wantCode: "unknown_operation",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, derr := net.DialTimeout("tcp", h.address(), 2*time.Second)
			if derr != nil {
				t.Fatalf("dial: %v", derr)
			}
			defer conn.Close()
			_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			frame, ferr := rpc.EncodeFrame(rpc.FrameHello, []byte(tc.payload))
			if ferr != nil {
				t.Fatalf("EncodeFrame: %v", ferr)
			}
			if _, werr := conn.Write(frame); werr != nil {
				t.Fatalf("write HELLO: %v", werr)
			}
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			typ, body, rerr := rpc.NewFrameReader(conn).ReadFrame()
			if rerr != nil {
				t.Fatalf("read reply: %v", rerr)
			}
			if typ != rpc.FrameError {
				t.Fatalf("reply type = %d, want ERROR", typ)
			}
			var meta struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if jerr := json.Unmarshal(body, &meta); jerr != nil {
				t.Fatalf("decode ERROR metadata: %v", jerr)
			}
			if meta.Code != tc.wantCode {
				t.Fatalf("ERROR code = %q, want %q", meta.Code, tc.wantCode)
			}
			if strings.Contains(meta.Message, testHelperToken) {
				t.Fatal("ERROR message leaks the token")
			}
		})
	}

	// The helper is still healthy after rejected handshakes.
	h.waitPing(t, 5*time.Second)
	shutdown := h.dialRPC(t, testHelperToken, nil)
	if err := shutdown.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.waitRun(t, 10*time.Second); err != nil {
		t.Fatalf("helper Run error = %v, want nil", err)
	}
}

func TestHelperMaxConnections(t *testing.T) {
	h := startHelper(t, func(cfg *Config) {
		cfg.MaxConnections = 1
		cfg.HandshakeTimeout = 600 * time.Millisecond
	})
	h.handshake(t)

	client := h.dialRPC(t, testHelperToken, nil)
	sess, err := client.OpenStdio(context.Background(), rpc.StdioRequest{Command: "cat", LoginShell: false})
	if err != nil {
		t.Fatalf("OpenStdio: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	if _, err := sess.Write([]byte("first\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out.WaitFor(t, "first\n", 5*time.Second)

	// A second connection beyond the limit must be closed immediately by the
	// accept loop, without a protocol reply.
	extra, err := net.DialTimeout("tcp", h.address(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial extra connection: %v", err)
	}
	defer extra.Close()
	_ = extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [1]byte
	if n, rerr := extra.Read(buf[:]); rerr == nil || n != 0 {
		t.Fatalf("over-limit connection read = (%d, %v), want immediate close", n, rerr)
	} else if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Fatal("over-limit connection was not closed; read timed out")
	}

	// The first session keeps working while the extra connection was rejected.
	if _, err := sess.Write([]byte("still-alive\n")); err != nil {
		t.Fatalf("Write after rejection: %v", err)
	}
	out.WaitFor(t, "still-alive\n", 5*time.Second)

	// Free the slot and verify a new authenticated connection is accepted.
	_ = sess.Close()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _ = sess.Wait(waitCtx)
	cancel()
	h.waitPing(t, 6*time.Second)

	shutdown := h.dialRPC(t, testHelperToken, nil)
	if err := shutdown.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.waitRun(t, 10*time.Second); err != nil {
		t.Fatalf("helper Run error = %v, want nil", err)
	}
}

func TestHelperRPCShutdownCleansActiveSessions(t *testing.T) {
	h := startHelper(t, nil)
	h.handshake(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	sess := startStdioGroup(t, h, pidFile, childFile)
	pids := waitPIDFiles(t, pidFile, childFile)

	shutdown := h.dialRPC(t, testHelperToken, nil)
	if err := shutdown.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.waitRun(t, 12*time.Second); err != nil {
		t.Fatalf("helper Run error after RPC shutdown = %v, want nil", err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	status, werr := sess.Wait(waitCtx)
	cancel()
	if errors.Is(werr, context.DeadlineExceeded) {
		t.Fatal("session Wait hung after helper shutdown")
	}
	if werr == nil && status.Code == 0 {
		t.Fatalf("session reported clean success after helper shutdown: %+v", status)
	}
	h.mustDialFail(t)
}

func TestHelperStdinEOFShutdownCleansActiveSessions(t *testing.T) {
	h := startHelper(t, nil)
	h.handshake(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	sess := startStdioGroup(t, h, pidFile, childFile)
	pids := waitPIDFiles(t, pidFile, childFile)

	// Closing the tunnel shell stdin is the normal way the helper learns the
	// tunnel is gone.
	if err := h.stdinW.Close(); err != nil {
		t.Fatalf("close helper stdin: %v", err)
	}
	if err := h.waitRun(t, 12*time.Second); err != nil {
		t.Fatalf("helper Run error after stdin EOF = %v, want nil", err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	status, werr := sess.Wait(waitCtx)
	cancel()
	if errors.Is(werr, context.DeadlineExceeded) {
		t.Fatal("session Wait hung after stdin EOF shutdown")
	}
	if werr == nil && status.Code == 0 {
		t.Fatalf("session reported clean success after stdin EOF shutdown: %+v", status)
	}
	h.mustDialFail(t)
}

func TestHelperShutdownMethodCleansActiveSessions(t *testing.T) {
	h := startHelper(t, nil)
	h.handshake(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	_ = startStdioGroup(t, h, pidFile, childFile)
	pids := waitPIDFiles(t, pidFile, childFile)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := h.srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Shutdown waits for Run, which waits for session cleanup.
	for _, pid := range pids {
		if !processGone(pid) {
			waitProcessGone(t, pid, 8*time.Second)
		}
	}
	if err := h.waitRun(t, 5*time.Second); err != nil {
		t.Fatalf("helper Run error after Shutdown = %v, want nil", err)
	}
	h.mustDialFail(t)
}

func TestHelperContextCancelShutdown(t *testing.T) {
	h := startHelper(t, nil)
	h.handshake(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	sess := startStdioGroup(t, h, pidFile, childFile)
	pids := waitPIDFiles(t, pidFile, childFile)

	h.cancel()
	err := h.waitRun(t, 12*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("helper Run error after context cancel = %v, want context.Canceled", err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	status, werr := sess.Wait(waitCtx)
	cancel()
	if errors.Is(werr, context.DeadlineExceeded) {
		t.Fatal("session Wait hung after context cancel")
	}
	if werr == nil && status.Code == 0 {
		t.Fatalf("session reported clean success after context cancel: %+v", status)
	}
	h.mustDialFail(t)
}

func TestHelperShutdownBeforeRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	srv, err := NewServer(Config{
		Build:  testHelperBuild,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown before Run: %v", err)
	}
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("Run after Shutdown = %v, want nil", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("Run wrote stdout after Shutdown before Run: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("Run wrote stderr after Shutdown before Run: %q", stderr.String())
	}
	if _, ok := srv.Ready(); ok {
		t.Fatal("server reported ready after Shutdown before Run")
	}
}

func TestHelperOperationsOverLoopback(t *testing.T) {
	t.Run("exec-stdio-sftp", func(t *testing.T) {
		sftpScript := writeTestScript(t, "fake-sftp.sh", `#!/bin/sh
printf 'argc=%s\n' "$#" >&2
printf 'sftp-marker\n' >&2
/bin/cat
exit 7
`)
		h := startHelper(t, func(cfg *Config) {
			cfg.SFTPPath = sftpScript
		})
		h.handshake(t)

		// exec over loopback TCP.
		execClient := h.dialRPC(t, testHelperToken, nil)
		var stdout, stderr bytes.Buffer
		status, err := execClient.Exec(context.Background(), rpc.ExecRequest{
			Command:    "printf 'helper-exec'; printf 'helper-err' >&2",
			LoginShell: false,
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if status.Code != 0 {
			t.Fatalf("exec status = %+v, want 0", status)
		}
		if stdout.String() != "helper-exec" || stderr.String() != "helper-err" {
			t.Fatalf("exec stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		// stdio over loopback TCP.
		stdioClient := h.dialRPC(t, testHelperToken, nil)
		sess, err := stdioClient.OpenStdio(context.Background(), rpc.StdioRequest{Command: "cat", LoginShell: false})
		if err != nil {
			t.Fatalf("OpenStdio: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		out := collect(sess)
		errOut := collect(sess.Stderr())
		if _, err := sess.Write([]byte("stdio-ping\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		out.WaitFor(t, "stdio-ping\n", 5*time.Second)
		if err := sess.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
		if status, err := sess.Wait(context.Background()); err != nil || status.Code != 0 {
			t.Fatalf("stdio Wait = (%+v, %v), want 0", status, err)
		}
		if data, rerr := out.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || string(data) != "stdio-ping\n" {
			t.Fatalf("stdio stdout = (%q, %v)", data, rerr)
		}
		if data, rerr := errOut.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) || len(data) != 0 {
			t.Fatalf("stdio stderr = (%q, %v), want empty", data, rerr)
		}

		// sftp over loopback TCP.
		sftpClient := h.dialRPC(t, testHelperToken, nil)
		sftpSess, err := sftpClient.OpenSFTP(context.Background())
		if err != nil {
			t.Fatalf("OpenSFTP: %v", err)
		}
		t.Cleanup(func() { _ = sftpSess.Close() })
		sftpOut := collect(sftpSess)
		payload := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff}, 1024)
		if _, err := sftpSess.Write(payload); err != nil {
			t.Fatalf("SFTP Write: %v", err)
		}
		if err := sftpSess.CloseWrite(); err != nil {
			t.Fatalf("SFTP CloseWrite: %v", err)
		}
		if status, err := sftpSess.Wait(context.Background()); err != nil || status.Code != 7 {
			t.Fatalf("SFTP Wait = (%+v, %v), want code 7", status, err)
		}
		echoed, rerr := sftpOut.WaitDone(t, 10*time.Second)
		if !errors.Is(rerr, io.EOF) || !bytes.Equal(echoed, payload) {
			t.Fatalf("SFTP echo: %d bytes, err=%v, want %d bytes and EOF", len(echoed), rerr, len(payload))
		}
		if tail := string(sftpSess.StderrTail()); !strings.Contains(tail, "sftp-marker") || !strings.Contains(tail, "argc=0") {
			t.Fatalf("SFTP stderr tail = %q", tail)
		}

		shutdown := h.dialRPC(t, testHelperToken, nil)
		if err := shutdown.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := h.waitRun(t, 10*time.Second); err != nil {
			t.Fatalf("helper Run error = %v, want nil", err)
		}
	})

	t.Run("pty", func(t *testing.T) {
		const probeScript = `#!/bin/sh
stty -echo 2>/dev/null || true
pg=$(ps -o pgid= -p $$ 2>/dev/null | tr -d ' ')
printf 'argv=%s\n' "$*"
printf 'term=%s\n' "$TERM"
printf 'size=%s\n' "$(stty size 2>/dev/null)"
printf 'pgleader=%s\n' "$([ "$pg" = "$$" ] && echo yes || echo no)"
if [ -t 0 ] && [ -t 1 ] && [ -t 2 ]; then printf 'tty=yes\n'; else printf 'tty=no\n'; fi
printf 'probe-ready\n'
while IFS= read -r line; do
  case "$line" in
    SIZE) printf 'size=%s\n' "$(stty size 2>/dev/null)" ;;
    EXIT) exit 7 ;;
    *) printf 'echo:%s\n' "$line" ;;
  esac
done
`
		script := writeTestScript(t, "pty-probe.sh", probeScript)
		h := startHelper(t, func(cfg *Config) {
			cfg.Shell = script
		})
		h.handshake(t)

		client := h.dialRPC(t, testHelperToken, nil)
		sess, err := client.OpenPTY(context.Background(), rpc.PTYRequest{
			Term: "screen-256color",
			Cols: 40,
			Rows: 15,
			Env:  map[string]string{"COLORTERM": "truecolor", "NO_COLOR": ""},
		})
		if err != nil {
			t.Fatalf("OpenPTY: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		out := collect(sess)
		data := out.WaitFor(t, "probe-ready", 8*time.Second)
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		for _, want := range []string{"argv=-l\n", "term=screen-256color\n", "size=15 40\n", "pgleader=yes\n", "tty=yes\n"} {
			if !strings.Contains(text, want) {
				t.Errorf("pty output missing %q\n%s", want, text)
			}
		}
		if err := sess.Resize(50, 20); err != nil {
			t.Fatalf("Resize: %v", err)
		}
		if _, err := sess.Write([]byte("SIZE\n")); err != nil {
			t.Fatalf("Write SIZE: %v", err)
		}
		out.WaitFor(t, "size=20 50", 5*time.Second)
		if _, err := sess.Write([]byte("EXIT\n")); err != nil {
			t.Fatalf("Write EXIT: %v", err)
		}
		status, err := sess.Wait(context.Background())
		if err != nil || status.Code != 7 {
			t.Fatalf("pty Wait = (%+v, %v), want code 7", status, err)
		}
		if _, rerr := out.WaitDone(t, 5*time.Second); !errors.Is(rerr, io.EOF) {
			t.Fatalf("pty Read error = %v, want io.EOF", rerr)
		}

		shutdown := h.dialRPC(t, testHelperToken, nil)
		if err := shutdown.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := h.waitRun(t, 10*time.Second); err != nil {
			t.Fatalf("helper Run error = %v, want nil", err)
		}
	})
}

func TestHelperReadyBeforeTokenNotLeakedByPrompt(t *testing.T) {
	// The first two startup lines are exactly the announcement and the prompt;
	// no ready line exists until after the token is accepted, and the ready
	// line's PID equals the announcement's PID.
	h := startHelper(t, nil)
	ann := h.readAnnouncement(t)
	if !ann.Announce {
		t.Fatal("first line was not the announcement")
	}
	h.expectPrompt(t)
	if line, ok := h.lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("unexpected line before token: %q", line)
	}
	if _, ok := h.srv.Ready(); ok {
		t.Fatal("helper became ready before receiving the token")
	}
	h.sendToken(t, testHelperToken)
	ready := h.readReady(t)
	h.ready = ready
	if ready.PID != ann.PID {
		t.Fatalf("ready PID %d != announcement PID %d", ready.PID, ann.PID)
	}
	h.waitPing(t, 5*time.Second)
	shutdown := h.dialRPC(t, testHelperToken, nil)
	if err := shutdown.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.waitRun(t, 10*time.Second); err != nil {
		t.Fatalf("helper Run error = %v, want nil", err)
	}
}

func TestHelperShutdownRacingStartupDoesNotLeakListener(t *testing.T) {
	// Cancelling right after the token is written races helper Run between
	// token validation, handler construction and listener registration. Run
	// must always return with the listener closed and no registered listener
	// left behind.
	for i := 0; i < 15; i++ {
		h := startHelper(t, nil)
		h.readAnnouncement(t)
		h.expectPrompt(t)
		h.sendToken(t, testHelperToken)
		h.cancel()
		err := h.waitRun(t, 10*time.Second)
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: Run error = %v, want nil or context.Canceled", i, err)
		}
		h.srv.mu.Lock()
		ln := h.srv.listener
		h.srv.mu.Unlock()
		if ln != nil {
			t.Fatalf("iteration %d: listener left registered after Run returned", i)
		}
		if ready, ok := h.srv.Ready(); ok {
			conn, derr := net.DialTimeout("tcp", net.JoinHostPort(ready.Host, strconv.Itoa(ready.Port)), 200*time.Millisecond)
			if derr == nil {
				_ = conn.Close()
				t.Fatalf("iteration %d: helper listener still accepts after shutdown", i)
			}
		}
	}
}

func TestHelperPreCanceledContextWritesNothing(t *testing.T) {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	defer func() {
		_ = stdinW.Close()
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = stdoutR.Close()
	}()
	stderr := &safeBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv, err := NewServer(Config{
		Build:  testHelperBuild,
		Stdin:  stdinR,
		Stdout: stdoutW,
		Stderr: stderr,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	lines := startLineReader(stdoutR)
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return for a pre-canceled context")
	}
	if line, ok := lines.tryNext(150 * time.Millisecond); ok {
		t.Fatalf("Run wrote %q for a pre-canceled context", line)
	}
	if s := stderr.String(); s != "" {
		t.Fatalf("Run wrote stderr %q for a pre-canceled context", s)
	}
	if _, ok := srv.Ready(); ok {
		t.Fatal("Run reported ready for a pre-canceled context")
	}
}
