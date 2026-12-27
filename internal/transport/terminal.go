// Package transport defines the common terminal contract used by CLI, MCP and
// the transfer engine. Concrete backends live in subpackages.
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
