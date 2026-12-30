package cli

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

func TestExecPassesAllTokensAfterTarget(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.terminal.result = transport.ExecResult{Stdout: []byte("exec-ok-marker\n")}

	code := h.run(
		"exec", "--config", h.configPath,
		"-b", "ssh", "-t", "7", "--account", "root", "--protocol", "ssh",
		"web-01@fake",
		"printf", "'%s\\n'", "-n", "-b", "ws", "--", "--help", "-t", "9",
		"--config", "/remote/config", "--account", "remote-account", "--protocol", "rdp",
	)
	h.requireExit(code, 0)

	wantCommand := "printf '%s\\n' -n -b ws -- --help -t 9 --config /remote/config --account remote-account --protocol rdp"
	if len(h.terminal.commands) != 1 || h.terminal.commands[0] != wantCommand {
		t.Errorf("remote command = %q, want %q", h.terminal.commands, wantCommand)
	}
	if h.out() != "exec-ok-marker\n" {
		t.Errorf("stdout = %q, want %q", h.out(), "exec-ok-marker\n")
	}
	requireNotContains(t, "stderr", h.errOut(), "exec-ok-marker")

	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1", h.loginCalls)
	}
	loginServer := h.loginServers[0]
	if loginServer.Name != "fake" || loginServer.Host != "fake.invalid" ||
		loginServer.Username != "alice" || loginServer.Password != "secret-password-value" {
		t.Errorf("login server = %+v, want resolved default server credentials", loginServer)
	}
	if len(h.session.resolveCalls) != 1 {
		t.Fatalf("resolve calls = %d, want 1", len(h.session.resolveCalls))
	}
	wantResolve := resolveCall{name: "web-01", account: "root", protocol: "ssh"}
	if h.session.resolveCalls[0] != wantResolve {
		t.Errorf("resolve call = %+v, want %+v", h.session.resolveCalls[0], wantResolve)
	}
	if h.openCalls != 1 || len(h.openedAssets) != 1 || h.openedAssets[0].Name != "web-01" {
		t.Errorf("open calls = %d assets=%+v, want one open of web-01", h.openCalls, h.openedAssets)
	}
	if len(h.terminal.timeouts) != 1 || h.terminal.timeouts[0] != 7*time.Second {
		t.Errorf("exec timeout = %v, want 7s", h.terminal.timeouts)
	}
	if !h.terminal.hasDeadline[0] {
		t.Error("exec context has no deadline; overall timeout was not applied")
	}
	if !h.terminal.closed || h.terminal.closeCalls != 1 {
		t.Errorf("terminal closed = %v (calls=%d), want exactly one Close", h.terminal.closed, h.terminal.closeCalls)
	}
}

func TestExecDashDashBeforeTarget(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.terminal.result = transport.ExecResult{Stdout: []byte("ok\n")}

	code := h.run("exec", "--config", h.configPath, "-b", "ssh", "--", "web-01@fake", "echo", "--", "-n")
	h.requireExit(code, 0)
	if want := "echo -- -n"; len(h.terminal.commands) != 1 || h.terminal.commands[0] != want {
		t.Errorf("remote command = %q, want %q", h.terminal.commands, want)
	}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0].name != "web-01" {
		t.Errorf("resolve calls = %+v, want web-01", h.session.resolveCalls)
	}
}

