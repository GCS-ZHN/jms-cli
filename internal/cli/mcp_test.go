package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	jms "github.com/GCS-ZHN/jms-cli"
)

const testMCPVersion = "v1.2.3-mcp-test"

// withTestVersion injects a build version for one test and restores the
// package-level jms.Version afterwards. Tests using it must not run in
// parallel with other version-sensitive tests (none in this package do).
func withTestVersion(t *testing.T, version string) {
	t.Helper()
	previous := jms.Version
	jms.Version = version
	t.Cleanup(func() { jms.Version = previous })
}

func TestMCPConfigPrecedence(t *testing.T) {
	withTestVersion(t, testMCPVersion)
	cases := []struct {
		name string
		env  string
		args []string
		want string
	}{
		{
			name: "no_flag_no_env_uses_platform_default",
			env:  "", args: []string{"mcp"}, want: "",
		},
		{
			name: "env_fallback",
			env:  "/env/config.yaml", args: []string{"mcp"}, want: "/env/config.yaml",
		},
		{
			name: "explicit_flag_beats_env",
			env:  "/env/config.yaml", args: []string{"mcp", "--config", "/flag/config.yaml"}, want: "/flag/config.yaml",
		},
		{
			name: "explicit_flag_equals_beats_env",
			env:  "/env/config.yaml", args: []string{"mcp", "--config=/flag/config.yaml"}, want: "/flag/config.yaml",
		},
		{
			name: "explicit_flag_before_subcommand_beats_env",
			env:  "/env/config.yaml", args: []string{"--config", "/flag/config.yaml", "mcp"}, want: "/flag/config.yaml",
		},
		{
			name: "empty_flag_falls_back_to_env",
			env:  "/env/config.yaml", args: []string{"mcp", "--config", ""}, want: "/env/config.yaml",
		},
		{
			name: "empty_flag_equals_falls_back_to_env",
			env:  "/env/config.yaml", args: []string{"mcp", "--config="}, want: "/env/config.yaml",
		},
		{
			name: "empty_flag_without_env_uses_platform_default",
			env:  "", args: []string{"mcp", "--config", ""}, want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JMS_CONFIG", tc.env)
			h := newHarness(t)
			code := h.run(tc.args...)
			h.requireExit(code, 0)

			if len(h.mcpCalls) != 1 {
				t.Fatalf("RunMCP calls = %d, want 1", len(h.mcpCalls))
			}
			call := h.mcpCalls[0]
			if call.configPath != tc.want {
				t.Errorf("RunMCP configPath = %q, want %q (flag=%v env=%q)", call.configPath, tc.want, tc.args, tc.env)
			}
			if call.version != testMCPVersion {
				t.Errorf("RunMCP version = %q, want the build version %q", call.version, testMCPVersion)
			}
			if call.ctxErr != nil {
				t.Errorf("RunMCP context was already cancelled: %v", call.ctxErr)
			}
			// The CLI wrapper writes nothing to stdout or stderr on success;
			// stdout belongs to the MCP protocol.
			if h.out() != "" {
				t.Errorf("jms mcp wrote to stdout: %q", h.out())
			}
			if h.errOut() != "" {
				t.Errorf("jms mcp wrote to stderr on success: %q", h.errOut())
			}
			// The wrapper must not resolve config, authenticate, transfer or
			// touch signal handlers; the MCP server does all of that lazily.
			if h.loginCalls != 0 || h.openCalls != 0 || len(h.directCalls) != 0 ||
				len(h.relayTransferCalls) != 0 || len(h.dialCalls) != 0 || h.signalRegistrations != 0 {
				t.Errorf("mcp wrapper performed unrelated work: login=%d open=%d direct=%d relay=%d dial=%d signals=%d",
					h.loginCalls, h.openCalls, len(h.directCalls), len(h.relayTransferCalls),
					len(h.dialCalls), h.signalRegistrations)
			}
			if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
				t.Error("mcp command created the test config file")
			}
		})
	}
}

