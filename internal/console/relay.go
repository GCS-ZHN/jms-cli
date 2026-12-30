//go:build linux || darwin

// Package console relays an interactive remote terminal to the local POSIX
// terminal. Backends adapt their protocol to the small Remote interface while
// this package owns raw mode, Ctrl+] disconnect, resize events and restoration.
package console

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	// DefaultExitByte is Ctrl+], matching the Python implementation.
	DefaultExitByte byte = 0x1d
	// pollInterval bounds how long the relay can go without noticing a remote
	// close when the local keyboard is idle.
	pollInterval = 100 * time.Millisecond
	// closeWait bounds waiting for the output copier after Remote.Close.
	closeWait = 2 * time.Second
)

// ErrNotTerminal is returned when stdin is not a terminal.
var ErrNotTerminal = errors.New("console: interactive mode requires a TTY on stdin")

// Remote is the byte-stream view of an interactive backend terminal.
//
// Read must unblock with an error (normally io.EOF) when the remote closes or
// Close is called. Write sends raw user input and must be safe to call while
// Read is blocked. Close is idempotent and unblocks Read.
type Remote interface {
	io.Reader
	io.Writer
	// Resize reports the local terminal dimensions. Errors are logged and do
	// not end the session.
	Resize(cols, rows int) error
	// Close ends the remote interactive stream/channel. The owning Terminal
	// remains responsible for closing its underlying connection.
	Close() error
}

// ExitByteGuard may be implemented by a Remote whose incoming data can carry
// arbitrary bytes, such as a terminal file-transfer protocol. While
// SuppressExitByte returns true, Relay forwards the configured exit byte as
// ordinary input instead of treating it as a disconnect request. The guard
// must be safe to call from the input loop while the remote is active.
type ExitByteGuard interface {
	SuppressExitByte() bool
}

// Options configures a relay. Zero values select os.Stdin, os.Stdout and
// Ctrl+].
type Options struct {
	In       *os.File
	Out      io.Writer
	ExitByte byte
}

// Relay enters raw mode on the local terminal and relays between it and
// remote. It returns nil when the user presses Ctrl+], local stdin reaches
// EOF, or the remote closes normally. Context cancellation, local/remote I/O
// failures and the initial non-TTY check return an error. Local terminal state
// is always restored before Relay returns.
func Relay(ctx context.Context, remote Remote, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if remote == nil {
		return errors.New("console: nil remote")
	}
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ExitByte == 0 {
		opts.ExitByte = DefaultExitByte
	}
	fd := int(opts.In.Fd())
	if !term.IsTerminal(fd) {
		return ErrNotTerminal
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("console: enter raw mode: %w", err)
	}
	// Registered first so it runs last: remote output and copier shutdown must
	// complete before the user's terminal modes are restored.
	defer func() {
		if restoreErr := term.Restore(fd, oldState); restoreErr != nil {
			slog.Debug("console: restore terminal failed", "error", restoreErr)
		}
	}()

	resizeCh := make(chan os.Signal, 1)
	signal.Notify(resizeCh, syscall.SIGWINCH)
	defer signal.Stop(resizeCh)

	copyDone := make(chan error, 1)
	copyExited := make(chan struct{})
	go func() {
		defer close(copyExited)
		_, copyErr := io.Copy(opts.Out, remote)
		copyDone <- copyErr
	}()
	// Runs before raw mode is restored. Closing the remote stream unblocks the
	// copy goroutine, and the bounded wait avoids hanging on a broken backend.
	defer func() {
		_ = remote.Close()
		select {
		case <-copyExited:
		case <-time.After(closeWait):
			slog.Debug("console: remote output did not stop after close")
		}
	}()

	resize := func() {
		cols, rows := localSize(fd)
		if err := remote.Resize(cols, rows); err != nil {
			slog.Debug("console: resize failed", "error", err)
		}
	}
	resize()

	buf := make([]byte, 4096)
	for {
		select {
		case copyErr := <-copyDone:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if copyErr == nil || errors.Is(copyErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("console: read remote: %w", copyErr)
		case <-ctx.Done():
			return ctx.Err()
		case <-resizeCh:
			resize()
			continue
		default:
		}

		pollFDs := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		polled, pollErr := unix.Poll(pollFDs, int(pollInterval/time.Millisecond))
		if pollErr != nil {
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			return fmt.Errorf("console: poll stdin: %w", pollErr)
		}
		if polled == 0 {
			continue
		}
		revents := pollFDs[0].Revents
		if revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			read, readErr := unix.Read(fd, buf)
			if readErr != nil {
				if errors.Is(readErr, unix.EINTR) || errors.Is(readErr, unix.EAGAIN) {
					continue
				}
				if errors.Is(readErr, unix.EIO) {
					return nil
				}
				return fmt.Errorf("console: read stdin: %w", readErr)
			}
			if read == 0 {
				return nil
			}
			data := buf[:read]
			guard, guarded := remote.(ExitByteGuard)
			suppressExit := guarded && guard.SuppressExitByte()
			if idx := bytes.IndexByte(data, opts.ExitByte); idx >= 0 && !suppressExit {
				if idx > 0 {
					if _, err := remote.Write(data[:idx]); err != nil {
						return fmt.Errorf("console: send input: %w", err)
					}
				}
				return nil
			}
			if _, err := remote.Write(data); err != nil {
				return fmt.Errorf("console: send input: %w", err)
			}
		}
		if revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return errors.New("console: stdin is no longer usable")
		}
	}
}

// localSize returns the terminal size, falling back to 80x24 when the ioctl
// fails (the same fallback as the Python implementation).
func localSize(fd int) (cols, rows int) {
	cols, rows, err := term.GetSize(fd)
	if err != nil || cols <= 0 || rows <= 0 {
		return 80, 24
	}
	return cols, rows
}

// LocalSize returns the dimensions of file (normally os.Stdin), falling back
// to 80x24. Backends use it before requesting a remote PTY; Relay also calls
// Remote.Resize with the current dimensions as soon as it starts.
func LocalSize(file *os.File) (cols, rows int) {
	if file == nil {
		return 80, 24
	}
	return localSize(int(file.Fd()))
}
