package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

func TestLoginHappyPath(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.openResult = h.interactive
	h.interactive.name = "ssh"

	code := h.run("login", "--config", h.configPath, "web-01@fake")
	h.requireExit(code, 0)

	if h.loginCalls != 1 || h.loginServers[0].Name != "fake" {
		t.Errorf("login calls = %d servers=%+v, want one login to the default server", h.loginCalls, h.loginServers)
	}
	wantResolve := resolveCall{name: "web-01"}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0] != wantResolve {
		t.Errorf("resolve calls = %+v, want %+v", h.session.resolveCalls, wantResolve)
	}
	if h.openCalls != 1 {
		t.Fatalf("open calls = %d, want 1", h.openCalls)
	}
	if len(h.openBackends) != 1 || h.openBackends[0] != "auto" {
		t.Errorf("OpenBackend backends = %q, want [auto]", h.openBackends)
	}
	if len(h.openedAssets) != 1 || h.openedAssets[0].Name != "web-01" {
		t.Errorf("opened assets = %+v, want web-01", h.openedAssets)
	}
	if len(h.openedSessions) != 1 || h.openedSessions[0] != h.session {
		t.Error("OpenBackend did not receive the authenticated session")
	}
	if h.interactive.interactiveCalls != 1 {
		t.Errorf("Interactive calls = %d, want 1", h.interactive.interactiveCalls)
	}
	if h.interactive.ctxErrAtCall != nil {
		t.Errorf("Interactive context was already canceled: %v", h.interactive.ctxErrAtCall)
	}
	if !h.interactive.closed || h.interactive.closeCalls != 1 {
		t.Errorf("interactive terminal closed = %v (calls=%d), want exactly one Close", h.interactive.closed, h.interactive.closeCalls)
	}
	if h.signalRegistrations != 1 || h.signalStops != 1 {
		t.Errorf("signal registrations/stops = %d/%d, want 1/1", h.signalRegistrations, h.signalStops)
	}
	// Login writes terminal streams directly: stdout stays clean and the
	// session is driven only through Interactive/Close.
	if h.out() != "" {
		t.Errorf("login wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Connected")
	requireContains(t, "stderr", h.errOut(), "backend=ssh")
	requireContains(t, "stderr", h.errOut(), "Ctrl+]")
	requireNotContains(t, "stderr", h.errOut(), "Error:")
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
	if h.terminal.closed || len(h.terminal.commands) != 0 {
		t.Error("login used the exec-only fake terminal")
	}
}

