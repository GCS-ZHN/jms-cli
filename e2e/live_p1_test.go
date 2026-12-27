package e2e

import (
	"strings"
	"testing"
)

// P1 terminal/backend live acceptance. These tests use ONLY real resources:
// the authorized real JumpServer (via JMS_TEST_*), real PTYs for login, and the
// real CLI binary. Local fake tests are regression/protocol checks and are
// never acceptance evidence.
//
// TestMain gates the whole e2e package on JMS_E2E=1. The P1 live tests below
// additionally require JMS_TEST_HOST, JMS_TEST_USERNAME, JMS_TEST_PASSWORD,
// JMS_TEST_OTP (base32 TOTP secret) and JMS_TEST_ASSET; otherwise they skip
// before contacting the server. No live test is run by the verifier.
func requireLiveP1(t *testing.T, needAsset bool) liveCreds {
	t.Helper()
	lv := requireLive(t, needAsset)
	if lv.otp == "" {
		t.Skip("P1 live terminal/backend test skipped: missing JMS_TEST_OTP (P1 live tests require host, username, password, OTP secret and asset)")
	}
	return lv
}

// TestLiveExecWS exercises the real WebSocket backend through the CLI:
//
//	jms exec -b ws <asset>@live <POSIX command>
//
// WS terminal output is merged (there is no separate remote stderr channel),
// and the WS marker protocol may add shell echo. Therefore:
//   - the success case requires exit 0 and a unique marker in stdout;
//   - the immediate non-zero exit case requires exit code 42 and no generic
//     "Error:" line, but does NOT require captured output (KoKo may lose all
//     output on fast non-zero exit, P0-L1);
//   - stdout/stderr separation is NOT asserted for real WS exec (that belongs
//     to SSH and to the WS protocol test server, not real WS exec).
func TestLiveExecWS(t *testing.T) {
	lv := requireLiveP1(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	t.Run("stdout_marker", func(t *testing.T) {
		tail := randomHex(6)
		marker := "JMS-WS-OUT-" + tail
		// Split the marker construction so shell echo of the command cannot
		// contain the full contiguous marker. A short sleep before exit lets
		// KoKo flush output (fast-exit output is best-effort, P0-L1).
		cmd := "printf '\\nJMS-WS-%s-%s\\n' OUT " + tail + "; sleep 0.3"
		res := e.run("exec", "--config", e.configPath, "-b", "ws", lv.asset+"@live", cmd)
		e.assertNoSecrets("live ws exec stdout", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "live ws exec stdout", res.combined())
		assertExit(t, res, 0, e.secrets)
		if !strings.Contains(res.stdout, marker) {
			t.Errorf("live ws exec stdout missing unique stdout marker %q (WS output is merged; stdout=%q stderr=%q)",
				marker, res.stdout, redact(res.stderr, e.secrets))
		}
	})

	t.Run("remote_exit_42_immediate", func(t *testing.T) {
		tail := randomHex(6)
		marker := "JMS-WS-EXIT-" + tail
		// Use a subshell so the remote shell stays alive for the WS marker
		// protocol's appended `__rc` capture; a bare `exit 42` would close the
		// shell before the marker and the WS backend could not report 42.
		cmd := "printf '\\nJMS-WS-%s-%s\\n' EXIT " + tail + "; sh -c 'exit 42'"
		res := e.run("exec", "--config", e.configPath, "-b", "ws", lv.asset+"@live", cmd)
		e.assertNoSecrets("live ws exec exit 42", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "live ws exec exit 42", res.combined())
		assertExit(t, res, 42, e.secrets)
		// Immediate non-zero exit: do not require the marker (P0-L1 fast-exit
		// output loss). WS merges streams and the CLI routes captured output to
		// stderr on non-zero exit, but we do not assert stream routing for real
		// WS exec; delivery is only logged.
		delivered := strings.Contains(res.stdout, marker) || strings.Contains(res.stderr, marker)
		t.Logf("live ws immediate exit 42: marker delivered=%v (captured output is best-effort on fast non-zero exit)", delivered)
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("live ws non-zero remote exit added a generic Error line:\n%s", redact(res.stderr, e.secrets))
		}
	})

	// Reading credentials for WS exec must not rewrite the temp config.
	if got := readFileString(t, e.configPath); got != before {
		t.Errorf("live ws exec mutated the temp config")
	}
	if got := fileMode(t, e.configPath); got != 0o600 || got != beforeMode {
		t.Errorf("config mode after live ws exec = %o, want 0600 unchanged", got)
	}
}