func TestExecBackends(t *testing.T) {
	cases := []struct {
		name           string
		args           []string
		wantBackend    string
		terminalName   string
		wantLoggedName string
	}{
		{name: "default_is_auto", args: []string{"web-01@fake", "echo hi"}, wantBackend: "auto", wantLoggedName: "ssh"},
		{name: "ssh", args: []string{"-b", "ssh", "web-01@fake", "echo hi"}, wantBackend: "ssh", wantLoggedName: "ssh"},
		{name: "auto", args: []string{"-b", "auto", "web-01@fake", "echo hi"}, wantBackend: "auto", wantLoggedName: "ssh"},
		{name: "long_ssh", args: []string{"--backend", "ssh", "web-01@fake", "echo hi"}, wantBackend: "ssh", wantLoggedName: "ssh"},
		{name: "case_insensitive_ssh", args: []string{"-b", "SSH", "web-01@fake", "echo hi"}, wantBackend: "ssh", wantLoggedName: "ssh"},
		{name: "ws", args: []string{"-b", "ws", "web-01@fake", "echo hi"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "case_insensitive_ws", args: []string{"-b", "WS", "web-01@fake", "echo hi"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "websocket_alias", args: []string{"-b", "websocket", "web-01@fake", "echo hi"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		{name: "long_ws", args: []string{"--backend", "ws", "web-01@fake", "echo hi"}, wantBackend: "ws", terminalName: "ws", wantLoggedName: "ws"},
		// "auto" is forwarded verbatim to the registry. When the registry's
		// outcome is ws (SSH setup failed and WS succeeded), the CLI logs the
		// backend that actually opened.
		{name: "auto_resolved_to_ws", args: []string{"-b", "auto", "web-01@fake", "echo hi"}, wantBackend: "auto", terminalName: "ws", wantLoggedName: "ws"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			h.terminal.result = transport.ExecResult{Stdout: []byte("ok\n")}
			h.terminal.name = tc.terminalName
			args := append([]string{"exec", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 0)
			if h.openCalls != 1 || len(h.openBackends) != 1 || h.openBackends[0] != tc.wantBackend {
				t.Errorf("OpenBackend calls = %d backends=%q, want exactly one with %q", h.openCalls, h.openBackends, tc.wantBackend)
			}
			if len(h.openedSessions) != 1 || h.openedSessions[0] != h.session {
				t.Errorf("OpenBackend did not receive the authenticated session")
			}
			if len(h.terminal.commands) != 1 || h.terminal.commands[0] != "echo hi" {
				t.Errorf("remote command = %q, want echo hi", h.terminal.commands)
			}
			if h.out() != "ok\n" {
				t.Errorf("stdout = %q, want %q", h.out(), "ok\n")
			}
			// The actual backend from Terminal.BackendName() is logged after
			// opening, never an assumed backend before opening.
			requireContains(t, "stderr", h.errOut(), "backend="+tc.wantLoggedName)
			requireNotContains(t, "stderr", h.errOut(), "not implemented")
			if !h.terminal.closed {
				t.Error("terminal was not closed after a successful exec")
			}
		})
	}
}

func TestExecWSMergedStreamRouting(t *testing.T) {
	t.Run("success_prints_merged_stream_to_stdout", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.name = "ws"
		h.terminal.result = transport.ExecResult{Stdout: []byte("ws-out-marker\nws-err-marker\n")}
		code := h.run("exec", "--config", h.configPath, "-b", "ws", "web-01@fake", "echo hi")
		h.requireExit(code, 0)
		// WS merges remote stdout and stderr into one terminal stream. The CLI
		// must not try to split it: everything lands on stdout on success.
		if h.out() != "ws-out-marker\nws-err-marker\n" {
			t.Errorf("stdout = %q, want the merged terminal stream", h.out())
		}
		requireNotContains(t, "stdout", h.out(), "level=")
		requireNotContains(t, "stderr", h.errOut(), "ws-out-marker")
		requireNotContains(t, "stderr", h.errOut(), "ws-err-marker")
	})

	t.Run("nonzero_moves_merged_stream_to_stderr", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.name = "ws"
		h.terminal.result = transport.ExecResult{
			Stdout:   []byte("ws-out-42\nws-err-42\n"),
			ExitCode: 42,
		}
		code := h.run("exec", "--config", h.configPath, "-b", "ws", "web-01@fake", "exit 42")
		h.requireExit(code, 42)
		if h.out() != "" {
			t.Errorf("non-zero WS exit wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "ws-out-42")
		requireContains(t, "stderr", h.errOut(), "ws-err-42")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
	})
}

func TestExecWSBackendSetupErrorIsRuntimeError(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.openBackendErr = errors.New("ws: websocket handshake failed")
	code := h.run("exec", "--config", h.configPath, "-b", "ws", "web-01@fake", "echo hi")
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("WS setup error wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", h.errOut(), "ws: websocket handshake failed")
	requireNotContains(t, "stderr", h.errOut(), "not implemented")
	if h.openBackends[0] != "ws" {
		t.Errorf("OpenBackend backend = %q, want ws", h.openBackends)
	}
	if len(h.terminal.commands) != 0 {
		t.Error("WS setup failure still ran a command")
	}
}

func TestExecAutoBackendSetupError(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.openBackendErr = errors.New("transport: all AUTO backends failed: ssh: connect failed; ws: dial failed")
	code := h.run("exec", "--config", h.configPath, "-b", "auto", "web-01@fake", "echo hi")
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("auto setup error wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", h.errOut(), "all AUTO backends failed")
	// The CLI forwards auto once; fallback and its error aggregation belong to
	// the registry, not to a CLI-side retry loop.
	if len(h.openBackends) != 1 || h.openBackends[0] != "auto" {
		t.Errorf("OpenBackend backends = %q, want exactly [auto]", h.openBackends)
	}
}

func TestExecUsageErrors(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "missing_target_and_command",
			args:    []string{},
			wantErr: "target and a command",
		},
		{
			name:    "missing_command",
			args:    []string{"web-01@fake"},
			wantErr: "requires a command",
		},
		{
			name:    "empty_target",
			args:    []string{"", "echo", "hi"},
			wantErr: "must not be empty",
		},
		{
			name:    "invalid_backend",
			args:    []string{"-b", "bogus", "web-01@fake", "echo", "hi"},
			wantErr: "invalid backend",
		},
		{
			name:    "empty_backend",
			args:    []string{"-b", "", "web-01@fake", "echo", "hi"},
			wantErr: "invalid backend",
		},
		{
			name:    "invalid_timeout_text",
			args:    []string{"-t", "notanumber", "web-01@fake", "echo", "hi"},
			wantErr: "invalid argument",
		},
		{
			name:    "zero_timeout",
			args:    []string{"-t", "0", "web-01@fake", "echo", "hi"},
			wantErr: "invalid timeout",
		},
		{
			name:    "negative_timeout",
			args:    []string{"--timeout=-1", "web-01@fake", "echo", "hi"},
			wantErr: "invalid timeout",
		},
		{
			name:    "unknown_flag",
			args:    []string{"--nope", "web-01@fake", "echo", "hi"},
			wantErr: "unknown flag",
		},
		{
			name:    "missing_flag_value",
			args:    []string{"-b"},
			wantErr: "flag needs an argument",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			args := append([]string{"exec", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || h.openCalls != 0 || len(h.session.resolveCalls) != 0 || h.session.tokenCalls != 0 {
				t.Errorf("usage error contacted the server: login=%d open=%d resolve=%d token=%d",
					h.loginCalls, h.openCalls, len(h.session.resolveCalls), h.session.tokenCalls)
			}
		})
	}
}

func TestExecOutputAndExitCodes(t *testing.T) {
	t.Run("success_trims_stdout_and_separates_stderr", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{
			Stdout: []byte("  exec-ok-marker  \n\n"),
			Stderr: []byte("remote-warn-marker\n"),
		}
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "echo hi")
		h.requireExit(code, 0)
		if h.out() != "exec-ok-marker\n" {
			t.Errorf("stdout = %q, want %q", h.out(), "exec-ok-marker\n")
		}
		requireContains(t, "stderr", h.errOut(), "remote-warn-marker")
		requireNotContains(t, "stderr", h.errOut(), "exec-ok-marker")
		requireNotContains(t, "stdout", h.out(), "remote-warn-marker")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
		requireNotContains(t, "stdout", h.out(), "level=")
		if !h.terminal.closed {
			t.Error("terminal was not closed")
		}
	})

	t.Run("success_with_empty_stdout_writes_one_newline", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{}
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "true")
		h.requireExit(code, 0)
		if h.out() != "\n" {
			t.Errorf("stdout = %q, want a single newline for trimmed empty stdout", h.out())
		}
	})

	t.Run("remote_nonzero_propagates_code_and_moves_all_output_to_stderr", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{
			Stdout:   []byte("remote-out-42\n"),
			Stderr:   []byte("remote-err-42\n"),
			ExitCode: 42,
		}
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "exit 42")
		h.requireExit(code, 42)
		if h.out() != "" {
			t.Errorf("non-zero remote exit wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "remote-out-42")
		requireContains(t, "stderr", h.errOut(), "remote-err-42")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
		if !h.terminal.closed {
			t.Error("terminal was not closed after a non-zero remote exit")
		}
	})

	t.Run("remote_nonzero_silent", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{ExitCode: 7}
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "exit 7")
		h.requireExit(code, 7)
		if h.out() != "" {
			t.Errorf("silent non-zero exit wrote to stdout: %q", h.out())
		}
		requireNotContains(t, "stderr", h.errOut(), "Error:")
	})

	t.Run("remote_exit_127", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{
			Stderr:   []byte("sh: 1: /nonexistent: not found\n"),
			ExitCode: 127,
		}
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "/nonexistent")
		h.requireExit(code, 127)
		requireContains(t, "stderr", h.errOut(), "not found")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
	})

	t.Run("runtime_exec_error_reports_partial_output_and_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.result = transport.ExecResult{
			Stdout: []byte("partial-out\n"),
			Stderr: []byte("partial-err\n"),
		}
		h.terminal.execErr = errors.New("ssh: connection lost")
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "echo hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("runtime exec error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "ssh: connection lost")
		requireContains(t, "stderr", h.errOut(), "partial-out")
		requireContains(t, "stderr", h.errOut(), "partial-err")
		if !h.terminal.closed {
			t.Error("terminal was not closed after an execute error")
		}
	})

	t.Run("runtime_exec_error_without_output", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.terminal.execErr = errors.New("ssh: connection lost")
		code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "echo hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("runtime exec error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "connection lost")
	})
}