func TestMCPRunSuccessAndErrors(t *testing.T) {
	withTestVersion(t, testMCPVersion)
	t.Setenv("JMS_CONFIG", "")

	t.Run("success_returns_zero_and_keeps_stdout_untouched", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("mcp")
		h.requireExit(code, 0)
		if h.out() != "" {
			t.Errorf("stdout = %q, want empty (stdout is the MCP protocol)", h.out())
		}
		if h.errOut() != "" {
			t.Errorf("stderr = %q, want empty on success", h.errOut())
		}
		if len(h.mcpCalls) != 1 || h.mcpCalls[0].version != testMCPVersion || h.mcpCalls[0].configPath != "" {
			t.Errorf("RunMCP calls = %+v, want one call with version %q and empty config path", h.mcpCalls, testMCPVersion)
		}
	})

	t.Run("server_error_maps_to_exit_one", func(t *testing.T) {
		h := newHarness(t)
		h.runMCP = func(context.Context, string, string) error {
			return errors.New("transport broken")
		}
		code := h.run("mcp")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("server error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "mcp server:")
		requireContains(t, "stderr", h.errOut(), "transport broken")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if len(h.mcpCalls) != 1 {
			t.Errorf("RunMCP calls = %d, want 1", len(h.mcpCalls))
		}
	})

	t.Run("context_canceled_is_a_normal_exit", func(t *testing.T) {
		h := newHarness(t)
		h.runMCP = func(context.Context, string, string) error {
			return context.Canceled
		}
		code := h.run("mcp")
		h.requireExit(code, 0)
		if h.out() != "" {
			t.Errorf("cancelled mcp wrote to stdout: %q", h.out())
		}
		if h.errOut() != "" {
			t.Errorf("cancelled mcp wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("wrapped_context_canceled_is_a_normal_exit", func(t *testing.T) {
		h := newHarness(t)
		h.runMCP = func(context.Context, string, string) error {
			return fmt.Errorf("serve: %w", context.Canceled)
		}
		code := h.run("mcp")
		h.requireExit(code, 0)
		if h.out() != "" || h.errOut() != "" {
			t.Errorf("wrapped cancel produced output: stdout=%q stderr=%q", h.out(), h.errOut())
		}
	})

	t.Run("eof_is_a_normal_exit", func(t *testing.T) {
		for _, serveErr := range []error{io.EOF, fmt.Errorf("serve: %w", io.EOF)} {
			h := newHarness(t)
			h.runMCP = func(context.Context, string, string) error {
				return serveErr
			}
			code := h.run("mcp")
			h.requireExit(code, 0)
			if h.out() != "" || h.errOut() != "" {
				t.Errorf("EOF (%v) produced output: stdout=%q stderr=%q", serveErr, h.out(), h.errOut())
			}
		}
	})

	t.Run("deadline_exceeded_is_a_runtime_error", func(t *testing.T) {
		h := newHarness(t)
		h.runMCP = func(context.Context, string, string) error {
			return context.DeadlineExceeded
		}
		code := h.run("mcp")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("deadline error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "mcp server:")
		requireContains(t, "stderr", h.errOut(), "context deadline exceeded")
	})
}

func TestMCPUsageAndHelp(t *testing.T) {
	t.Run("no_positional_arguments", func(t *testing.T) {
		cases := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{name: "one_extra", args: []string{"mcp", "extra"}, wantErr: "does not accept positional arguments"},
			{name: "two_extra", args: []string{"mcp", "a", "b"}, wantErr: "does not accept positional arguments"},
			{name: "unknown_flag", args: []string{"mcp", "--nope"}, wantErr: "unknown flag"},
			{name: "config_missing_value", args: []string{"mcp", "--config"}, wantErr: "flag needs an argument"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t)
				code := h.run(tc.args...)
				h.requireExit(code, 2)
				if h.out() != "" {
					t.Errorf("usage error wrote to stdout: %q", h.out())
				}
				requireContains(t, "stderr", h.errOut(), "Error:")
				requireContains(t, "stderr", h.errOut(), tc.wantErr)
				requireNotContains(t, "stderr", h.errOut(), "panic:")
				if len(h.mcpCalls) != 0 {
					t.Errorf("usage error started the MCP server %d time(s)", len(h.mcpCalls))
				}
				if h.loginCalls != 0 {
					t.Error("usage error performed a login")
				}
			})
		}
	})

	t.Run("help_does_not_start_server", func(t *testing.T) {
		for _, args := range [][]string{{"mcp", "--help"}, {"mcp", "-h"}, {"help", "mcp"}} {
			h := newHarness(t)
			code := h.run(args...)
			h.requireExit(code, 0)
			out := h.out()
			for _, want := range []string{"Model Context Protocol", "stdin/stdout", "JMS_CONFIG", "Usage:"} {
				requireContains(t, "mcp help", out, want)
			}
			if h.errOut() != "" {
				t.Errorf("%v wrote to stderr: %q", args, h.errOut())
			}
			if len(h.mcpCalls) != 0 {
				t.Errorf("%v started the MCP server", args)
			}
		}
	})
}

