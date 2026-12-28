package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"

	xssh "golang.org/x/crypto/ssh"
)

// ExitError reports a non-zero remote exit status returned by a
// RemoteProcess.Wait implementation. Wait returns nil for exit status 0 and
// *ExitError for a non-zero status; RelayWith returns Code as the relay's exit
// code with a nil error. Codes cover 0..255 from the remote, including the
// 128+signal encoding used for a remote command killed by a signal.
// An adapter whose tunnel protocol reports signal termination separately
// should convert it to 128+signal, matching x/crypto/ssh.
type ExitError struct {
	// Code is the remote command's exit status. Negative values are rejected
	// by RelayWith as a bridge failure (exit code 1 with an error).
	Code int
}

// Error implements error.
func (e *ExitError) Error() string {
	return fmt.Sprintf("bridge: remote process exited with status %d", e.Code)
}

// ErrNoExitStatus reports that a remote command ended without reporting an
// exit status. A RemoteProcess.Wait error matching ErrNoExitStatus makes
// RelayWith return exit code 1 and an error matching ErrNoExitStatus, like
// x/crypto/ssh's ExitMissingError does for SSH sessions.
var ErrNoExitStatus = errors.New("bridge: remote command exited without a status")

// RemoteProcess is one opened remote command as consumed by RelayWith. It is
// the seam a tunnel adapter implements so that `jms ssh-pipe` can relay rsync
// stdio through a tunnel instead of an SSH exec channel.
//
// Stdin returns a writer whose Close sends an input EOF (half-close) without
// closing the output streams. Stdout and Stderr return the remote command's
// separate output streams; RelayWith reads them concurrently. Wait blocks
// until the command ends and reports its result: nil for exit status 0,
// *ExitError for a non-zero status, an error matching ErrNoExitStatus when the
// command ended without a status, or any other error for a failed process.
// Close aborts the command and must unblock pending reads/writes and Wait; it
// must be safe to call more than once and concurrently with Wait and stream
// I/O.
//
// None of Stdin, Stdout or Stderr may return nil. RelayWith never closes
// stdout or stderr, closes Stdin only to signal EOF on input, and always calls
// Close before returning. Stdin is written and closed only by RelayWith's
// input pump, so an implementation does not need to guard Close against
// concurrent Write (mirroring x/crypto/ssh's CloseWrite contract).
type RemoteProcess interface {
	// Stdin returns the writer for the remote command's standard input. Close
	// sends a write-side EOF without tearing down the output streams.
	Stdin() io.WriteCloser
	// Stdout returns the remote command's standard output stream.
	Stdout() io.Reader
	// Stderr returns the remote command's standard error stream.
	Stderr() io.Reader
	// Wait blocks until the remote command ends and reports its exit status as
	// described above.
	Wait() error
	// Close aborts the command and unblocks pending I/O and Wait. It is
	// idempotent and safe for concurrent use.
	Close() error
}

// ProcessOpener opens one remote command process for one RelayWith call. It is
// the seam a tunnel client implements to supply tunnel-backed command streams.
//
// OpenProcess must honor ctx while opening: if ctx ends first, it returns an
// error (ideally matching ctx.Err()) and closes anything it opened. Errors
// returned by OpenProcess are returned from RelayWith as bridge setup failures
// (exit code 1) and should be contextualized by the implementation, for example
// `fmt.Errorf("bridge: open tunnel stdio process: %w", err)`; RelayWith
// preserves them unchanged (only tagging a concurrently ended context).
//
// OpenProcess may run in a helper goroutine so that cancellation can return
// without waiting on a blocked open. If RelayWith has already returned when
// OpenProcess finishes, RelayWith closes the returned process and discards it.
type ProcessOpener interface {
	// OpenProcess starts command on the remote endpoint and returns its process
	// without waiting for it to finish or reading its output.
	OpenProcess(ctx context.Context, command string) (RemoteProcess, error)
}

// ProcessOpenerFunc adapts a function to ProcessOpener.
type ProcessOpenerFunc func(ctx context.Context, command string) (RemoteProcess, error)

// OpenProcess implements ProcessOpener.
func (f ProcessOpenerFunc) OpenProcess(ctx context.Context, command string) (RemoteProcess, error) {
	return f(ctx, command)
}

// sshProcessOpener adapts an *ssh.Client to ProcessOpener: one SSH session
// ("exec" channel) per process. It is the built-in opener behind Relay.
type sshProcessOpener struct {
	client *xssh.Client
}

