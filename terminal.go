// Terminals and the backend registry.
//
// OpenTerminal establishes a terminal to a resolved asset through the same
// process-wide backend registry the CLI uses. Importing this package registers
// the production "ssh" and "ws" backends. Terminal is the non-interactive
// execution contract; backends that can relay an interactive shell expose the
// additional InteractiveTerminal interface.
//
// The package registers both backends for their side effects. The CLI and MCP
// adapters remain separate consumers of the internal packages and are not
// affected by this facade.

package jms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"

	// Register the production "ssh" and "ws" backends with the process-wide
	// registry from their init functions, exactly as the CLI does.
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ws"
)

// Capability is backend capability metadata reported by BackendCapabilities.
// Capabilities describe what a backend can do; the callable contract is the
// Terminal and InteractiveTerminal interfaces.
type Capability = transport.Capability

const (
	// CapabilityExec marks a backend that can execute commands (Terminal).
	CapabilityExec = transport.CapabilityExec
	// CapabilityInteractive marks a backend that can relay an interactive shell
	// (InteractiveTerminal).
	CapabilityInteractive = transport.CapabilityInteractive
	// CapabilityDisplay marks a backend suitable for display/terminal output.
	CapabilityDisplay = transport.CapabilityDisplay
)

// ExecOptions controls a non-interactive command execution.
type ExecOptions struct {
	// Timeout bounds the complete command, not an individual read. Zero uses
	// the backend's default; a shorter ctx deadline wins.
	Timeout time.Duration
}

// ExecResult is the captured result of a command that ran to completion. A
// non-zero ExitCode is a normal result, not an Execute error. Stdout and Stderr
// are kept separate for backends that provide both channels (SSH); the
// WebSocket backend merges terminal output and has no separate stderr.
type ExecResult struct {
	// Stdout is the command's captured standard output.
	Stdout []byte
	// Stderr is the command's captured standard error, when the backend
	// provides a separate channel.
	Stderr []byte
	// ExitCode is the remote command's exit status.
	ExitCode int
}

// Terminal is one logical terminal to an asset. Implementations serialize
// Execute calls unless documented otherwise; they are safe for concurrent use.
type Terminal interface {
	// Execute runs command. Connection failures, cancellation and timeouts are
	// returned as errors; any output captured before the failure is returned
	// alongside the error. A remote non-zero exit code is reported in the
	// result with a nil error. Once a command has been sent the backend never
	// retries it.
	Execute(ctx context.Context, command string, opts ExecOptions) (ExecResult, error)
	// Close releases the terminal and its connection. It is safe to call twice.
	Close() error
	// BackendName returns the stable backend identifier, for example "ssh".
	BackendName() string
}

// InteractiveTerminal is implemented by terminals that can relay an
// interactive shell on the local terminal. Interactive returns when the user
// disconnects (Ctrl+]) or the remote shell closes; it restores local terminal
// state before returning. A non-TTY stdin is an error. A Terminal returned by
// OpenTerminal implements InteractiveTerminal exactly when its backend
// supports interactive mode.
type InteractiveTerminal interface {
	Terminal
	// Interactive relays an interactive shell until the user or remote side
	// ends the session or ctx is done.
	Interactive(ctx context.Context) error
}

// OpenFunc establishes a ready terminal for one resolved asset. Connection
// setup must finish before it returns.
type OpenFunc func(ctx context.Context, session Session, asset Asset) (Terminal, error)

// normalizeBackendName applies the public aliases for the built-in backends.
// Unknown names are passed through verbatim so registered custom backends keep
// their exact names.
func normalizeBackendName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "auto":
		return "auto"
	case "ssh":
		return "ssh"
	case "ws", "websocket":
		return "ws"
	default:
		return name
	}
}

// OpenTerminal opens a terminal for a resolved asset through the process-wide
// backend registry. backend selects the backend:
//
//   - "" or "auto" (the default) tries "ssh" first and falls back to "ws"
//     only when connection setup of the previous backend fails. Once a
//     terminal is open, Execute and Interactive failures never trigger a
//     fallback or retry. If every AUTO backend fails, the returned error
//     joins each backend's failure.
//   - "ssh" selects the KoKo SSH backend; "ws" or "websocket" selects the KoKo
//     WebSocket backend.
//   - Any other name registered with RegisterBackend is passed through
//     verbatim. Unknown explicit names fail with ErrUnknownBackend without
//     trying another backend.
//
// session is the authenticated Session from Login and asset the resolved asset
// from Session.ResolveAsset. Both must be valid; a nil session is rejected.
// Callers must Close the returned terminal. The returned value implements
// InteractiveTerminal exactly when the backend supports interactive mode.
func OpenTerminal(ctx context.Context, backend string, session Session, asset Asset) (Terminal, error) {
	if session == nil {
		return nil, errors.New("jms: session must not be nil")
	}
	name := normalizeBackendName(backend)
	inner, err := transport.OpenBackend(nonNilContext(ctx), name, internalSession{session}, assetToInternal(asset))
	if err != nil {
		return nil, err
	}
	if inner == nil {
		return nil, fmt.Errorf("jms: backend %q returned no terminal", name)
	}
	return wrapTransportTerminal(inner), nil
}