func TestVersionFlag(t *testing.T) {
	withTestVersion(t, "v9.8.7-test")

	t.Run("prints_injected_version", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("--version")
		h.requireExit(code, 0)
		want := "jms version v9.8.7-test\n"
		if h.out() != want {
			t.Errorf("stdout = %q, want %q", h.out(), want)
		}
		if h.errOut() != "" {
			t.Errorf("--version wrote to stderr: %q", h.errOut())
		}
		if len(h.mcpCalls) != 0 || h.loginCalls != 0 {
			t.Error("--version started work or contacted the server")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("--version created the config file")
		}
	})

	t.Run("global_log_level_does_not_pollute_version_output", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("-l", "debug", "--version")
		h.requireExit(code, 0)
		if h.out() != "jms version v9.8.7-test\n" {
			t.Errorf("stdout = %q, want only the version line", h.out())
		}
		if h.errOut() != "" {
			t.Errorf("-l debug --version wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("help_lists_version_and_mcp", func(t *testing.T) {
		for _, args := range [][]string{{"--help"}, {"-h"}, {}} {
			h := newHarness(t)
			code := h.run(args...)
			h.requireExit(code, 0)
			out := h.out()
			for _, want := range []string{"--version", "mcp", "Model Context Protocol", "Usage:"} {
				requireContains(t, "root help", out, want)
			}
			requireNotContains(t, "root help", out, "--config")
			if h.errOut() != "" {
				t.Errorf("%v wrote to stderr: %q", args, h.errOut())
			}
			if len(h.mcpCalls) != 0 {
				t.Errorf("%v started the MCP server", args)
			}
		}
	})
}

// TestJMSConfigIgnoredByOtherCommands proves that the mcp-only JMS_CONFIG
// fallback does not leak into the rest of the CLI: without --config, other
// commands still resolve the platform default, even when JMS_CONFIG points at
// a valid config file.
func TestJMSConfigIgnoredByOtherCommands(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg-config")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	platformDefault := filepath.Join(xdg, "jms", "config.yaml")

	envConfig := filepath.Join(t.TempDir(), "env-config.yaml")
	envBody := `version: 1.0
default: fromenv
servers:
  fromenv:
    host: env.invalid
    username: envuser
    password: env-password-not-real
    otp_secret: ""
`
	if err := os.WriteFile(envConfig, []byte(envBody), 0o600); err != nil {
		t.Fatalf("write JMS_CONFIG target: %v", err)
	}
	t.Setenv("JMS_CONFIG", envConfig)

	for _, args := range [][]string{
		{"config", "list"},
		{"ls"},
		{"exec", "web-01@fake", "echo", "hi"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			h := newHarness(t)
			code := h.run(args...)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("%v wrote to stdout: %q", args, h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireContains(t, "stderr", strings.ToLower(h.errOut()), "config file not found")
			// The platform default was used, not JMS_CONFIG's target.
			requireContains(t, "stderr", h.errOut(), platformDefault)
			requireNotContains(t, "stderr", h.errOut(), envConfig)
			requireNotContains(t, "stderr", h.errOut(), "fromenv")
			if h.loginCalls != 0 || len(h.mcpCalls) != 0 {
				t.Errorf("%v used JMS_CONFIG: login=%d mcp=%d", args, h.loginCalls, len(h.mcpCalls))
			}
			if _, err := os.Stat(platformDefault); !os.IsNotExist(err) {
				t.Errorf("%v created the platform default config", args)
			}
		})
	}

	t.Run("explicit_config_flag_still_wins", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("config", "list", "--config", h.configPath)
		h.requireExit(code, 0)
		requireContains(t, "stdout", h.out(), "fake")
		requireNotContains(t, "stdout", h.out(), "fromenv")
	})

	t.Run("mcp_alone_honors_JMS_CONFIG", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("mcp")
		h.requireExit(code, 0)
		if len(h.mcpCalls) != 1 || h.mcpCalls[0].configPath != envConfig {
			t.Errorf("RunMCP calls = %+v, want configPath %q from JMS_CONFIG", h.mcpCalls, envConfig)
		}
	})
}
