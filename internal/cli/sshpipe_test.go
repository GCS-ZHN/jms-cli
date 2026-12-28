package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	transportssh "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
)

func TestParseSSHPipeArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		defCfg  string
		want    sshPipeRequest
		wantErr string
	}{
		{
			name:   "classic_rsync",
			args:   []string{"-l", "web-01", "fake", "rsync", "--server", "--sender", "-logDtpre.iLsfx", "."},
			defCfg: "/default.yaml",
			want: sshPipeRequest{
				Asset: "web-01", Server: "fake",
				RemoteCommand: "rsync --server --sender -logDtpre.iLsfx .",
				ConfigPath:    "/default.yaml",
			},
		},
		{
			name: "classic_attached_l",
			args: []string{"-lweb-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi"},
		},
		{
			name: "classic_l_equals",
			args: []string{"-l=web-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi"},
		},
		{
			name: "classic_with_config_before_l",
			args: []string{"--config", "/c.yaml", "-l", "web-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", ConfigPath: "/c.yaml"},
		},
		{
			name:   "classic_config_equals_overrides_default_and_earlier",
			args:   []string{"--config", "/a.yaml", "--config=/b.yaml", "-l", "web-01", "fake", "echo", "hi"},
			defCfg: "/default.yaml",
			want:   sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", ConfigPath: "/b.yaml"},
		},
		{
			name: "classic_empty_config_uses_default",
			args: []string{"--config=", "-l", "web-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", ConfigPath: ""},
		},
		{
			name: "classic_dash_dash_ends_jms_options",
			args: []string{"-l", "web-01", "--", "fake", "echo", "-n"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo -n"},
		},
		{
			name: "classic_remote_tokens_keep_leading_dashes",
			args: []string{"-l", "web-01", "fake", "--server", "--sender", "-logDtpre.iLsfx", "--", "-e."},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "--server --sender -logDtpre.iLsfx -- -e."},
		},
		{
			name: "classic_server_keeps_at_literal",
			args: []string{"-l", "a@b", "srv", "echo", "hi"},
			want: sshPipeRequest{Asset: "a@b", Server: "srv", RemoteCommand: "echo hi"},
		},
		{
			name: "classic_log_level_option",
			args: []string{"--log-level", "debug", "-l", "web-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", logLevel: "debug", hasLogLevel: true},
		},
		{
			name: "classic_log_level_equals",
			args: []string{"--log-level=warning", "-l", "web-01", "fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", logLevel: "warning", hasLogLevel: true},
		},
		{
			name: "openrsync",
			args: []string{"web-01@fake", "rsync", "--server", "--sender", "-logDtpre.iLsfx", "."},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "rsync --server --sender -logDtpre.iLsfx ."},
		},
		{
			name: "openrsync_without_at_uses_default_server",
			args: []string{"web-01", "rsync", "--server", "--sender", "-logDtpre.iLsfx", "."},
			want: sshPipeRequest{Asset: "web-01", Server: "", RemoteCommand: "rsync --server --sender -logDtpre.iLsfx ."},
		},
		{
			name: "openrsync_ip_target_with_via_uses_default_server",
			args: []string{"--via", "tunnel", "192.168.31.78", "rsync", "--server", "."},
			want: sshPipeRequest{Asset: "192.168.31.78", Server: "", RemoteCommand: "rsync --server .", Via: "tunnel"},
		},
		{
			name: "openrsync_last_at_splits",
			args: []string{"a@b@fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "a@b", Server: "fake", RemoteCommand: "echo hi"},
		},
		{
			name: "openrsync_dash_dash_before_target",
			args: []string{"--", "web-01@fake", "echo", "-n"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo -n"},
		},
		{
			name: "openrsync_remote_options_are_verbatim",
			args: []string{"web-01@fake", "echo", "-n", "--", "-l", "x", "--config", "y", "--help"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo -n -- -l x --config y --help"},
		},
		{
			name: "openrsync_with_config_before_target",
			args: []string{"--config=/c.yaml", "web-01@fake", "echo", "hi"},
			want: sshPipeRequest{Asset: "web-01", Server: "fake", RemoteCommand: "echo hi", ConfigPath: "/c.yaml"},
		},
		{
			name: "help_long",
			args: []string{"--help"},
			want: sshPipeRequest{Help: true},
		},
		{
			name: "help_short",
			args: []string{"-h"},
			want: sshPipeRequest{Help: true},
		},
		{
			name: "help_after_config",
			args: []string{"--config", "/c.yaml", "--help"},
			want: sshPipeRequest{ConfigPath: "/c.yaml", Help: true},
		},
		// ---- malformed forms ----
		{
			name:    "no_args",
			args:    nil,
			wantErr: "expected '-l <asset> <server>",
		},
		{
			name:    "classic_missing_asset_value",
			args:    []string{"-l"},
			wantErr: "-l requires an asset name",
		},
		{
			name:    "classic_missing_server",
			args:    []string{"-l", "web-01"},
			wantErr: "missing <server> after -l <asset>",
		},
		{
			name:    "classic_dash_dash_without_server",
			args:    []string{"-l", "web-01", "--"},
			wantErr: "missing <server> after -l <asset>",
		},
		{
			name:    "classic_missing_command",
			args:    []string{"-l", "web-01", "fake"},
			wantErr: "no remote command in args",
		},
		{
			name:    "classic_empty_command_token",
			args:    []string{"-l", "web-01", "fake", ""},
			wantErr: "no remote command in args",
		},
		{
			name:    "classic_empty_asset",
			args:    []string{"-l", "", "fake", "echo", "hi"},
			wantErr: "-l requires a non-empty asset name",
		},
		{
			name:    "classic_empty_server",
			args:    []string{"-l", "web-01", "", "echo", "hi"},
			wantErr: "server alias after -l <asset> must not be empty",
		},
		{
			name:    "openrsync_empty_asset",
			args:    []string{"@fake", "echo", "hi"},
			wantErr: "expected '-l <asset> <server>",
		},
		{
			name:    "openrsync_empty_server",
			args:    []string{"web-01@", "echo", "hi"},
			wantErr: "expected '-l <asset> <server>",
		},
		{
			name:    "openrsync_only_at",
			args:    []string{"@", "echo", "hi"},
			wantErr: "expected '-l <asset> <server>",
		},
		{
			name:    "openrsync_empty_target",
			args:    []string{"", "echo", "hi"},
			wantErr: "got an empty target",
		},
		{
			name:    "openrsync_no_command",
			args:    []string{"web-01@fake"},
			wantErr: "no remote command in args",
		},
		{
			name:    "openrsync_empty_command_token",
			args:    []string{"web-01@fake", ""},
			wantErr: "no remote command in args",
		},
		{
			name:    "unknown_long_option_before_target",
			args:    []string{"--nope", "web-01@fake", "echo", "hi"},
			wantErr: "unknown option",
		},
		{
			name:    "unknown_short_option_before_target",
			args:    []string{"-x", "web-01@fake", "echo", "hi"},
			wantErr: "unknown option",
		},
		{
			name:    "unknown_option_after_l",
			args:    []string{"-l", "web-01", "--nope", "fake", "echo", "hi"},
			wantErr: "unknown option",
		},
		{
			name:    "config_missing_value",
			args:    []string{"--config"},
			wantErr: "--config requires a path argument",
		},
		{
			name:    "log_level_missing_value",
			args:    []string{"--log-level"},
			wantErr: "--log-level requires a value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSSHPipeArgs(tc.args, tc.defCfg)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("parseSSHPipeArgs(%q) = %+v, want error containing %q", tc.args, got, tc.wantErr)
				}
				requireContains(t, "parse error", err.Error(), tc.wantErr)
				var ue *UsageError
				if !errors.As(err, &ue) {
					t.Errorf("parse error is %T, want *UsageError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSSHPipeArgs(%q) unexpected error: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("parseSSHPipeArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestSplitLeadingRootFlags(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantRest  []string
		wantLevel string
		wantHasL  bool
		wantCfg   string
		wantHasC  bool
	}{
		{
			name:     "log_level_short",
			args:     []string{"-l", "debug", "ls", "-l", "warning"},
			wantRest: []string{"ls", "-l", "warning"}, wantLevel: "debug", wantHasL: true,
		},
		{
			name:     "log_level_attached",
			args:     []string{"-ldebug", "ssh-pipe", "-l", "asset", "server", "cmd"},
			wantRest: []string{"ssh-pipe", "-l", "asset", "server", "cmd"}, wantLevel: "debug", wantHasL: true,
		},
		{
			name:     "log_level_equals",
			args:     []string{"-l=error", "ls"},
			wantRest: []string{"ls"}, wantLevel: "error", wantHasL: true,
		},
		{
			name:     "long_log_level_and_config",
			args:     []string{"--log-level=warning", "--config=/c", "exec", "x"},
			wantRest: []string{"exec", "x"}, wantLevel: "warning", wantHasL: true, wantCfg: "/c", wantHasC: true,
		},
		{
			name:     "config_separate",
			args:     []string{"--config", "/c", "ssh-pipe", "-l", "a", "s", "cmd"},
			wantRest: []string{"ssh-pipe", "-l", "a", "s", "cmd"}, wantCfg: "/c", wantHasC: true,
		},
		{
			name:     "config_empty_value",
			args:     []string{"--config=", "ls"},
			wantRest: []string{"ls"}, wantCfg: "", wantHasC: true,
		},
		{
			name:     "flags_after_command_untouched",
			args:     []string{"ls", "-l", "debug", "--config", "/c"},
			wantRest: []string{"ls", "-l", "debug", "--config", "/c"},
		},
		{
			name:     "dash_dash_stops",
			args:     []string{"--", "-l", "debug", "ls"},
			wantRest: []string{"--", "-l", "debug", "ls"},
		},
		{
			name:     "unknown_flag_left_to_cobra",
			args:     []string{"--nope", "-l", "debug", "ls"},
			wantRest: []string{"--nope", "-l", "debug", "ls"},
		},
		{
			name:     "help_flag_left_to_cobra",
			args:     []string{"-h", "ls"},
			wantRest: []string{"-h", "ls"},
		},
		{
			name:     "missing_log_level_value",
			args:     []string{"-l"},
			wantRest: []string{"-l"},
		},
		{
			name:     "missing_config_value",
			args:     []string{"--config"},
			wantRest: []string{"--config"},
		},
		{
			name:      "only_flags",
			args:      []string{"-l", "debug"},
			wantLevel: "debug", wantHasL: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rest, presets := splitLeadingRootFlags(tc.args)
			if strings.Join(rest, "\x00") != strings.Join(tc.wantRest, "\x00") {
				t.Errorf("rest = %q, want %q", rest, tc.wantRest)
			}
			if presets.hasLogLevel != tc.wantHasL || (tc.wantHasL && presets.logLevel != tc.wantLevel) {
				t.Errorf("log level preset = (%q, %v), want (%q, %v)", presets.logLevel, presets.hasLogLevel, tc.wantLevel, tc.wantHasL)
			}
			if presets.hasConfigPath != tc.wantHasC || (tc.wantHasC && presets.configPath != tc.wantCfg) {
				t.Errorf("config preset = (%q, %v), want (%q, %v)", presets.configPath, presets.hasConfigPath, tc.wantCfg, tc.wantHasC)
			}
		})
	}
}

// protocolRelay returns a RelayBridge fake that writes protocol stdout bytes,
// remote stderr bytes and returns the given exit status.
func protocolRelay(stdoutBytes, stderrBytes string, code int) func(context.Context, *xssh.Client, string, io.Reader, io.Writer, io.Writer) (int, error) {
	return func(_ context.Context, _ *xssh.Client, _ string, _ io.Reader, stdout, stderr io.Writer) (int, error) {
		if stdoutBytes != "" {
			_, _ = io.WriteString(stdout, stdoutBytes)
		}
		if stderrBytes != "" {
			_, _ = io.WriteString(stderr, stderrBytes)
		}
		return code, nil
	}
}

// requireSSHPipeFatal asserts the single fatal-line error contract.
func requireSSHPipeFatal(t *testing.T, h *testHarness) {
	t.Helper()
	if h.out() != "" {
		t.Errorf("fatal path wrote to stdout: %q", h.out())
	}
	if !strings.HasPrefix(h.errOut(), "jms ssh-pipe: fatal: ") {
		t.Errorf("stderr does not begin with the single fatal line:\n%s", h.errOut())
	}
	requireNotContains(t, "stderr", h.errOut(), "Error:")
	requireNotContains(t, "stderr", h.errOut(), "panic:")
}

func TestSSHPipeClassicRuns(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.input = strings.NewReader("proto-in-bytes")
	var gotStdin []byte
	h.relayFn = func(_ context.Context, _ *xssh.Client, _ string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		gotStdin, _ = io.ReadAll(stdin)
		_, _ = io.WriteString(stdout, "PROTO-STDOUT")
		_, _ = io.WriteString(stderr, "remote-stderr\n")
		return 0, nil
	}

	code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake",
		"rsync", "--server", "--sender", "-logDtpre.iLsfx", ".")
	h.requireExit(code, 0)

	// stdout is protocol bytes only: no logs, help, summary or diagnostics.
	if h.out() != "PROTO-STDOUT" {
		t.Errorf("stdout = %q, want exactly the relayed protocol bytes", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "remote-stderr\n")
	requireNotContains(t, "stderr", h.errOut(), "PROTO-STDOUT")
	requireNotContains(t, "stderr", h.errOut(), "Error:")
	requireNotContains(t, "stderr", h.errOut(), "level=")
	if string(gotStdin) != "proto-in-bytes" {
		t.Errorf("relayed stdin = %q, want the original protocol input", gotStdin)
	}

	if h.loginCalls != 1 || h.loginServers[0].Name != "fake" {
		t.Errorf("login calls = %d servers=%+v, want one login to fake", h.loginCalls, h.loginServers)
	}
	// No MFA prompt callback: stdin belongs to the rsync protocol.
	if h.lastLoginOpts.MFA != nil {
		t.Error("ssh-pipe login was given an MFA prompt callback; stdin must stay untouched")
	}
	wantResolve := resolveCall{name: "web-01", protocol: "ssh"}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0] != wantResolve {
		t.Errorf("resolve calls = %+v, want %+v", h.session.resolveCalls, wantResolve)
	}
	if len(h.dialCalls) != 1 {
		t.Fatalf("dial calls = %d, want 1", len(h.dialCalls))
	}
	dial := h.dialCalls[0]
	if dial.session != h.session {
		t.Error("Dial did not receive the authenticated session")
	}
	if dial.asset.Name != "web-01" || dial.asset.Account != "@USER" || dial.asset.Protocol != "ssh" {
		t.Errorf("dialed asset = %+v, want resolved web-01", dial.asset)
	}
	if dial.opts != (transportssh.DialOptions{}) {
		t.Errorf("DialOptions = %+v, want zero value (protocol ssh, connect_method web_cli)", dial.opts)
	}
	if len(h.relayCalls) != 1 {
		t.Fatalf("relay calls = %d, want 1", len(h.relayCalls))
	}
	relay := h.relayCalls[0]
	if relay.client != h.sshConn.client {
		t.Error("RelayBridge did not receive conn.Client()")
	}
	wantCommand := "rsync --server --sender -logDtpre.iLsfx ."
	if relay.remoteCommand != wantCommand {
		t.Errorf("remote command = %q, want %q", relay.remoteCommand, wantCommand)
	}
	if relay.stdin == nil || relay.stdout == nil || relay.stderr == nil {
		t.Error("RelayBridge received a nil stream")
	}
	if !h.sshConn.closed || h.sshConn.closeCalls != 1 {
		t.Errorf("ssh connection closed = %v (calls=%d), want exactly one Close", h.sshConn.closed, h.sshConn.closeCalls)
	}
	if h.signalRegistrations != 0 || h.openCalls != 0 || len(h.directCalls) != 0 {
		t.Error("ssh-pipe used login/signal/sftp hooks that do not belong to it")
	}
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
}

func TestSSHPipeOpenrsyncRuns(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.relayFn = protocolRelay("OPENRSYNC-PROTO", "", 0)

	code := h.run("ssh-pipe", "--config", h.configPath,
		"web-01@fake", "echo", "-n", "--", "-l", "x", "--config", "y", "--help")
	h.requireExit(code, 0)

	if h.out() != "OPENRSYNC-PROTO" {
		t.Errorf("stdout = %q, want exactly the relayed protocol bytes", h.out())
	}
	if h.errOut() != "" {
		t.Errorf("successful silent ssh-pipe wrote to stderr: %q", h.errOut())
	}
	if len(h.relayCalls) != 1 {
		t.Fatalf("relay calls = %d, want 1", len(h.relayCalls))
	}
	wantCommand := "echo -n -- -l x --config y --help"
	if got := h.relayCalls[0].remoteCommand; got != wantCommand {
		t.Errorf("remote command = %q, want %q (all tokens after the target preserved verbatim)", got, wantCommand)
	}
	if len(h.dialCalls) != 1 || h.dialCalls[0].asset.Name != "web-01" {
		t.Errorf("dial calls = %+v, want one dial to web-01", h.dialCalls)
	}
	if h.loginServers[0].Name != "fake" {
		t.Errorf("server = %q, want fake", h.loginServers[0].Name)
	}
	if !h.sshConn.closed || h.sshConn.closeCalls != 1 {
		t.Errorf("ssh connection closed = %v (calls=%d), want exactly one Close", h.sshConn.closed, h.sshConn.closeCalls)
	}
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
}

func TestSSHPipeOpenrsyncHostUsesDefaultServerAlias(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig() // default alias is "fake"
	h.relayFn = protocolRelay("HOST-ONLY-PROTO", "", 0)

	// rsync's openrsync form passes just the remote host. Like login, a
	// target without "@server" must use the configured default alias.
	code := h.run("ssh-pipe", "--config", h.configPath, "web-01", "echo", "hi")
	h.requireExit(code, 0)

	if h.out() != "HOST-ONLY-PROTO" {
		t.Fatalf("stdout = %q", h.out())
	}
	if h.loginCalls != 1 || len(h.loginServers) != 1 || h.loginServers[0].Name != "fake" {
		t.Fatalf("login servers = %+v, want default fake", h.loginServers)
	}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0].name != "web-01" {
		t.Fatalf("resolve calls = %+v, want web-01", h.session.resolveCalls)
	}
	if len(h.dialCalls) != 1 || h.dialCalls[0].asset.Name != "web-01" {
		t.Fatalf("dial calls = %+v, want one dial to web-01", h.dialCalls)
	}
}

func TestSSHPipeRemoteExitStatus(t *testing.T) {
	cases := []struct {
		name         string
		stdoutBytes  string
		stderrBytes  string
		code         int
		wantStdout   string
		wantInStderr []string
	}{
		{
			name:        "exit_42_with_protocol_and_remote_stderr",
			stdoutBytes: "PROTO-DATA", stderrBytes: "remote-err\n", code: 42,
			wantStdout: "PROTO-DATA", wantInStderr: []string{"remote-err"},
		},
		{
			name:       "exit_7_silent",
			code:       7,
			wantStdout: "",
		},
		{
			name:        "exit_127_remote_not_found",
			stderrBytes: "sh: 1: /missing: not found\n", code: 127,
			wantStdout: "", wantInStderr: []string{"not found"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			h.relayFn = protocolRelay(tc.stdoutBytes, tc.stderrBytes, tc.code)

			code := h.run("ssh-pipe", "--config", h.configPath, "web-01@fake", "exit", "42")
			h.requireExit(code, tc.code)

			// Remote exit codes are propagated without a generic Error line and
			// without anything extra on stdout.
			if h.out() != tc.wantStdout {
				t.Errorf("stdout = %q, want %q", h.out(), tc.wantStdout)
			}
			if tc.code == 7 && h.errOut() != "" {
				t.Errorf("silent remote exit wrote to stderr: %q", h.errOut())
			}
			for _, want := range tc.wantInStderr {
				requireContains(t, "stderr", h.errOut(), want)
			}
			requireNotContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "stderr", h.errOut(), "fatal:")
			if !h.sshConn.closed || h.sshConn.closeCalls != 1 {
				t.Errorf("ssh connection closed = %v (calls=%d), want exactly one Close", h.sshConn.closed, h.sshConn.closeCalls)
			}
			if len(h.dialCalls) != 1 || len(h.relayCalls) != 1 {
				t.Errorf("dial/relay calls = %d/%d, want 1/1", len(h.dialCalls), len(h.relayCalls))
			}
		})
	}
}