func TestExecTimeout(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.terminal.waitForCtx = true

	start := time.Now()
	code := h.run("exec", "--config", h.configPath, "-b", "ssh", "-t", "1", "web-01@fake", "sleep 5")
	elapsed := time.Since(start)

	h.requireExit(code, 1)
	if elapsed > 8*time.Second {
		t.Errorf("timed-out exec took %s to return; expected prompt cleanup after the 1s timeout", elapsed)
	}
	if h.out() != "" {
		t.Errorf("timed-out exec wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", strings.ToLower(h.errOut()), "timed out")
	if len(h.terminal.timeouts) != 1 || h.terminal.timeouts[0] != time.Second {
		t.Errorf("exec timeout = %v, want 1s", h.terminal.timeouts)
	}
	if !h.terminal.hasDeadline[0] {
		t.Error("exec context has no deadline; timeout did not cancel the context")
	}
	if !h.terminal.closed {
		t.Error("terminal was not closed after a timeout")
	}
}

func TestExecSignalCancellationClosesRemoteSession(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.terminal.waitForCtx = true
	h.signalCh = make(chan os.Signal, 2)
	h.signalCh <- os.Interrupt

	code := h.run("exec", "--config", h.configPath, "-b", "ssh", "web-01@fake", "sleep 60")
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("signal-canceled exec wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "context canceled")
	if !h.terminal.closed || h.terminal.closeCalls != 1 {
		t.Errorf("terminal closed = %v (calls=%d), want one Close after signal cancellation", h.terminal.closed, h.terminal.closeCalls)
	}
	if h.signalRegistrations != 1 || h.signalStops != 1 {
		t.Errorf("signal registrations/stops = %d/%d, want 1/1", h.signalRegistrations, h.signalStops)
	}
}

func TestExecTargetResolution(t *testing.T) {
	cases := []struct {
		name         string
		target       string
		wantServer   string
		wantAsset    string
		extraServers string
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
			h.terminal.result = transport.ExecResult{Stdout: []byte("ok\n")}
			code := h.run("exec", "--config", h.configPath, tc.target, "echo hi")
			h.requireExit(code, 0)
			if h.loginCalls != 1 || h.loginServers[0].Name != tc.wantServer {
				t.Errorf("logged in to %+v, want server %q", h.loginServers, tc.wantServer)
			}
			if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0].name != tc.wantAsset {
				t.Errorf("resolve calls = %+v, want asset %q", h.session.resolveCalls, tc.wantAsset)
			}
		})
	}
}