// RegisterBackend registers a backend factory in the process-wide registry
// used by OpenTerminal. It lets applications add their own terminal backends
// (for example an in-process fake for tests) alongside the built-in "ssh" and
// "ws" backends.
//
// name must be non-empty and unique: registering a duplicate name, including
// the built-in names, returns an error and leaves the registry unchanged. open
// must be non-nil. An open function is called with the session and asset passed
// to OpenTerminal and must return a ready terminal; returning a nil terminal
// is an error. capabilities is optional metadata for BackendCapabilities and
// does not change the callable contract. Registered backends are addressed by
// name; "auto" only ever tries "ssh" and "ws".
func RegisterBackend(name string, open OpenFunc, capabilities ...Capability) error {
	if open == nil {
		return fmt.Errorf("jms: backend %q has a nil open function", name)
	}
	return transport.RegisterBackend(name, adaptOpenFunc(open), capabilities...)
}

// ListBackends returns the sorted names of every backend registered in the
// process-wide registry, including the built-in "ssh" and "ws" backends and
// any backend added with RegisterBackend.
func ListBackends() []string {
	return transport.ListBackends()
}

// BackendCapabilities returns the capability metadata registered for name, or
// nil when name is unknown.
func BackendCapabilities(name string) []Capability {
	return transport.BackendCapabilities(name)
}

// wrapTransportTerminal exposes an internal terminal as a public Terminal,
// preserving interactive capability only when the backend provides it.
func wrapTransportTerminal(inner transport.Terminal) Terminal {
	base := publicTerminal{inner: inner}
	if interactive, ok := inner.(transport.InteractiveTerminal); ok {
		return publicInteractiveTerminal{publicTerminal: base, interactive: interactive}
	}
	return base
}

// publicTerminal adapts a transport.Terminal to the public Terminal contract.
type publicTerminal struct {
	inner transport.Terminal
}

// Execute implements Terminal. The captured result is converted even when the
// backend reports an error, so partial output observed before a failure is not
// dropped by the facade.
func (t publicTerminal) Execute(ctx context.Context, command string, opts ExecOptions) (ExecResult, error) {
	result, err := t.inner.Execute(ctx, command, transport.ExecOptions{Timeout: opts.Timeout})
	return ExecResult{Stdout: result.Stdout, Stderr: result.Stderr, ExitCode: result.ExitCode}, err
}

// Close implements Terminal.
func (t publicTerminal) Close() error { return t.inner.Close() }

// BackendName implements Terminal.
func (t publicTerminal) BackendName() string { return t.inner.BackendName() }

// publicInteractiveTerminal adds Interactive to publicTerminal for backends
// that can relay an interactive shell.
type publicInteractiveTerminal struct {
	publicTerminal
	interactive transport.InteractiveTerminal
}

var _ InteractiveTerminal = publicInteractiveTerminal{}

// Interactive implements InteractiveTerminal.
func (t publicInteractiveTerminal) Interactive(ctx context.Context) error {
	return t.interactive.Interactive(ctx)
}

// adaptOpenFunc adapts a public backend factory to the internal OpenFunc shape
// so it can be stored in the process-wide registry. The public factory only
// ever sees public Session and Asset values.
func adaptOpenFunc(open OpenFunc) transport.OpenFunc {
	return func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error) {
		terminal, err := open(ctx, wrapInternalSession(session), assetFromInternal(asset))
		if err != nil {
			return nil, err
		}
		if terminal == nil {
			return nil, errors.New("jms: backend open function returned a nil terminal")
		}
		base := internalTerminal{inner: terminal}
		if interactive, ok := terminal.(InteractiveTerminal); ok {
			return internalInteractiveTerminal{internalTerminal: base, interactive: interactive}, nil
		}
		return base, nil
	}
}

// internalTerminal adapts a public Terminal to the internal transport.Terminal
// contract so a backend registered through RegisterBackend can be returned by
// OpenTerminal and used by other components expecting the internal contract.
type internalTerminal struct {
	inner Terminal
}

var _ transport.Terminal = internalTerminal{}

// Execute implements transport.Terminal, preserving partial output alongside an
// error from the wrapped public terminal.
func (t internalTerminal) Execute(ctx context.Context, command string, opts transport.ExecOptions) (transport.ExecResult, error) {
	result, err := t.inner.Execute(ctx, command, ExecOptions{Timeout: opts.Timeout})
	return transport.ExecResult{Stdout: result.Stdout, Stderr: result.Stderr, ExitCode: result.ExitCode}, err
}

// Close implements transport.Terminal.
func (t internalTerminal) Close() error { return t.inner.Close() }

// BackendName implements transport.Terminal.
func (t internalTerminal) BackendName() string { return t.inner.BackendName() }

// internalInteractiveTerminal adds Interactive for public backends that
// implement InteractiveTerminal.
type internalInteractiveTerminal struct {
	internalTerminal
	interactive InteractiveTerminal
}

var _ transport.InteractiveTerminal = internalInteractiveTerminal{}

// Interactive implements transport.InteractiveTerminal.
func (t internalInteractiveTerminal) Interactive(ctx context.Context) error {
	return t.interactive.Interactive(ctx)
}
