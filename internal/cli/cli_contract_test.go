package cli

import "testing"

// TestRootHelpUsesAvailableCommands verifies that root help relies on Cobra's
// Available Commands block (including forward and serve) and no longer carries
// the stale hand-written Commands block.
func TestRootHelpUsesAvailableCommands(t *testing.T) {
	h := newHarness(t)
	code := h.run("--help")
	h.requireExit(code, 0)
	out := h.out()
	for _, want := range []string{
		"Target syntax:",
		"Examples:",
		"Available Commands:",
		"Forward local TCP ports through a reusable tunnel to asset services",
		"Run the internal asset-side helper used by jms tunnel",
		"Manage persistent, reused SSH tunnels to assets",
	} {
		requireContains(t, "root help", out, want)
	}
	requireContains(t, "root help", out, "forward")
	requireContains(t, "root help", out, "serve")
	requireNotContains(t, "root help", out, "  config add|list|remove|set-default|migrate   manage server configurations")
	requireNotContains(t, "root help", out, "\nCommands:\n")
	if h.errOut() != "" {
		t.Errorf("root help wrote to stderr: %q", h.errOut())
	}
	if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
		t.Error("root help touched config, keyring or the server")
	}
}

// TestCommandGroupHelpAndUnknownSubcommands checks the shared cache/tunnel/
// forward group contract: no arguments prints help with exit 0, while an
// unknown subcommand is a usage error (exit 2) instead of silently succeeding.
func TestCommandGroupHelpAndUnknownSubcommands(t *testing.T) {
	groups := []struct {
		name string
		sub  []string
	}{
		{name: "cache", sub: []string{"status", "clear"}},
		{name: "tunnel", sub: []string{"up", "status", "down"}},
		{name: "forward", sub: []string{"up", "status", "down"}},
	}
	for _, group := range groups {
		group := group
		t.Run(group.name+"_no_args_help", func(t *testing.T) {
			h := newHarness(t)
			code := h.run(group.name)
			h.requireExit(code, 0)
			out := h.out()
			requireContains(t, "group help", out, "Usage:")
			requireContains(t, "group help", out, "Available Commands:")
			for _, sub := range group.sub {
				requireContains(t, "group help", out, sub)
			}
			if h.errOut() != "" {
				t.Errorf("group help wrote to stderr: %q", h.errOut())
			}
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("group help touched config, keyring or the server")
			}
		})
		t.Run(group.name+"_unknown_subcommand", func(t *testing.T) {
			h := newHarness(t)
			code := h.run(group.name, "definitely-not-a-subcommand")
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("unknown subcommand wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "unknown "+group.name+" subcommand")
			requireContains(t, "stderr", h.errOut(), "definitely-not-a-subcommand")
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("unknown subcommand touched config, keyring or the server")
			}
		})
	}
}

// TestForwardDownUsageValidation covers all selector combinations that must
// fail before any config, owner or listener access.
func TestForwardDownUsageValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr []string
	}{
		{
			name:    "all_with_account",
			args:    []string{"forward", "down", "--all", "--account", "other"},
			wantErr: []string{"--all cannot be combined with --account"},
		},
		{
			name:    "all_with_protocol",
			args:    []string{"forward", "down", "--all", "--protocol", "ssh"},
			wantErr: []string{"--all cannot be combined with --protocol"},
		},
		{
			name:    "all_with_target",
			args:    []string{"forward", "down", "--all", "web-01@prod"},
			wantErr: []string{"accepts either a target or --all, not both"},
		},
		{
			name:    "all_with_local",
			args:    []string{"forward", "down", "--all", "--local", "127.0.0.1:8080"},
			wantErr: []string{"--local cannot be combined with --all"},
		},
		{
			name:    "local_without_target",
			args:    []string{"forward", "down", "--local", "127.0.0.1:8080"},
			wantErr: []string{"--local requires a target"},
		},
		{
			name:    "no_selector_without_target",
			args:    []string{"forward", "down"},
			wantErr: []string{"requires a target or --all"},
		},
		{
			name:    "account_without_target",
			args:    []string{"forward", "down", "--account", "other"},
			wantErr: []string{"--account requires a target"},
		},
		{
			name:    "protocol_without_target",
			args:    []string{"forward", "down", "--protocol", "ssh"},
			wantErr: []string{"--protocol requires a target"},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			code := h.run(tc.args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			for _, want := range tc.wantErr {
				requireContains(t, "stderr", h.errOut(), want)
			}
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("usage validation touched config, keyring or the server")
			}
		})
	}
}