func TestSSHPipeSetupErrors(t *testing.T) {
	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "nosuch", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "available: fake")
		if h.loginCalls != 0 || len(h.dialCalls) != 0 || len(h.relayCalls) != 0 {
			t.Error("unknown server contacted the server")
		}
		if h.sshConn.closed {
			t.Error("connection closed even though Dial was never called")
		}
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "config file not found")
		if h.loginCalls != 0 || len(h.dialCalls) != 0 {
			t.Error("missing config triggered a login or dial")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("ssh-pipe created the missing config file")
		}
	})

	t.Run("login_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "bad credentials")
		if h.lastLoginOpts.MFA != nil {
			t.Error("ssh-pipe login was given an MFA prompt callback")
		}
		if len(h.dialCalls) != 0 {
			t.Error("login failure still dialed")
		}
	})

	t.Run("mfa_required_fails_without_prompting", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.requireMFA = true
		h.input = strings.NewReader("SHOULD-BE-PROTOCOL-DATA\n")
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "mfa")
		requireNotContains(t, "stderr", h.errOut(), "MFA verification code")
		requireNotContains(t, "stderr", h.errOut(), "SHOULD-BE-PROTOCOL-DATA")
		if h.lastLoginOpts.MFA != nil {
			t.Error("ssh-pipe login was given an MFA prompt callback")
		}
		if h.mfaCodeSeen != "" {
			t.Errorf("MFA callback produced code %q; stdin must not be prompted", h.mfaCodeSeen)
		}
		if len(h.dialCalls) != 0 || len(h.relayCalls) != 0 {
			t.Error("MFA failure still dialed or relayed")
		}
	})

	t.Run("unknown_asset", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "ghost", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "ghost")
		if len(h.dialCalls) != 0 {
			t.Error("unknown asset still dialed")
		}
	})

	t.Run("resolve_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = errFake
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "injected fake failure")
		if len(h.dialCalls) != 0 {
			t.Error("resolve error still dialed")
		}
	})

	t.Run("dial_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.dialErr = errors.New("ssh handshake failed")
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "ssh handshake failed")
		requireContains(t, "stderr", h.errOut(), "connect to asset")
		if len(h.relayCalls) != 0 {
			t.Error("dial error still relayed")
		}
	})

	t.Run("dial_returns_nil_connection", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.dialFn = func(context.Context, jumpserver.Session, jumpserver.Asset, transportssh.DialOptions) (SSHConn, error) {
			return nil, nil
		}
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "dial returned no connection")
		if len(h.relayCalls) != 0 {
			t.Error("nil connection still relayed")
		}
	})

	t.Run("relay_error_closes_connection", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = func(context.Context, *xssh.Client, string, io.Reader, io.Writer, io.Writer) (int, error) {
			return 1, errors.New("bridge exploded")
		}
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "bridge exploded")
		if !h.sshConn.closed || h.sshConn.closeCalls != 1 {
			t.Errorf("ssh connection closed = %v (calls=%d), want one Close on bridge error", h.sshConn.closed, h.sshConn.closeCalls)
		}
		if len(h.relayCalls) != 1 || len(h.dialCalls) != 1 {
			t.Errorf("dial/relay calls = %d/%d, want 1/1", len(h.dialCalls), len(h.relayCalls))
		}
	})

	t.Run("relay_error_keeps_partial_protocol_bytes_only", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = func(_ context.Context, _ *xssh.Client, _ string, _ io.Reader, stdout, _ io.Writer) (int, error) {
			_, _ = io.WriteString(stdout, "PARTIAL-PROTO")
			return 1, errors.New("bridge broke")
		}
		code := h.run("ssh-pipe", "--config", h.configPath, "web-01@fake", "echo", "hi")
		h.requireExit(code, 1)
		// Relay already wrote protocol bytes to stdout; the CLI adds nothing.
		if h.out() != "PARTIAL-PROTO" {
			t.Errorf("stdout = %q, want only the bytes the bridge already relayed", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "jms ssh-pipe: fatal: ")
		requireContains(t, "stderr", h.errOut(), "bridge broke")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
		if !h.sshConn.closed {
			t.Error("ssh connection was not closed after a bridge error")
		}
	})

	t.Run("multiline_error_is_a_single_fatal_line", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.dialErr = errors.New("line one\nline two")
		code := h.run("ssh-pipe", "--config", h.configPath, "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 1)
		requireSSHPipeFatal(t, h)
		requireContains(t, "stderr", h.errOut(), "line one; line two")
		if got := strings.Count(h.errOut(), "\n"); got != 1 {
			t.Errorf("fatal stderr has %d lines, want exactly 1:\n%s", got, h.errOut())
		}
	})
}