func TestLoginBackends(t *testing.T) {
	cases := []struct {
		name           string
		args           []string
		wantBackend    string
		terminalName   string
		wantLoggedName string
	}{
		{name: "default_is_auto", args: []string{"web-01@fake"}, wantBackend: "auto", wantLoggedName: "ssh"},
		{name: "ssh", args: []string{"-b", "ssh", "web-01@fake"}, wantBackend: "ssh", wantLoggedName: "ssh"},
		{name: "auto", args: []string{"-b", "auto", "web-01@fake"}, wantBackend: "auto", wantLoggedName: "ssh"},
		{name: "ws", args: []string{"-b", "ws", "web-01@fake"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "websocket_alias", args: []string{"-b", "websocket", "web-01@fake"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "case_insensitive_ws", args: []string{"-b", "WS", "web-01@fake"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "flags_after_target", args: []string{"web-01@fake", "-b", "ws"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		// auto is forwarded verbatim; the registry may have fallen back to ws,
		// and the CLI logs the backend that actually opened.
		{name: "auto_resolved_to_ws", args: []string{"-b", "auto", "web-01@fake"}, wantBackend: "auto", terminalName: "ws", wantLoggedName: "ws"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			h.openResult = h.interactive
			h.interactive.name = tc.terminalName
			args := append([]string{"login", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 0)
			if h.out() != "" {
				t.Errorf("login wrote to stdout: %q", h.out())
			}
			if len(h.openBackends) != 1 || h.openBackends[0] != tc.wantBackend {
				t.Errorf("OpenBackend backends = %q, want [%s]", h.openBackends, tc.wantBackend)
			}
			requireContains(t, "stderr", h.errOut(), "Connected")
			requireContains(t, "stderr", h.errOut(), "backend="+tc.wantLoggedName)
			requireNotContains(t, "stderr", h.errOut(), "not implemented")
			if h.interactive.interactiveCalls != 1 {
				t.Errorf("Interactive calls = %d, want 1", h.interactive.interactiveCalls)
			}
			if !h.interactive.closed {
				t.Error("interactive terminal was not closed")
			}
			if h.signalStops != 1 {
				t.Errorf("signal stops = %d, want 1", h.signalStops)
			}
		})
	}
}

func TestLoginAccountProtocolOverrides(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.openResult = h.interactive
	h.session.asset = jumpserver.Asset{Name: "web-01", Address: "10.0.0.11", Account: "root", Protocol: "rdp"}

	code := h.run("login", "--config", h.configPath, "-b", "ssh", "--account", "root", "--protocol", "rdp", "web-01@fake")
	h.requireExit(code, 0)
	want := resolveCall{name: "web-01", account: "root", protocol: "rdp"}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0] != want {
		t.Errorf("resolve calls = %+v, want %+v", h.session.resolveCalls, want)
	}
	if len(h.openedAssets) != 1 || h.openedAssets[0].Account != "root" || h.openedAssets[0].Protocol != "rdp" {
		t.Errorf("opened assets = %+v, want resolved asset with overrides", h.openedAssets)
	}
}

func TestLoginTargetParsing(t *testing.T) {
	cases := []struct {
		name       string
		target     string
		wantServer string
		wantAsset  string
	}{
		{name: "default_server", target: "web-01", wantServer: "fake", wantAsset: "web-01"},
		{name: "named_server", target: "web-01@fake", wantServer: "fake", wantAsset: "web-01"},
		{name: "leading_at_is_asset_text", target: "@weird", wantServer: "fake", wantAsset: "@weird"},
		{name: "trailing_at_is_asset_text", target: "web@", wantServer: "fake", wantAsset: "web@"},
		{name: "last_at_splits", target: "a@b@fake", wantServer: "fake", wantAsset: "a@b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			h.openResult = h.interactive
			code := h.run("login", "--config", h.configPath, tc.target)
			h.requireExit(code, 0)
			if h.loginCalls != 1 || h.loginServers[0].Name != tc.wantServer {
				t.Errorf("logged in to %+v, want server %q", h.loginServers, tc.wantServer)
			}
			if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0].name != tc.wantAsset {
				t.Errorf("resolve calls = %+v, want asset %q", h.session.resolveCalls, tc.wantAsset)
			}
			if len(h.openedAssets) != 1 || h.openedAssets[0].Name != tc.wantAsset {
				t.Errorf("opened assets = %+v, want asset %q", h.openedAssets, tc.wantAsset)
			}
			if h.interactive.interactiveCalls != 1 || !h.interactive.closed {
				t.Error("interactive session did not run and close exactly once")
			}
		})
	}
}

func TestLoginUsageErrors(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "missing_target", args: []string{}, wantErr: "requires a target"},
		{name: "no_positional_remote_command", args: []string{"web-01@fake", "echo", "hi"}, wantErr: "exactly one target"},
		{name: "empty_target", args: []string{""}, wantErr: "must not be empty"},
		{name: "invalid_backend", args: []string{"-b", "bogus", "web-01@fake"}, wantErr: "invalid backend"},
		{name: "empty_backend", args: []string{"-b", "", "web-01@fake"}, wantErr: "invalid backend"},
		{name: "unknown_flag", args: []string{"--nope", "web-01@fake"}, wantErr: "unknown flag"},
		{name: "missing_flag_value", args: []string{"-b"}, wantErr: "flag needs an argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			h.openResult = h.interactive
			args := append([]string{"login", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || h.openCalls != 0 || len(h.session.resolveCalls) != 0 {
				t.Errorf("usage error contacted the server: login=%d open=%d resolve=%d",
					h.loginCalls, h.openCalls, len(h.session.resolveCalls))
			}
			if h.interactive.interactiveCalls != 0 || h.signalRegistrations != 0 {
				t.Errorf("usage error started an interactive session or signal watcher")
			}
		})
	}

	t.Run("invalid_backend_rejected_before_config_load", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("login", "--config", h.configPath, "-b", "bogus", "web-01@fake")
		h.requireExit(code, 2)
		requireContains(t, "stderr", h.errOut(), "invalid backend")
		requireNotContains(t, "stderr", strings.ToLower(h.errOut()), "config file not found")
	})
}

