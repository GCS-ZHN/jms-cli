package rpc

import (
	"bytes"
	"context"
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

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// testToken is a valid 64-character token used by tests. It is not a secret.
const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testBuild is a verifiable build identity for tests.
var testBuild = buildinfo.Info{Version: "1.2.3", Revision: "abc123def456"}

// rpcPair serves one Handler over a net.Pipe and returns a connected Client.
type rpcPair struct {
	t          *testing.T
	cfg        ServerConfig
	client     *Client
	ctx        context.Context
	cancel     context.CancelFunc
	serverDone chan struct{}
	serverErr  error
}

// newRPCPair starts a Handler over net.Pipe and a matching Client. The
// optional mutators adjust the server and client configurations.
func newRPCPair(t *testing.T, serverMutate func(*ServerConfig), clientMutate func(*ClientConfig)) *rpcPair {
	t.Helper()
	cfg := ServerConfig{
		Token:            testToken,
		Build:            testBuild,
		Shell:            "/bin/sh",
		TerminateGrace:   500 * time.Millisecond,
		HandshakeTimeout: 2 * time.Second,
	}
	if serverMutate != nil {
		serverMutate(&cfg)
	}
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	clientConn, serverConn := net.Pipe()
	p := &rpcPair{
		t:          t,
		cfg:        cfg,
		ctx:        ctx,
		cancel:     cancel,
		serverDone: make(chan struct{}),
	}
	go func() {
		p.serverErr = handler.Serve(ctx, serverConn)
		close(p.serverDone)
	}()
	clientCfg := ClientConfig{
		Token:            cfg.Token,
		Build:            cfg.Build,
		HandshakeTimeout: 2 * time.Second,
		CancelGrace:      2 * time.Second,
	}
	if clientMutate != nil {
		clientMutate(&clientCfg)
	}
	client, err := NewClient(clientConn, clientCfg)
	if err != nil {
		cancel()
		_ = clientConn.Close()
		t.Fatalf("NewClient: %v", err)
	}
	p.client = client
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		select {
		case <-p.serverDone:
		case <-time.After(8 * time.Second):
			t.Errorf("Handler.Serve did not return during cleanup")
		}
	})
	return p
}

// waitServer waits for Handler.Serve to return and returns its error.
func (p *rpcPair) waitServer(t *testing.T) error {
	t.Helper()
	select {
	case <-p.serverDone:
	case <-time.After(8 * time.Second):
		t.Fatal("Handler.Serve did not return")
	}
	return p.serverErr
}

// rawPair is a Handler over net.Pipe without a Client, for handshake and
// malformed-frame tests.
type rawPair struct {
	t          *testing.T
	cfg        ServerConfig
	clientConn net.Conn
	ctx        context.Context
	cancel     context.CancelFunc
	serverDone chan struct{}
	serverErr  error
}

// newRawPair starts a Handler over net.Pipe and returns the raw client end.
func newRawPair(t *testing.T, serverMutate func(*ServerConfig)) *rawPair {
	t.Helper()
	cfg := ServerConfig{
		Token:            testToken,
		Build:            testBuild,
		Shell:            "/bin/sh",
		TerminateGrace:   500 * time.Millisecond,
		HandshakeTimeout: 2 * time.Second,
	}
	if serverMutate != nil {
		serverMutate(&cfg)
	}
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	clientConn, serverConn := net.Pipe()
	p := &rawPair{
		t:          t,
		cfg:        cfg,
		clientConn: clientConn,
		ctx:        ctx,
		cancel:     cancel,
		serverDone: make(chan struct{}),
	}
	go func() {
		p.serverErr = handler.Serve(ctx, serverConn)
		close(p.serverDone)
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		cancel()
		select {
		case <-p.serverDone:
		case <-time.After(8 * time.Second):
			t.Errorf("Handler.Serve did not return during cleanup")
		}
	})
	return p
}

