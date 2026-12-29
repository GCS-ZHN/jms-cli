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
	// closeWait bounds waiting for the output copier after Remote.Close.
	closeWait = 2 * time.Second
)

// ErrNotTerminal is returned when stdin is not a terminal.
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
