package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

func testAssets() []jumpserver.Asset {
	return []jumpserver.Asset{
		{Name: "web-01", Address: "10.0.0.11", Platform: "Linux", Type: "Host"},
		{Name: "db-01", Address: "10.0.0.12", Platform: "Linux", Type: "Host"},
	}
}

func TestLSDefaultServer(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.session.assets = testAssets()
	before := h.readConfig()
	beforeMode := h.configMode()

	code := h.run("ls", "--config", h.configPath)
	h.requireExit(code, 0)

	out := h.out()
	for _, want := range []string{
		"web-01", "10.0.0.11", "db-01", "10.0.0.12", "Linux", "Host",
		"Total: 2 asset(s)", "Name", "Address", "Platform", "Type",
	} {
		requireContains(t, "stdout", out, want)
	}
	requireNotContains(t, "stdout", out, "secret-password-value")
	requireNotContains(t, "stderr", h.errOut(), "secret-password-value")
	requireNotContains(t, "stderr", h.errOut(), "Authenticating to JumpServer")
	requireNotContains(t, "stderr", h.errOut(), "Ensuring JumpServer session")
	requireNotContains(t, "stdout", out, "level=")
	requireNotContains(t, "stderr", h.errOut(), "Error:")

	if h.loginCalls != 1 || h.loginServers[0].Name != "fake" {
		t.Errorf("login calls = %d servers=%+v, want one login to the default server", h.loginCalls, h.loginServers)
	}
	if len(h.session.listCalls) != 1 {
		t.Fatalf("list calls = %d, want 1", len(h.session.listCalls))
	}
	if got := h.session.listCalls[0]; got.keyword != "" || got.limit != 50 {
		t.Errorf("ListAssets(%q, %d), want (\"\", 50) defaults", got.keyword, got.limit)
	}
	if h.openCalls != 0 || h.terminal.closed {
		t.Error("ls opened a terminal")
	}

	// Read-only: neither contents nor mode may change.
	if got := h.readConfig(); got != before {
		t.Error("ls mutated the config file")
	}
	if got := h.configMode(); got != beforeMode || got != 0o600 {
		t.Errorf("config mode after ls = %o, want 0600 unchanged", got)
	}
	if h.keyring.calls() != 0 {
		t.Errorf("ls touched the keyring for a v1 config: %d calls", h.keyring.calls())
	}
}

func TestLSFlagsAndServerArg(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantKeyword string
		wantLimit   int
		wantServer  string
	}{
		{
			name: "limit", args: []string{"-n", "2"},
			wantKeyword: "", wantLimit: 2, wantServer: "fake",
		},
		{
			name: "search", args: []string{"-q", "web"},
			wantKeyword: "web", wantLimit: 50, wantServer: "fake",
		},
		{
			name: "long_flags", args: []string{"--search", "web", "--limit", "3"},
			wantKeyword: "web", wantLimit: 3, wantServer: "fake",
		},
		{
			name: "server_arg_with_at_and_flags_after", args: []string{"@fake", "-q", "web", "-n", "7"},
			wantKeyword: "web", wantLimit: 7, wantServer: "fake",
		},
		{
			name: "server_arg_plain", args: []string{"fake"},
			wantKeyword: "", wantLimit: 50, wantServer: "fake",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			args := append([]string{"ls", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 0)
			if h.out() != "No assets found.\n" {
				t.Errorf("empty listing stdout = %q, want %q", h.out(), "No assets found.\n")
			}
			if h.loginCalls != 1 || h.loginServers[0].Name != tc.wantServer {
				t.Errorf("login servers = %+v, want server %q", h.loginServers, tc.wantServer)
			}
			if len(h.session.listCalls) != 1 {
				t.Fatalf("list calls = %d, want 1", len(h.session.listCalls))
			}
			got := h.session.listCalls[0]
			if got.keyword != tc.wantKeyword || got.limit != tc.wantLimit {
				t.Errorf("ListAssets(%q, %d), want (%q, %d)", got.keyword, got.limit, tc.wantKeyword, tc.wantLimit)
			}
		})
	}
}