// TestStatusAndTunnelSelectorTargetRequirement verifies that owner selectors
// require a target for status/down commands and cannot be combined with --all.
func TestStatusAndTunnelSelectorTargetRequirement(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "forward_status_account",
			args:    []string{"forward", "status", "--account", "other"},
			wantErr: "forward status: --account requires a target",
		},
		{
			name:    "forward_status_protocol",
			args:    []string{"forward", "status", "--protocol", "ssh"},
			wantErr: "forward status: --protocol requires a target",
		},
		{
			name:    "tunnel_status_account",
			args:    []string{"tunnel", "status", "--account", "other"},
			wantErr: "tunnel status: --account requires a target",
		},
		{
			name:    "tunnel_status_protocol",
			args:    []string{"tunnel", "status", "--protocol", "ssh"},
			wantErr: "tunnel status: --protocol requires a target",
		},
		{
			name:    "tunnel_down_all_account",
			args:    []string{"tunnel", "down", "--all", "--account", "other"},
			wantErr: "tunnel down: --all cannot be combined with --account",
		},
		{
			name:    "tunnel_down_all_protocol",
			args:    []string{"tunnel", "down", "--all", "--protocol", "ssh"},
			wantErr: "tunnel down: --all cannot be combined with --protocol",
		},
		{
			name:    "tunnel_down_account_without_target",
			args:    []string{"tunnel", "down", "--account", "other"},
			wantErr: "tunnel down: --account requires a target",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			code := h.run(tc.args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("selector validation touched config, keyring or the server")
			}
		})
	}
}

// TestForwardUpMaxConnectionsRange ensures the CLI rejects out-of-range values
// before touching config or starting an owner. Zero must not fall back to the
// runtime default.
func TestForwardUpMaxConnectionsRange(t *testing.T) {
	for _, value := range []string{"0", "4097", "-1"} {
		value := value
		t.Run("max_connections_"+value, func(t *testing.T) {
			h := newHarness(t)
			code := h.run("forward", "up", "--max-connections", value,
				"-L", "8080:127.0.0.1:80", "web-01@prod")
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "invalid --max-connections "+value)
			requireContains(t, "stderr", h.errOut(), "must be between 1 and 4096")
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("max-connections validation touched config, keyring or the server")
			}
		})
	}
}

// TestForwardHelpDescribesSelectors verifies the new three-mode down help and
// the platform-neutral local control endpoint wording.
func TestForwardHelpDescribesSelectors(t *testing.T) {
	t.Run("forward_down", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("forward", "down", "--help")
		h.requireExit(code, 0)
		out := h.out()
		for _, want := range []string{
			"--local ADDR:PORT",
			"TARGET",
			"--all",
			"remove one mapping; other mappings stay",
			"remove every mapping on that target's owner",
			"A bare TARGET",
			"without --local removes every mapping on that target's owner",
			"cannot be combined with --all",
			"the command fails and removes no mappings at all",
			"jms forward down web-01@prod",
			"Examples:",
		} {
			requireContains(t, "forward down help", out, want)
		}
		if h.errOut() != "" {
			t.Errorf("forward down help wrote to stderr: %q", h.errOut())
		}
	})
	t.Run("forward_status", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("forward", "status", "--help")
		h.requireExit(code, 0)
		out := h.out()
		requireContains(t, "forward status help", out, "owner-only local control endpoint")
		requireNotContains(t, "forward status help", out, "Unix-socket")
		requireContains(t, "forward status help", out, "requires a target")
		if h.errOut() != "" {
			t.Errorf("forward status help wrote to stderr: %q", h.errOut())
		}
	})
	t.Run("tunnel_help_requires_target", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("tunnel", "status", "--help")
		h.requireExit(code, 0)
		requireContains(t, "tunnel status help", h.out(), "requires a target")
		h2 := newHarness(t)
		code = h2.run("tunnel", "down", "--help")
		h2.requireExit(code, 0)
		requireContains(t, "tunnel down help", h2.out(), "cannot be combined with --account or --protocol")
		if h2.errOut() != "" {
			t.Errorf("tunnel down help wrote to stderr: %q", h2.errOut())
		}
	})
}

// TestSSHPipeHelpOmitsInheritedGlobalFlags verifies the custom ssh-pipe usage
// template no longer advertises the misleading inherited -l/--log-level flag.
func TestSSHPipeHelpOmitsInheritedGlobalFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "long", args: []string{"ssh-pipe", "--help"}},
		{name: "short", args: []string{"ssh-pipe", "-h"}},
		{name: "help_command", args: []string{"help", "ssh-pipe"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			code := h.run(tc.args...)
			h.requireExit(code, 0)
			out := h.out()
			requireContains(t, "ssh-pipe help", out, "Usage:")
			requireContains(t, "ssh-pipe help", out, "classic rsync")
			requireContains(t, "ssh-pipe help", out, "--log-level")
			requireNotContains(t, "ssh-pipe help", out, "Global Flags:")
			requireNotContains(t, "ssh-pipe help", out, "-l, --log-level string")
			if h.errOut() != "" {
				t.Errorf("ssh-pipe help wrote to stderr: %q", h.errOut())
			}
			if h.loginCalls != 0 || h.openCalls != 0 || h.keyring.calls() != 0 {
				t.Error("ssh-pipe help touched config, keyring or the server")
			}
		})
	}
}