func TestSSHPipeUsageErrors(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no_args", args: []string{}, wantErr: "expected '-l <asset> <server>"},
		{name: "classic_missing_server", args: []string{"-l", "web-01"}, wantErr: "missing <server> after -l <asset>"},
		{name: "classic_missing_command", args: []string{"-l", "web-01", "fake"}, wantErr: "no remote command in args"},
		{name: "classic_empty_asset", args: []string{"-l", "", "fake", "echo"}, wantErr: "non-empty asset name"},
		{name: "classic_empty_server", args: []string{"-l", "web-01", "", "echo"}, wantErr: "server alias after -l <asset> must not be empty"},
		{name: "classic_empty_command_token", args: []string{"-l", "web-01", "fake", ""}, wantErr: "no remote command in args"},
		{name: "openrsync_empty_asset", args: []string{"@fake", "echo"}, wantErr: "expected '-l <asset> <server>"},
		{name: "openrsync_empty_server", args: []string{"web@", "echo"}, wantErr: "expected '-l <asset> <server>"},
		{name: "openrsync_no_command", args: []string{"web@fake"}, wantErr: "no remote command in args"},
		{name: "openrsync_empty_command_token", args: []string{"web@fake", ""}, wantErr: "no remote command in args"},
		{name: "unknown_long_option", args: []string{"--nope", "web@fake", "echo"}, wantErr: "unknown option"},
		{name: "unknown_short_option", args: []string{"-x", "web@fake", "echo"}, wantErr: "unknown option"},
		{name: "missing_l_value", args: []string{"-l"}, wantErr: "-l requires an asset name"},
		{name: "missing_log_level_value", args: []string{"--log-level"}, wantErr: "--log-level requires a value"},
		{name: "invalid_log_level", args: []string{"--log-level", "verbose", "-l", "web-01", "fake", "echo"}, wantErr: "invalid log level"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			args := append([]string{"ssh-pipe", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || len(h.dialCalls) != 0 || len(h.relayCalls) != 0 {
				t.Errorf("usage error contacted the server: login=%d dial=%d relay=%d",
					h.loginCalls, len(h.dialCalls), len(h.relayCalls))
			}
			if h.sshConn.closed {
				t.Error("usage error closed an SSH connection that was never opened")
			}
		})
	}

	t.Run("config_missing_value", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "--config")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("usage error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "--config requires a path argument")
		if h.loginCalls != 0 || len(h.dialCalls) != 0 {
			t.Error("missing --config value contacted the server")
		}
	})
}

