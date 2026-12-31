//go:build linux || darwin || windows

package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/terminaltransfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// sshSession is the subset of *xssh.Session that sshRemote needs. It is an
// interface so tests can verify the non-blocking Close behavior without a real
// SSH connection.
type sshSession interface {
	WindowChange(rows, cols int) error
	Close() error
}

// sshRemote adapts an x/crypto/ssh shell session to console.Remote.
//
// It reads terminal output from the session's stdout stream and writes user
// input to its stdin stream. Resize maps console's (cols, rows) convention to
// Session.WindowChange(height, width)'s (rows, cols) order. Close closes only
// the session channel, never the owning SSH connection.
type sshRemote struct {
	session sshSession
	stdin   io.WriteCloser
	stdout  io.Reader

	closeOnce sync.Once
}

func (r *sshRemote) Read(p []byte) (int, error) {
	return r.stdout.Read(p)
}

func (r *sshRemote) Write(p []byte) (int, error) {
	return r.stdin.Write(p)
}

// Resize reports new local terminal dimensions to the remote PTY.
func (r *sshRemote) Resize(cols, rows int) error {
	// Session.WindowChange takes (height, width); console passes (cols, rows).
	return r.session.WindowChange(rows, cols)
}

// Close initiates ending the remote shell channel and returns without waiting.
// It is idempotent and does not close the underlying SSH connection, which the
// terminal owns. console.Relay calls Close before restoring the local
// terminal, and an SSH channel-close write can block on a stalled transport,
// so the blocking work runs in its own goroutine. The channel close unblocks
// Read and makes subsequent Writes fail.
func (r *sshRemote) Close() error {
	r.closeOnce.Do(func() {
		go func() {
			_ = r.session.Close()
		}()
	})
	return nil
}

// Interactive opens an interactive shell on the asset and relays it to the
// local terminal.
//
// A non-TTY stdin (or, on Windows, a non-console stdout) is rejected before any
// remote session channel is opened. The remote side receives a PTY of type
// "xterm-256color" sized from console.LocalSize(os.Stdin) (falling back to
// 80x24). Local raw mode/console input, the Ctrl+] (0x1d) disconnect key,
// resize forwarding (SIGWINCH on Unix, console window events on Windows) and
// terminal restoration are owned by console.Relay.
//
// Interactive is serialized with Execute on the same terminal. It returns nil
// when the user disconnects (Ctrl+]), local stdin reaches EOF, or the remote
// shell closes; context cancellation, terminal Close, pty/shell setup errors
// and relay I/O failures return an error. Terminal state is restored before
// Interactive returns on every path that entered the relay. On context
// cancellation a watcher closes only the shell channel so a blocked relay
// read/write/resize can unblock while the terminal's SSH connection remains
// usable.
func (t *terminal) Interactive(ctx context.Context) error {
	return t.InteractiveWithOptions(ctx, transport.InteractiveOptions{})
}

// InteractiveWithOptions runs an interactive shell and, when EnableTrzsz is
// set, inserts the local trzsz filter between the console relay and this SSH
// session. The remote session, authentication and PTY are unchanged.
func (t *terminal) InteractiveWithOptions(ctx context.Context, opts transport.InteractiveOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// A closed terminal reports ErrClosed regardless of stdin; this also makes
	// Interactive-after-Close deterministic without requiring a real TTY.
	if t.closed.Load() {
		return ErrClosed
	}
	if err := ctxEndedErr(ctx); err != nil {
		return execContextErr(err)
	}
	if os.Stdin == nil {
		return fmt.Errorf("ssh: interactive: %w", console.ErrNotTerminal)
	}
	if err := console.CheckTerminal(os.Stdin, os.Stdout); err != nil {
		return fmt.Errorf("ssh: interactive: %w", err)
	}

	// One operation at a time: Execute and Interactive are mutually exclusive,
	// and Close waits for the active operation after closing the connection.
	t.opMu.Lock()
	defer t.opMu.Unlock()

	if t.closed.Load() {
		return ErrClosed
	}
	if err := ctxEndedErr(ctx); err != nil {
		return execContextErr(err)
	}

	cols, rows := console.LocalSize(os.Stdin)
	if cols <= 0 || rows <= 0 {
		cols, rows = 80, 24
	}

	session, err := t.conn.Client.NewSession()
	if err != nil {
		if t.closed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return fmt.Errorf("%w: open interactive session: %w", ErrExec, err)
	}
	// Closing the session on every path also closes the channel after relay
	// already closed it, and on pty/pipes/shell setup failures. The close is
	// initiated asynchronously because a channel-close write can block on a
	// stalled transport.
	defer closeSessionAsync(session)

	if err := session.RequestPty("xterm-256color", rows, cols, nil); err != nil {
		if t.closed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return fmt.Errorf("%w: request pty: %w", ErrExec, err)
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		if t.closed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return fmt.Errorf("%w: interactive stdin: %w", ErrExec, err)
	}
	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		if t.closed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return fmt.Errorf("%w: interactive stdout: %w", ErrExec, err)
	}

	if err := session.Shell(); err != nil {
		if t.closed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return fmt.Errorf("%w: start shell: %w", ErrExec, err)
	}

	remote := &sshRemote{session: session, stdin: stdinPipe, stdout: stdoutPipe}
	var relayRemote console.Remote = remote
	if opts.EnableTrzsz {
		relayRemote, err = terminaltransfer.Trzsz(remote, terminaltransfer.Options{
			Columns:      int32(cols),
			DownloadPath: opts.TrzszDownloadPath,
		})
		if err != nil {
			return fmt.Errorf("ssh: interactive: %w", err)
		}
	}
	// Once the relay starts, cancellation must tear down the shell channel so
	// a relay blocked in Read, Write or Resize can finish and console.Relay can
	// restore local state. Only this session is closed, not the owning SSH
	// connection, so the terminal remains usable after a canceled Interactive.
	// Remote.Close is non-blocking, so the watcher is joined promptly.
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = relayRemote.Close()
		case <-watchStop:
		}
	}()
	// console.Relay owns raw mode/console input, Ctrl+] disconnect, resize
	// and restoration, and defaults to os.Stdin/os.Stdout.
	relayErr := console.Relay(ctx, relayRemote, console.Options{})
	close(watchStop)
	<-watchDone

	if t.closed.Load() {
		return fmt.Errorf("%w: terminal closed during interactive session", ErrClosed)
	}
	if relayErr != nil {
		if errors.Is(relayErr, console.ErrNotTerminal) {
			return fmt.Errorf("ssh: interactive: %w", relayErr)
		}
		return fmt.Errorf("%w: interactive relay: %w", ErrExec, relayErr)
	}
	return nil
}

// closeSessionAsync initiates closing session without waiting for the SSH
// channel-close write. That write can block on a stalled transport, and
// Interactive must return so console terminal restoration is not delayed.
func closeSessionAsync(session *xssh.Session) {
	go func() {
		_ = session.Close()
	}()
}