// OpenProcess opens one session on the client, wires up its standard-stream
// pipes, and starts command verbatim. It never waits for the command to finish
// or reads from its output. On any failure or if ctx ends, it closes the
// session it opened (if any) and returns without leaving a command running.
// ctx is checked immediately before session.Start so a cancelled relay does
// not issue a new exec request; cancellation that races with an already-issued
// exec request is handled by closing the session as soon as Start returns.
func (o sshProcessOpener) OpenProcess(ctx context.Context, command string) (RemoteProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	session, err := o.client.NewSession()
	if err != nil {
		return nil, setupErr(ctx, "bridge: open SSH session", err)
	}

	// fail closes the session and tags the error with ctx when the context
	// ended concurrently.
	fail := func(msg string, err error) (RemoteProcess, error) {
		_ = session.Close()
		return nil, setupErr(ctx, msg, err)
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = session.Close()
		return nil, ctxErr
	}

	// StdinPipe is used instead of Session.Stdin so the bridge controls exactly
	// when the channel write side is shut down. StdinPipe.Close sends
	// SSH_MSG_CHANNEL_EOF only; it leaves the read side of the channel open for
	// the remote command's output. With Session.Stdin set, x/crypto/ssh would
	// instead spawn its own input copier and make Session.Wait close the input
	// as a side effect, which also cannot be cancelled while the local stdin
	// Read is blocked.
	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return fail("bridge: open stdin pipe", err)
	}
	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return fail("bridge: open stdout pipe", err)
	}
	stderrPipe, err := session.StderrPipe()
	if err != nil {
		return fail("bridge: open stderr pipe", err)
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = session.Close()
		return nil, ctxErr
	}
	if err := session.Start(command); err != nil {
		return fail("bridge: start remote command", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// Cancellation won the race with a successful exec request. Do not
		// leave the command running after Relay has returned.
		_ = session.Close()
		return nil, ctxErr
	}

	return &sshProcess{
		session: session,
		stdin:   stdinPipe,
		stdout:  stdoutPipe,
		stderr:  stderrPipe,
	}, nil
}

// sshProcess adapts one x/crypto/ssh session to RemoteProcess. Its Stdin
// writer is the session's StdinPipe, so Close sends SSH_MSG_CHANNEL_EOF only.
type sshProcess struct {
	session *xssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
	stderr  io.Reader
}

func (p *sshProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *sshProcess) Stdout() io.Reader     { return p.stdout }
func (p *sshProcess) Stderr() io.Reader     { return p.stderr }
func (p *sshProcess) Wait() error           { return p.session.Wait() }
func (p *sshProcess) Close() error          { return p.session.Close() }

var _ RemoteProcess = (*sshProcess)(nil)

// openProcess starts one remote process through opener and validates the
// streams it exposes. It never waits for the command or reads its output. The
// opener owns contextualizing setup errors; openProcess only tags a context
// that ended concurrently and rejects a nil process or stream.
func openProcess(ctx context.Context, opener ProcessOpener, remoteCommand string) relaySetup {
	if err := ctx.Err(); err != nil {
		return relaySetup{err: err}
	}

	proc, err := opener.OpenProcess(ctx, remoteCommand)
	if err != nil {
		if proc != nil {
			_ = proc.Close()
		}
		return relaySetup{err: err}
	}
	if proc == nil {
		return relaySetup{err: setupErr(ctx, "bridge: open remote process", errors.New("opener returned no process"))}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = proc.Close()
		return relaySetup{err: ctxErr}
	}

	stdin, stdout, stderr := proc.Stdin(), proc.Stdout(), proc.Stderr()
	for _, stream := range []struct {
		name string
		ok   bool
	}{
		{"stdin", stdin != nil},
		{"stdout", stdout != nil},
		{"stderr", stderr != nil},
	} {
		if !stream.ok {
			_ = proc.Close()
			return relaySetup{err: setupErr(ctx, "bridge: open remote process",
				fmt.Errorf("process has no %s stream", stream.name))}
		}
	}

	return relaySetup{
		process: proc,
		stdin:   stdin,
		stdout:  stdout,
		stderr:  stderr,
	}
}

// remoteExit maps Process.Wait's result to Relay's (exit code, error) contract.
func remoteExit(waitErr error) (int, error) {
	if waitErr == nil {
		return 0, nil
	}
	var exitErr *xssh.ExitError
	if errors.As(waitErr, &exitErr) {
		if status := exitErr.ExitStatus(); status >= 0 {
			// Non-zero exits, and the 128+signal status x/crypto/ssh derives
			// from an exit-signal request, are normal remote results.
			return status, nil
		}
	}
	var processExit *ExitError
	if errors.As(waitErr, &processExit) {
		if processExit.Code >= 0 {
			// Non-zero exits and the 128+signal encoding are normal remote
			// results for tunnel-backed processes too.
			return processExit.Code, nil
		}
		return 1, fmt.Errorf("bridge: remote command reported invalid exit status %d", processExit.Code)
	}
	var missing *xssh.ExitMissingError
	if errors.As(waitErr, &missing) {
		return 1, fmt.Errorf("bridge: remote command exited without a status: %w", waitErr)
	}
	if errors.Is(waitErr, ErrNoExitStatus) {
		return 1, fmt.Errorf("bridge: remote command exited without a status: %w", waitErr)
	}
	return 1, fmt.Errorf("bridge: wait for remote command: %w", waitErr)
}