func TestSSHPipeHelp(t *testing.T) {
	t.Run("help_long", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "--help")
		h.requireExit(code, 0)
		out := h.out()
		for _, want := range []string{
			"classic rsync", "openrsync", "-l <asset>", "<asset>[@<server>]", "default",
			"stdout", "--config", "--log-level",
		} {
			requireContains(t, "ssh-pipe help", out, want)
		}
		if h.errOut() != "" {
			t.Errorf("ssh-pipe --help wrote to stderr: %q", h.errOut())
		}
		if h.loginCalls != 0 || len(h.dialCalls) != 0 || len(h.relayCalls) != 0 {
			t.Error("ssh-pipe --help contacted the server")
		}
	})

	t.Run("help_short", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "-h")
		h.requireExit(code, 0)
		requireContains(t, "ssh-pipe help", h.out(), "classic rsync")
		if h.loginCalls != 0 {
			t.Error("ssh-pipe -h contacted the server")
		}
	})

	t.Run("help_after_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "--config", "/some/where.yaml", "--help")
		h.requireExit(code, 0)
		requireContains(t, "ssh-pipe help", h.out(), "classic rsync")
		if h.loginCalls != 0 {
			t.Error("ssh-pipe --config --help contacted the server")
		}
	})

	t.Run("cobra_help_subcommand", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("help", "ssh-pipe")
		h.requireExit(code, 0)
		requireContains(t, "ssh-pipe help", h.out(), "classic rsync")
		if h.loginCalls != 0 {
			t.Error("jms help ssh-pipe contacted the server")
		}
	})

	t.Run("help_after_target_is_remote_command", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("ssh-pipe", "--config", h.configPath, "web-01@fake", "echo", "--help")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want relayed protocol bytes (not help text)", h.out())
		}
		if len(h.relayCalls) != 1 || h.relayCalls[0].remoteCommand != "echo --help" {
			t.Errorf("relay calls = %+v, want remote command %q", h.relayCalls, "echo --help")
		}
	})
}

