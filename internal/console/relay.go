//go:build linux || darwin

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
	pendingExit := false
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

		if pendingExit && !suppressExitByte(remote) {
			return nil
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
			suppressExit := suppressExitByte(remote)
			if idx := bytes.IndexByte(data, opts.ExitByte); idx >= 0 {
				if idx > 0 {
					if _, err := remote.Write(data[:idx]); err != nil {
						return fmt.Errorf("console: send input: %w", err)
					}
				}
				if suppressExit {
					pendingExit = true
					continue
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

// checkInteractive reports whether in/out satisfy the local console
// requirements on Linux and macOS. Only stdin must be a terminal; stdout is
// left to the caller's io.Writer just as before.
func checkInteractive(in *os.File, _ io.Writer) error {
	if in == nil {
		return ErrNotTerminal
	}
	if !term.IsTerminal(int(in.Fd())) {
		return ErrNotTerminal
	}
	return nil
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