func TestExecAssetAndServerErrors(t *testing.T) {
	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("exec", "--config", h.configPath, "web-01@nosuch", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown server wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "available: fake")
		if h.loginCalls != 0 {
			t.Errorf("unknown server triggered a login attempt")
		}
	})

	t.Run("unknown_asset", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("exec", "--config", h.configPath, "ghost@fake", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown asset wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "ghost")
		if h.openCalls != 0 || len(h.terminal.commands) != 0 {
			t.Error("unknown asset still tried to open a terminal")
		}
	})

	t.Run("resolve_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = errFake
		code := h.run("exec", "--config", h.configPath, "web-01@fake", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("resolve error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "injected fake failure")
		if h.openCalls != 0 {
			t.Error("resolve error still tried to open a terminal")
		}
	})

	t.Run("login_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.loginErr = &jumpserver.AuthError{Op: "form login", Message: "Form login failed for 'alice': no session cookie."}
		code := h.run("exec", "--config", h.configPath, "web-01@fake", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("login error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "no session cookie")
		if h.openCalls != 0 {
			t.Error("login error still tried to open a terminal")
		}
	})

	t.Run("open_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.openBackendErr = errors.New("dial failed")
		code := h.run("exec", "--config", h.configPath, "web-01@fake", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("open error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "dial failed")
		if len(h.terminal.commands) != 0 {
			t.Error("open error still ran a command")
		}
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("exec", "--config", h.configPath, "web-01@fake", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("missing config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		if h.loginCalls != 0 {
			t.Error("missing config triggered a login attempt")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("exec created the missing config file")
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
		code := h.run("exec", "--config", h.configPath, "web-01", "echo", "hi")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("no-default error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "no default server")
		if h.loginCalls != 0 {
			t.Error("no-default error triggered a login attempt")
		}
	})
}