func TestSSHPipeRootFlagsBeforeCommand(t *testing.T) {
	t.Run("global_short_log_level_before_ssh_pipe", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("-l", "debug", "ssh-pipe", "--config", h.configPath,
			"-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want exactly protocol bytes", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "level=DEBUG")
		requireContains(t, "stderr", h.errOut(), "ssh-pipe: resolving asset")
		requireNotContains(t, "stderr", h.errOut(), "PROTO")
		if len(h.relayCalls) != 1 || h.relayCalls[0].remoteCommand != "echo hi" {
			t.Errorf("relay calls = %+v, want one call with remote command %q", h.relayCalls, "echo hi")
		}
		// -l debug before ssh-pipe is the global log level, not the asset name.
		if len(h.dialCalls) != 1 || h.dialCalls[0].asset.Name != "web-01" {
			t.Errorf("dial calls = %+v, want one dial to web-01 (not asset \"debug\")", h.dialCalls)
		}
		if !h.sshConn.closed {
			t.Error("ssh connection was not closed")
		}
	})

	t.Run("global_long_log_level_error_silences_debug", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("--log-level", "error", "ssh-pipe", "--config", h.configPath,
			"-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want exactly protocol bytes", h.out())
		}
		if h.errOut() != "" {
			t.Errorf("-l error ssh-pipe wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("global_config_before_command", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("--config", h.configPath, "ssh-pipe", "-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want exactly protocol bytes", h.out())
		}
		if h.loginCalls != 1 || len(h.dialCalls) != 1 {
			t.Errorf("login/dial calls = %d/%d, want 1/1 using the config given before ssh-pipe",
				h.loginCalls, len(h.dialCalls))
		}
		if h.errOut() != "" {
			t.Errorf("successful ssh-pipe wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("global_attached_short_log_level", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("-ldebug", "ssh-pipe", "--config", h.configPath,
			"-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want exactly protocol bytes", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "level=DEBUG")
	})

	t.Run("invalid_global_log_level_is_usage_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("-l", "verbose", "ssh-pipe", "--config", h.configPath,
			"-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("invalid log level wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "invalid log level")
		if h.loginCalls != 0 || len(h.dialCalls) != 0 {
			t.Error("invalid log level contacted the server")
		}
	})

	t.Run("log_level_after_ssh_pipe", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.relayFn = protocolRelay("PROTO", "", 0)
		code := h.run("ssh-pipe", "--config", h.configPath, "--log-level", "debug",
			"-l", "web-01", "fake", "echo", "hi")
		h.requireExit(code, 0)
		if h.out() != "PROTO" {
			t.Errorf("stdout = %q, want exactly protocol bytes", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "level=DEBUG")
		if len(h.dialCalls) != 1 {
			t.Errorf("dial calls = %d, want 1", len(h.dialCalls))
		}
	})
}
