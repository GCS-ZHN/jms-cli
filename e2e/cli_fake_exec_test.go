package e2e

import (
	"strings"
	"testing"
	"time"
)

// TestFakeExecSSH is full-path local evidence: a temp v1 config points at the
// fake JumpServer, the CLI logs in with dual auth, lists/resolves the asset,
// creates a connection token, connects to the fake KoKo SSH endpoint on port
// 2222 and runs commands over an SSH exec channel. It proves CLI wiring and
// output/exit-code semantics; it is NOT evidence about a real JumpServer.
func TestFakeExecSSH(t *testing.T) {
	e, f := setupFakeExec(t, fakeOptions{})
	f.writeV1ConfigFor(t, e.configPath, "fake", "")

	var outputs []string
	record := func(label string, res result) {
		e.syncFakeSecrets(f)
		e.assertNoSecrets(label, res.stdout, res.stderr)
		assertNoCredentialPatterns(t, label, res.combined())
		outputs = append(outputs, res.stdout, res.stderr)
	}

	t.Run("stdout", func(t *testing.T) {
		beforeTokens := f.tokenRequestCount()
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake", "printf 'hello-from-fake\\n'")
		record("exec stdout", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != "hello-from-fake\n" {
			t.Errorf("stdout = %q, want %q (trimmed with trailing newline)", res.stdout, "hello-from-fake\n")
		}
		if strings.Contains(res.stderr, "hello-from-fake") {
			t.Errorf("remote stdout leaked into stderr:\n%s", res.stderr)
		}
		if got := f.tokenRequestCount(); got != beforeTokens+1 {
			t.Errorf("connection-token requests = %d, want %d (one per command)", got, beforeTokens+1)
		}
		tr := f.lastTokenRequest(t)
		want := tokenRequest{Asset: "11111111-1111-1111-1111-111111111111", Account: "@USER", Protocol: "ssh", ConnectMethod: "web_cli"}
		if tr != want {
			t.Errorf("token request = %+v, want %+v", tr, want)
		}
		cmds := f.kokoCommands()
		if len(cmds) == 0 || cmds[len(cmds)-1] != "printf 'hello-from-fake\\n'" {
			t.Errorf("remote command received by fake KoKo = %q, want the exact joined command", cmds)
		}
	})

	t.Run("stderr_separation", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake",
			"printf 'OUT-MARKER-1\\n'; printf 'ERR-MARKER-2\\n' >&2")
		record("exec stderr", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != "OUT-MARKER-1\n" {
			t.Errorf("stdout = %q, want only the remote stdout %q", res.stdout, "OUT-MARKER-1\n")
		}
		if !strings.Contains(res.stderr, "ERR-MARKER-2") {
			t.Errorf("stderr missing remote stderr marker:\n%s", res.stderr)
		}
		if strings.Contains(res.stdout, "ERR-MARKER-2") {
			t.Errorf("remote stderr leaked into stdout:\n%s", res.stdout)
		}
		if strings.Contains(res.stderr, "OUT-MARKER-1") {
			t.Errorf("remote stdout leaked into stderr:\n%s", res.stderr)
		}
	})

	t.Run("exit_42", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake",
			"printf 'OUT-BEFORE-42\\n'; printf 'ERR-BEFORE-42\\n' >&2; exit 42")
		record("exec exit 42", res)
		assertExit(t, res, 42, e.secrets)
		if res.stdout != "" {
			t.Errorf("non-zero remote exit wrote remote output to stdout: %q", res.stdout)
		}
		for _, want := range []string{"OUT-BEFORE-42", "ERR-BEFORE-42"} {
			if !strings.Contains(res.stderr, want) {
				t.Errorf("stderr missing captured remote output %q:\n%s", want, res.stderr)
			}
		}
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("non-zero remote exit added a generic Error line instead of just propagating the code:\n%s", res.stderr)
		}
	})

	t.Run("exit_7_silent", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake", "exit 7")
		record("exec exit 7", res)
		assertExit(t, res, 7, e.secrets)
		if res.stdout != "" {
			t.Errorf("silent non-zero remote exit wrote to stdout: %q", res.stdout)
		}
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("silent non-zero remote exit added a generic Error line:\n%s", res.stderr)
		}
	})

	t.Run("auto_backend", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "auto", "web-01@fake", "printf 'auto-ok\\n'")
		record("exec auto", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != "auto-ok\n" {
			t.Errorf("stdout = %q, want auto-ok", res.stdout)
		}
	})

	t.Run("default_backend", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "web-01@fake", "printf 'default-ok\\n'")
		record("exec default", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != "default-ok\n" {
			t.Errorf("stdout = %q, want default-ok", res.stdout)
		}
	})

	t.Run("dash_tokens_after_target_are_remote", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake", "printf", "'%s\\n'", "-n", "-b", "ws")
		record("exec dash args", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != "-n\n-b\nws\n" {
			t.Errorf("stdout = %q, want command tokens after target preserved including leading dashes", res.stdout)
		}
	})

	t.Run("account_override", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "--account", "root", "web-01@fake", "printf 'acct-ok\\n'")
		record("exec account override", res)
		assertExit(t, res, 0, e.secrets)
		if tr := f.lastTokenRequest(t); tr.Account != "root" {
			t.Errorf("token account = %q, want explicit override root", tr.Account)
		}
	})

	t.Run("ssh_preferred_over_rdp", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "db-01@fake", "printf 'db-ok\\n'")
		record("exec db-01", res)
		assertExit(t, res, 0, e.secrets)
		tr := f.lastTokenRequest(t)
		want := tokenRequest{Asset: "22222222-2222-2222-2222-222222222222", Account: "deploy", Protocol: "ssh", ConnectMethod: "web_cli"}
		if tr != want {
			t.Errorf("db-01 token request = %+v, want %+v (named alias selected, ssh preferred over rdp)", tr, want)
		}
	})

	t.Run("exact_asset_match", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web@fake", "printf 'exact-ok\\n'")
		record("exec exact match", res)
		assertExit(t, res, 0, e.secrets)
		if tr := f.lastTokenRequest(t); tr.Asset != "33333333-3333-3333-3333-333333333333" {
			t.Errorf("token asset = %q, want exact-match asset 'web' (3333...), not first search hit web-01", tr.Asset)
		}
	})

	t.Run("remote_command_not_found", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "web-01@fake", "/nonexistent-jms-e2e-binary-xyz")
		record("exec missing remote binary", res)
		assertExit(t, res, 127, e.secrets)
		if res.stdout != "" {
			t.Errorf("shell 'not found' exit wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not found") && !strings.Contains(low, "no such file") && !strings.Contains(low, "cannot") {
			t.Errorf("stderr missing shell error for missing binary:\n%s", res.stderr)
		}
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("remote 127 added a generic Error line:\n%s", res.stderr)
		}
	})

	t.Run("unknown_asset", func(t *testing.T) {
		beforeTokens := f.tokenRequestCount()
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "ghost@fake", "echo hi")
		record("exec unknown asset", res)
		assertExit(t, res, 1, e.secrets)
		if res.stdout != "" {
			t.Errorf("unknown asset wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not found") && !strings.Contains(low, "no asset") && !strings.Contains(low, "asset") {
			t.Errorf("unknown-asset error not explanatory: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("unknown asset crashed:\n%s", res.stderr)
		}
		if f.tokenRequestCount() != beforeTokens {
			t.Errorf("unknown asset still created a connection token")
		}
	})

	t.Run("ws_not_implemented", func(t *testing.T) {
		beforeTokens := f.tokenRequestCount()
		res := e.run("exec", "--config", e.configPath, "-b", "ws", "web-01@fake", "echo hi")
		record("exec ws", res)
		assertExit(t, res, 1, e.secrets)
		if res.stdout != "" {
			t.Errorf("-b ws wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not implemented") && !strings.Contains(low, "unsupported") && !strings.Contains(low, "websocket") && !strings.Contains(low, "ws") {
			t.Errorf("-b ws error does not explain that WebSocket is unavailable in P0: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("-b ws crashed:\n%s", res.stderr)
		}
		if f.tokenRequestCount() != beforeTokens {
			t.Errorf("-b ws created a connection token despite being unsupported in P0")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		start := time.Now()
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "-t", "1", "web-01@fake", "sleep 5")
		elapsed := time.Since(start)
		record("exec timeout", res)
		assertExit(t, res, 1, e.secrets)
		if elapsed > 15*time.Second {
			t.Errorf("timed-out command took %s to return; expected prompt cleanup after the 1s timeout", elapsed)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "timeout") && !strings.Contains(low, "timed out") && !strings.Contains(low, "deadline") {
			t.Errorf("timeout error not explanatory: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("timeout crashed:\n%s", res.stderr)
		}
	})

	t.Run("usage_errors", func(t *testing.T) {
		beforeTokens := f.tokenRequestCount()
		beforeAuth := f.authCallCount()
		cases := []struct {
			name string
			args []string
			want int
		}{
			{"exec_missing_target_and_command", []string{"exec", "--config", e.configPath}, 2},
			{"exec_missing_command", []string{"exec", "--config", e.configPath, "web-01@fake"}, 2},
			{"invalid_backend", []string{"exec", "--config", e.configPath, "-b", "bogus", "web-01@fake", "echo", "hi"}, 2},
			{"invalid_timeout", []string{"exec", "--config", e.configPath, "-t", "notanumber", "web-01@fake", "echo", "hi"}, 2},
			{"unknown_exec_flag", []string{"exec", "--config", e.configPath, "--nope", "web-01@fake", "echo", "hi"}, 2},
			{"unknown_command", []string{"frobnicate"}, 2},
			{"unknown_ls_flag", []string{"ls", "--nope"}, 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := e.run(tc.args...)
				record("usage "+tc.name, res)
				assertExit(t, res, tc.want, e.secrets)
				if res.stdout != "" {
					t.Errorf("usage error wrote to stdout: %q", res.stdout)
				}
				if strings.TrimSpace(res.stderr) == "" {
					t.Errorf("usage error produced no stderr output")
				}
				if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
					t.Errorf("usage error crashed:\n%s", res.stderr)
				}
			})
		}
		if f.tokenRequestCount() != beforeTokens || f.authCallCount() != beforeAuth {
			t.Errorf("usage errors unexpectedly contacted the JumpServer (auth %d->%d, tokens %d->%d)",
				beforeAuth, f.authCallCount(), beforeTokens, f.tokenRequestCount())
		}
	})

	t.Run("help", func(t *testing.T) {
		res := e.run("--help")
		assertExit(t, res, 0, e.secrets)
		for _, want := range []string{"config", "ls", "exec"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("--help output missing %q:\n%s", want, res.stdout)
			}
		}
	})

	// Final sweep: every byte the CLI emitted across all commands must be free
	// of every credential the fake ever saw or issued.
	e.syncFakeSecrets(f)
	for i, out := range outputs {
		e.assertNoSecrets("exec aggregate output", out)
		assertNoCredentialPatterns(t, "exec aggregate output", out)
		_ = i
	}
	f.assertClean(t)
}