// waitServer waits for Handler.Serve to return and returns its error.
func (p *rawPair) waitServer(t *testing.T) error {
	t.Helper()
	select {
	case <-p.serverDone:
	case <-time.After(8 * time.Second):
		t.Fatal("Handler.Serve did not return")
	}
	return p.serverErr
}

// writeScript writes an executable shell script into a fresh test temp dir.
func writeScript(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return path
}

// shQuote single-quotes s for POSIX sh.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// processGone reports whether pid no longer exists or is only a zombie waiting
// to be reaped by its parent (init for orphaned test children).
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

// waitProcessGone fails the test if pid is still alive after timeout.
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

// waitPIDFiles waits for files to contain positive integer PIDs and returns
// them in order. It must be called from the test goroutine.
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

// collector drains a reader in the background into a race-safe buffer.
type collector struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	done chan struct{}
	err  error
}

// collect starts draining r.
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

// Bytes returns a copy of everything read so far.
func (c *collector) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

// Err returns the reader error once the collector has stopped.
func (c *collector) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// WaitFor waits until the collected bytes contain substr.
func (c *collector) WaitFor(t *testing.T, substr string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data := c.Bytes()
		if bytes.Contains(data, []byte(substr)) {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in output %q", substr, data)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// WaitDone waits until the collector's reader returns and returns all bytes and
// the read error.
func (c *collector) WaitDone(t *testing.T, timeout time.Duration) ([]byte, error) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for reader to finish; have %q", c.Bytes())
	}
	return c.Bytes(), c.Err()
}

// syncBuffer is a concurrency-safe bytes.Buffer for capturing stderr.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write implements io.Writer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the captured text.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ptyProbeScript is a fake login shell for pty tests. It disables echo, reports
// its arguments, terminal environment, pty size, controlling terminal and
// process-group leadership, then answers SIZE/EXIT/echo commands.
const ptyProbeScript = `#!/bin/sh
stty -echo 2>/dev/null || true
pg=$(ps -o pgid= -p $$ 2>/dev/null | tr -d ' ')
printf 'argv=%s\n' "$*"
printf 'term=%s\n' "${TERM-<unset>}"
printf 'colorterm=%s\n' "${COLORTERM-<unset>}"
printf 'nocolor=%s\n' "${NO_COLOR-<unset>}"
printf 'clicolor=%s\n' "${CLICOLOR-<unset>}"
printf 'clicolorforce=%s\n' "${CLICOLOR_FORCE-<unset>}"
printf 'forcecolor=%s\n' "${FORCE_COLOR-<unset>}"
printf 'termprogram=%s\n' "${TERM_PROGRAM-<unset>}"
printf 'size=%s\n' "$(stty size 2>/dev/null)"
printf 'pgleader=%s\n' "$([ "$pg" = "$$" ] && echo yes || echo no)"
if [ -t 0 ] && [ -t 1 ] && [ -t 2 ]; then printf 'tty=yes\n'; else printf 'tty=no\n'; fi
printf 'pid=%s\n' "$$"
printf 'probe-ready\n'
while IFS= read -r line; do
  case "$line" in
    SIZE) printf 'size=%s\n' "$(stty size 2>/dev/null)" ;;
    EXIT) exit 7 ;;
    *) printf 'echo:%s\n' "$line" ;;
  esac
done
`

// pidGroupCommand builds a shell command that records its own PID and a
// background child PID, then waits. It is used to verify process-group cleanup.
func pidGroupCommand(pidFile, childFile string) string {
	return fmt.Sprintf("echo $$ > %s; sleep 30 & echo $! > %s; wait", shQuote(pidFile), shQuote(childFile))
}

// ptyGroupScript builds a fake login shell that records its PID and a
// background child PID and waits, for pty cancellation cleanup tests.
func ptyGroupScript(pidFile, childFile string) string {
	return fmt.Sprintf(`#!/bin/sh
stty -echo 2>/dev/null || true
echo $$ > %s
sleep 30 &
echo $! > %s
printf 'group-ready\n'
wait
`, shQuote(pidFile), shQuote(childFile))
}