func TestLoginErrors(t *testing.T) {
	t.Run("login_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("login failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "bad credentials")
		if h.openCalls != 0 || h.interactive.interactiveCalls != 0 || h.signalRegistrations != 0 {
			t.Error("login failure still opened a terminal or registered signals")
		}
	})

	t.Run("unknown_asset", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.session.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("login", "--config", h.configPath, "ghost@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown asset wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "ghost")
		if h.openCalls != 0 || h.interactive.interactiveCalls != 0 || h.signalRegistrations != 0 {
			t.Error("unknown asset still opened a terminal or registered signals")
		}
	})

	t.Run("resolve_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.session.resolveErr = errFake
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("resolve error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "injected fake failure")
		if h.openCalls != 0 {
			t.Error("resolve error still opened a terminal")
		}
	})

	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		code := h.run("login", "--config", h.configPath, "web-01@nosuch")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown server wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "available: fake")
		if h.loginCalls != 0 || h.openCalls != 0 {
			t.Error("unknown server triggered a login or terminal open")
		}
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		h.openResult = h.interactive
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("missing config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		if h.loginCalls != 0 || h.openCalls != 0 {
			t.Error("missing config triggered a login or terminal open")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("login created the missing config file")
		}
	})

	t.Run("no_default_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(`version: 1.0
default: ""
servers:
  fake:
    host: fake.invalid
    username: alice
    password: secret-password-value
    otp_secret: ""
`)
		code := h.run("login", "--config", h.configPath, "web-01")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("no-default error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "no default server")
		if h.loginCalls != 0 {
			t.Error("no-default error triggered a login attempt")
		}
	})

	t.Run("backend_setup_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.openBackendErr = errors.New("ssh: connect failed: dial failed")
		code := h.run("login", "--config", h.configPath, "-b", "ssh", "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("backend setup error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "dial failed")
		if len(h.openBackends) != 1 || h.openBackends[0] != "ssh" {
			t.Errorf("OpenBackend backends = %q, want [ssh]", h.openBackends)
		}
		if h.interactive.interactiveCalls != 0 {
			t.Error("Interactive ran despite a backend setup error")
		}
		if h.signalRegistrations != 1 || h.signalStops != 1 {
			t.Errorf("signal registrations/stops = %d/%d, want 1/1 after setup error", h.signalRegistrations, h.signalStops)
		}
	})

	t.Run("non_tty_interactive_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.interactive.interactiveErr = fmt.Errorf("ssh: interactive: %w", console.ErrNotTerminal)
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("non-TTY error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "TTY")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if h.interactive.interactiveCalls != 1 {
			t.Errorf("Interactive calls = %d, want 1", h.interactive.interactiveCalls)
		}
		// The terminal must be closed even when Interactive fails, and the
		// error is printed only after RunE (and its deferred Close) returns.
		if !h.interactive.closed || h.interactive.closeCalls != 1 {
			t.Errorf("interactive terminal closed = %v (calls=%d), want one Close", h.interactive.closed, h.interactive.closeCalls)
		}
		if h.signalStops != 1 {
			t.Errorf("signal stops = %d, want 1", h.signalStops)
		}
	})

	t.Run("interactive_backend_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openResult = h.interactive
		h.interactive.interactiveErr = errors.New("ssh: command execution failed: interactive relay: read remote: broken pipe")
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("interactive error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "broken pipe")
		if !h.interactive.closed {
			t.Error("interactive terminal was not closed after an interactive error")
		}
	})

	t.Run("terminal_without_interactive_support", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		// openResult stays nil: OpenBackend returns the exec-only fakeTerminal,
		// which does not implement transport.InteractiveTerminal.
		code := h.run("login", "--config", h.configPath, "web-01@fake")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("non-interactive backend error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "does not support interactive")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if h.interactive.interactiveCalls != 0 {
			t.Error("exec-only terminal unexpectedly ran Interactive")
		}
		if !h.terminal.closed || h.terminal.closeCalls != 1 {
			t.Errorf("exec-only terminal closed = %v (calls=%d), want exactly one Close", h.terminal.closed, h.terminal.closeCalls)
		}
		if h.signalStops != 1 {
			t.Errorf("signal stops = %d, want 1", h.signalStops)
		}
	})
}

func TestLoginSignalCancellation(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.openResult = h.interactive
	h.interactive.name = "ssh"
	h.interactive.waitForCtx = true
	h.signalCh = make(chan os.Signal, 2)
	// A termination signal delivered while the interactive session is active
	// cancels the context so the backend/console can restore the terminal.
	h.signalCh <- os.Interrupt

	code := h.run("login", "--config", h.configPath, "web-01@fake")
	h.requireExit(code, 1)

	if h.out() != "" {
		t.Errorf("signal-canceled login wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", h.errOut(), "context canceled")
	requireNotContains(t, "stderr", h.errOut(), "panic:")
	if h.interactive.interactiveCalls != 1 {
		t.Errorf("Interactive calls = %d, want 1", h.interactive.interactiveCalls)
	}
	if !h.interactive.closed || h.interactive.closeCalls != 1 {
		t.Errorf("interactive terminal closed = %v (calls=%d), want one Close after signal cancellation", h.interactive.closed, h.interactive.closeCalls)
	}
	if h.signalRegistrations != 1 || h.signalStops != 1 {
		t.Errorf("signal registrations/stops = %d/%d, want 1/1", h.signalRegistrations, h.signalStops)
	}
}

// TestInteractiveContextSecondSignalRedelivered unit-tests the signal watcher:
// the first signal cancels the context gracefully, while a second signal is
// not swallowed (it is re-delivered for the default terminating disposition).
func TestInteractiveContextSecondSignalRedelivered(t *testing.T) {
	sigCh := make(chan os.Signal, 2)
	stopped := 0
	notify := func() (<-chan os.Signal, func()) {
		return sigCh, func() { stopped++ }
	}

	redelivered := make(chan os.Signal, 1)
	previous := redeliverSignal
	redeliverSignal = func(sig os.Signal) { redelivered <- sig }
	t.Cleanup(func() { redeliverSignal = previous })

	ctx, stop := interactiveContext(context.Background(), notify)
	defer stop()

	if ctx.Err() != nil {
		t.Fatalf("context canceled before any signal: %v", ctx.Err())
	}
	sigCh <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("first signal did not cancel the interactive context")
	}
	if ctx.Err() != context.Canceled {
		t.Errorf("context error = %v, want context.Canceled", ctx.Err())
	}

	sigCh <- os.Interrupt
	select {
	case got := <-redelivered:
		if got != os.Interrupt {
			t.Errorf("redelivered signal = %v, want os.Interrupt", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second termination signal was swallowed instead of being re-delivered")
	}

	stop()
	if stopped != 1 {
		t.Errorf("signal stop called %d times, want 1", stopped)
	}
}

func TestInteractiveContextNeverFiringSignal(t *testing.T) {
	// A signal source that never fires must not cancel the session context;
	// stopping it must still release the watcher without panicking.
	stopped := 0
	notify := func() (<-chan os.Signal, func()) {
		return make(chan os.Signal, 1), func() { stopped++ }
	}
	ctx, stop := interactiveContext(context.Background(), notify)
	select {
	case <-ctx.Done():
		t.Fatal("context was canceled without a signal")
	default:
	}
	stop()
	if stopped != 1 {
		t.Errorf("signal stop called %d times, want 1", stopped)
	}
	if ctx.Err() != context.Canceled {
		t.Errorf("context error after stop = %v, want context.Canceled", ctx.Err())
	}
}
