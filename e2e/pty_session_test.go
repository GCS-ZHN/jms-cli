//go:build linux || darwin

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ptyStep waits for waitFor to appear in new PTY output, then sends send
// (a newline is appended unless send already ends with one). An empty waitFor
// sends after a short pause.
type ptyStep struct {
	waitFor string
	// waitAny matches any one of these substrings (case-insensitive) when
	// waitFor is empty. It is used for prompts whose exact wording may be
	// "Repeat password", "Confirm password", etc.
	waitAny []string
	send    string
}

type ptyResult struct {
	output   string
	exitCode int
}

// startPTY launches bin with args attached to a fresh pseudo-terminal.
func startPTY(t *testing.T, dir string, env []string, bin string, args ...string) *ptySession {
	t.Helper()
	master, slave, err := openPTY()
	if err != nil {
		t.Fatalf("open PTY: %v", err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = master.Close()
		_ = slave.Close()
		t.Fatalf("start CLI under PTY: %v", err)
	}
	_ = slave.Close()
	p := &ptySession{t: t, master: master, cmd: cmd, done: make(chan struct{})}
	p.cond = sync.NewCond(&p.mu)
	go p.readLoop()
	go func() {
		p.waitErr = cmd.Wait()
		p.waitDone = true
		p.cond.Broadcast()
	}()
	return p
}

type ptySession struct {
	t        *testing.T
	master   *os.File
	cmd      *exec.Cmd
	mu       sync.Mutex
	cond     *sync.Cond
	buf      strings.Builder
	pos      int
	waitErr  error
	waitDone bool
	closed   bool
	done     chan struct{}
}

func (p *ptySession) readLoop() {
	defer close(p.done)
	buf := make([]byte, 4096)
	for {
		n, err := p.master.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.buf.Write(buf[:n])
			p.cond.Broadcast()
			p.mu.Unlock()
		}
		if err != nil {
			p.mu.Lock()
			p.closed = true
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
	}
}

func (p *ptySession) snapshot() (string, int, bool, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String(), p.pos, p.closed, p.waitErr, p.waitDone
}

// expect waits until waitFor appears after the current cursor position.
func (p *ptySession) expect(waitFor string, timeout time.Duration) (string, error) {
	_, all, err := p.expectAny([]string{waitFor}, timeout)
	return all, err
}

// expectAny waits until any of substrs appears after the current cursor
// position (case-insensitive) and advances the cursor past the match.
func (p *ptySession) expectAny(substrs []string, timeout time.Duration) (string, string, error) {
	deadline := time.Now().Add(timeout)
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		all := p.buf.String()
		tail := strings.ToLower(all[p.pos:])
		bestIdx := -1
		bestLen := 0
		bestSub := ""
		for _, sub := range substrs {
			idx := strings.Index(tail, strings.ToLower(sub))
			if idx >= 0 && (bestIdx == -1 || idx < bestIdx) {
				bestIdx = idx
				bestLen = len(sub)
				bestSub = sub
			}
		}
		if bestIdx >= 0 {
			p.pos += bestIdx + bestLen
			return bestSub, all, nil
		}
		if p.waitDone || p.closed {
			return "", all, fmt.Errorf("CLI exited before prompt %v appeared", substrs)
		}
		if time.Now().After(deadline) {
			return "", all, fmt.Errorf("timed out waiting for prompt %v", substrs)
		}
		// Poll to keep it simple inside tests (no waiter goroutine leaks).
		p.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		p.mu.Lock()
	}
}

func (p *ptySession) send(line string) error {
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	_, err := p.master.Write([]byte(line))
	return err
}

// writeRaw sends bytes to the PTY without appending a newline. It is used for
// single control bytes such as Ctrl+] (0x1d) to leave an interactive session.
func (p *ptySession) writeRaw(data []byte) error {
	_, err := p.master.Write(data)
	return err
}

// waitForOutput waits (bounded) until substr appears anywhere in the captured
// PTY output. It returns the output so far and whether the marker was found.
// It returns early if the CLI exits.
func (p *ptySession) waitForOutput(substr string, timeout time.Duration) (string, bool) {
	deadline := time.Now().Add(timeout)
	for {
		out := p.output()
		if strings.Contains(out, substr) {
			return out, true
		}
		_, _, _, _, waitDone := p.snapshot()
		if waitDone || time.Now().After(deadline) {
			return out, false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// exited reports whether the child process has exited.
func (p *ptySession) exited() bool {
	_, _, _, _, waitDone := p.snapshot()
	return waitDone
}

// wait blocks until the child exits (or timeout) and returns the exit code.
func (p *ptySession) wait(timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	p.mu.Lock()
	for !p.waitDone && time.Now().Before(deadline) {
		p.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		p.mu.Lock()
	}
	done := p.waitDone
	err := p.waitErr
	p.mu.Unlock()
	if !done {
		_ = p.cmd.Process.Kill()
		return -1, fmt.Errorf("CLI did not exit within %s", timeout)
	}
	// Give the reader a moment to drain remaining output.
	drain := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(drain) {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = p.master.Close()
	return exitCodeOf(err), nil
}

func (p *ptySession) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// runInteractiveCLI drives a PTY-based CLI session through the given steps.
func runInteractiveCLI(t *testing.T, dir string, env []string, bin string, args []string, steps []ptyStep, secrets []string, timeout time.Duration) ptyResult {
	t.Helper()
	sess := startPTY(t, dir, env, bin, args...)
	defer func() {
		// Ensure the process cannot outlive the test even on failure.
		_ = sess.master.Close()
		if code, err := sess.wait(2 * time.Second); code < 0 && err != nil {
			if sess.cmd.Process != nil {
				_ = sess.cmd.Process.Kill()
			}
		}
	}()
	for i, st := range steps {
		switch {
		case len(st.waitAny) > 0:
			if _, _, err := sess.expectAny(st.waitAny, timeout); err != nil {
				t.Fatalf("interactive step %d: %v; output so far (redacted):\n%s", i, err, redact(sess.output(), secrets))
			}
		case st.waitFor != "":
			if _, err := sess.expect(st.waitFor, timeout); err != nil {
				t.Fatalf("interactive step %d: %v; output so far (redacted):\n%s", i, err, redact(sess.output(), secrets))
			}
		default:
			time.Sleep(200 * time.Millisecond)
		}
		// Let the CLI finish setting terminal modes (notably disabling echo
		// for hidden password/OTP prompts) before we type. Sending the password
		// in the same instant the prompt appears could be echoed by the PTY
		// line discipline before the program disables echo, which would look
		// like a leak caused by the harness rather than the CLI.
		time.Sleep(150 * time.Millisecond)
		if err := sess.send(st.send); err != nil {
			t.Fatalf("interactive step %d: send: %v", i, err)
		}
	}
	code, err := sess.wait(timeout)
	if err != nil {
		t.Fatalf("interactive CLI: %v; output (redacted):\n%s", err, redact(sess.output(), secrets))
	}
	return ptyResult{output: sess.output(), exitCode: code}
}
