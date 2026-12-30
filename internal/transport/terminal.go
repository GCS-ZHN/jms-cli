// Package transport defines the common terminal contract used by CLI and the
// transfer engine. Concrete backends live in subpackages.
package transport

import (
	"context"
	"time"
)

// ExecOptions controls a non-interactive command execution.
type ExecOptions struct {
	// Timeout bounds the complete command, not an individual read. Zero uses
	// the backend's default; a shorter ctx deadline wins.
	Timeout time.Duration
}

// ExecResult is the captured result of a command that ran to completion.
// A non-zero ExitCode is a normal result, not an Execute error.
type ExecResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Terminal is one logical terminal to an asset. Implementations serialize
// Execute calls unless documented otherwise; they are safe for concurrent use.
type Terminal interface {
	// Execute runs command. Connection failures, cancellation and timeouts are
	// returned as errors; a remote non-zero exit code is reported in the result.
	Execute(ctx context.Context, command string, opts ExecOptions) (ExecResult, error)
	// Close releases the terminal and its connection. It is safe to call twice.
	Close() error
	// BackendName returns the stable backend identifier, e.g. "ssh".
	BackendName() string
}

// InteractiveTerminal is implemented by backends that can relay an
// interactive shell on the local terminal. Interactive returns when the user
// disconnects (Ctrl+]) or the remote shell closes; it restores local terminal
// state before returning. A non-TTY stdin is an error.
type InteractiveTerminal interface {
	Terminal
	Interactive(ctx context.Context) error
}

// InteractiveOptions controls optional interactive-session features. Zero
// values preserve the behavior of Interactive.
type InteractiveOptions struct {
	// EnableTrzsz lets a byte-transparent interactive transport service remote
	// trz/tsz requests through the same terminal stream. Backends that do not
	// support it must leave it disabled or ignore the option; callers can use
	// InteractiveTerminalWithOptions to detect support.
	EnableTrzsz bool
	// TrzszDownloadPath saves downloads into this local directory instead of
	// using the local chooser. It is used only when EnableTrzsz is true.
	TrzszDownloadPath string
}

// InteractiveTerminalWithOptions is implemented by interactive backends that
// accept optional local-terminal features without changing the public
// InteractiveTerminal contract.
type InteractiveTerminalWithOptions interface {
	InteractiveTerminal
	InteractiveWithOptions(ctx context.Context, opts InteractiveOptions) error
}
