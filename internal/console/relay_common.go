// Package console relays an interactive remote terminal to the local
// terminal. On Linux and macOS it uses a POSIX TTY in raw mode; on Windows it
// uses the Win32 console API. Backends adapt their protocol to the small
// Remote interface while this package owns local input translation, remote
// cursor-key/keypad mode tracking, VT output mode, Ctrl+] disconnect, resize
// events and restoration.
package console

import (
	"errors"
	"io"
	"os"
	"time"
)

const (
	// DefaultExitByte is Ctrl+], matching the Python implementation.
	DefaultExitByte byte = 0x1d
	// pollInterval bounds how long the relay can go without noticing a remote
	// close or context cancellation when the local keyboard is idle.
	pollInterval = 100 * time.Millisecond
	// closeWait bounds waiting for the output copier after Remote.Close.
	closeWait = 2 * time.Second
)

// ErrNotTerminal is returned when interactive mode lacks a usable local
// terminal: a non-TTY stdin on Linux/macOS, or a non-console stdin or stdout on
// Windows. Platform-specific checks may wrap it with more detail.
var ErrNotTerminal = errors.New("console: interactive mode requires a TTY on stdin")

// ErrUnsupportedPlatform reports that this build has no interactive console
// relay for the current operating system.
var ErrUnsupportedPlatform = errors.New("console: interactive terminal relay is not supported on this platform")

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
	// remains responsible for closing its underlying connection. Relay calls
	// Close before restoring the local terminal, so implementations must not
	// block indefinitely on a stalled remote.
	Close() error
}

// ExitByteGuard may be implemented by a Remote whose terminal stream has an
// in-progress operation that must not be torn down immediately, such as a
// terminal file transfer. When SuppressExitByte returns true, Relay consumes
// the configured exit byte, records the exit request and stops forwarding the
// rest of that input chunk. Once SuppressExitByte returns false, Relay
// disconnects without requiring another keypress. The guard must be safe to
// call from the input loop while the remote is active.
type ExitByteGuard interface {
	SuppressExitByte() bool
}

// suppressExitByte reports whether an exit request must be deferred until the
// remote reports that its in-progress operation has finished.
func suppressExitByte(remote Remote) bool {
	guard, guarded := remote.(ExitByteGuard)
	return guarded && guard.SuppressExitByte()
}

// Options configures a relay. Zero values select os.Stdin, os.Stdout and
// Ctrl+].
type Options struct {
	In *os.File
	// Out is normally os.Stdout. On Windows it must be an *os.File for a real
	// console; redirected output is rejected.
	Out io.Writer
	// ExitByte is the local disconnect byte; zero selects DefaultExitByte. On
	// Unix it is matched against raw TTY input; on Windows it is matched
	// against translated key bytes, including special-key sequences, and the
	// session ends before that byte is forwarded.
	ExitByte byte
}

// CheckTerminal reports whether in and out satisfy the platform's
// interactive console requirements. It returns ErrNotTerminal, possibly
// wrapped with platform-specific detail, when they do not. On Linux and macOS
// only stdin must be a terminal, matching the existing contract; on Windows
// both stdin and stdout must be real consoles. Backends call it to reject
// non-interactive invocations before opening a remote session.
func CheckTerminal(in *os.File, out io.Writer) error {
	return checkInteractive(in, out)
}