func TestLSEmptyOutput(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	code := h.run("ls", "--config", h.configPath)
	h.requireExit(code, 0)
	if got := h.out(); got != "No assets found.\n" {
		t.Errorf("empty ls stdout = %q, want %q", got, "No assets found.\n")
	}
	if h.loginCalls != 1 {
		t.Errorf("login calls = %d, want 1", h.loginCalls)
	}
}

func TestLSErrors(t *testing.T) {
	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("ls", "--config", h.configPath, "nosuch")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown server wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "available: fake")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if h.loginCalls != 0 {
			t.Error("unknown server triggered a login attempt")
		}
	})

	t.Run("unknown_flag", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("ls", "--config", h.configPath, "--nope")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("usage error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "unknown flag")
		if h.loginCalls != 0 {
			t.Error("unknown ls flag triggered a login attempt")
		}
	})

	t.Run("too_many_args", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("ls", "--config", h.configPath, "fake", "extra")
		h.requireExit(code, 2)
		requireContains(t, "stderr", h.errOut(), "at most one server")
		if h.loginCalls != 0 {
			t.Error("bad ls arguments triggered a login attempt")
		}
	})

	t.Run("list_assets_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.listErr = &jumpserver.AuthError{
			Op:         "API GET /api/v1/assets/assets/",
			StatusCode: 401,
			Message:    "API GET /api/v1/assets/assets/ unauthorized (HTTP 401): nope",
		}
		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("list failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "401")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "unauthorized")
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("missing config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if h.loginCalls != 0 {
			t.Error("missing config triggered a login attempt")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("ls created the missing config file")
		}
	})

	t.Run("malformed_config", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig("version: 1.0\nservers: [this is: not valid yaml\n")
		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("malformed config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		requireNotContains(t, "stderr", h.errOut(), "goroutine ")
		if h.loginCalls != 0 {
			t.Error("malformed config triggered a login attempt")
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
		code := h.run("ls", "--config", h.configPath)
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

func TestLSMFA(t *testing.T) {
	t.Run("prompts_and_uses_entered_code", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.assets = testAssets()
		h.requireMFA = true
		h.input = strings.NewReader("123456\n")

		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 0)
		if h.mfaCalls != 1 || h.mfaCodeSeen != "123456" {
			t.Errorf("MFA callback calls = %d code = %q, want one call with 123456", h.mfaCalls, h.mfaCodeSeen)
		}
		requireContains(t, "stderr", h.errOut(), "MFA verification code:")
		requireContains(t, "stdout", h.out(), "web-01")
		// The one-time code is only read from stdin; it is never echoed or
		// logged by the CLI.
		requireNotContains(t, "stdout", h.out(), "123456")
		requireNotContains(t, "stderr", h.errOut(), "123456")
	})

	t.Run("no_code_is_a_clean_runtime_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.requireMFA = true
		h.input = strings.NewReader("")

		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("MFA failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "mfa")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "code")
		requireNotContains(t, "stderr", h.errOut(), "secret-password-value")
		if len(h.session.listCalls) != 0 {
			t.Error("login never completed but assets were listed")
		}
	})

	t.Run("wrong_code_fails_cleanly", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.requireMFA = true
		h.input = strings.NewReader("000000\n")

		code := h.run("ls", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("rejected MFA wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "MFA failed")
		if h.mfaCodeSeen != "000000" {
			t.Errorf("MFA code seen = %q, want 000000", h.mfaCodeSeen)
		}
		if len(h.session.listCalls) != 0 {
			t.Error("rejected MFA still listed assets")
		}
	})
}

func TestLSLoginErrorDoesNotTouchStdout(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
	code := h.run("ls", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("login failure wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", h.errOut(), "bad credentials")
	if len(h.session.listCalls) != 0 {
		t.Error("login failure still listed assets")
	}
}
