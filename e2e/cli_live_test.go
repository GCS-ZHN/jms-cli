package e2e

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Live-server acceptance tests. They are strictly env-driven:
//
//	JMS_TEST_HOST      required  JumpServer base URL or hostname
//	JMS_TEST_USERNAME  required  login username
//	JMS_TEST_PASSWORD  required  login password
//	JMS_TEST_OTP       optional  base32 TOTP secret (not a 6-digit code)
//	JMS_TEST_ASSET     required for exec/search tests; existing POSIX asset name
//
// Missing variables cause a SKIP with the missing names; values are never
// logged. Credentials come only from these variables, are written to a temp
// v1 config (or entered via PTY for config add), and the child CLI never sees
// JMS_TEST_* in its environment. Nothing here reads the user's installed CLI
// config/keychain.

type liveCreds struct {
	host     string
	username string
	password string
	otp      string
	asset    string
}

func (l liveCreds) secrets() []string {
	return []string{l.password, l.otp}
}

// liveTOTPSecrets returns the TOTP codes valid around now so the leak scan also
// covers one-time codes that may be submitted to the MFA challenge. Codes are
// only included when a base32 secret is configured.
func liveTOTPSecrets(l liveCreds) []string {
	if l.otp == "" {
		return nil
	}
	now := time.Now()
	var out []string
	for _, delta := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		if code, err := totpAt(l.otp, now.Add(delta)); err == nil {
			out = append(out, code)
		}
	}
	return out
}

// requireLive returns live credentials or skips with the missing variable
// names (never their values).
func requireLive(t *testing.T, needAsset bool) liveCreds {
	t.Helper()
	l := liveCreds{
		host:     os.Getenv("JMS_TEST_HOST"),
		username: os.Getenv("JMS_TEST_USERNAME"),
		password: os.Getenv("JMS_TEST_PASSWORD"),
		otp:      os.Getenv("JMS_TEST_OTP"),
		asset:    os.Getenv("JMS_TEST_ASSET"),
	}
	var missing []string
	if l.host == "" {
		missing = append(missing, "JMS_TEST_HOST")
	}
	if l.username == "" {
		missing = append(missing, "JMS_TEST_USERNAME")
	}
	if l.password == "" {
		missing = append(missing, "JMS_TEST_PASSWORD")
	}
	if len(missing) > 0 {
		t.Skipf("live JumpServer test skipped: missing %s (see e2e/README.md for the env contract)", strings.Join(missing, ", "))
	}
	if needAsset && l.asset == "" {
		t.Skip("live JumpServer test skipped: missing JMS_TEST_ASSET (an existing safe POSIX asset name is required for exec/search)")
	}
	return l
}

func (l liveCreds) writeTempConfig(t *testing.T, e *testEnv) {
	t.Helper()
	writeV1Config(t, e.configPath, "live", v1Server{
		alias:    "live",
		host:     l.host,
		username: l.username,
		password: l.password,
		otp:      l.otp,
	})
	e.secrets = append(e.secrets, l.secrets()...)
	e.secrets = append(e.secrets, liveTOTPSecrets(l)...)
}

func TestLiveLS(t *testing.T) {
	lv := requireLive(t, false)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	t.Run("default_server", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath)
		e.assertNoSecrets("live ls", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "live ls", res.combined())
		assertExit(t, res, 0, e.secrets)
		if strings.TrimSpace(res.stdout) == "" {
			t.Errorf("live ls produced no stdout")
		}
		if got := readFileString(t, e.configPath); got != before {
			t.Errorf("live ls mutated the temp config")
		}
		requireFileModeUnchanged(t, e.configPath, beforeMode, 0o600)
	})

	t.Run("server_arg", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath, "@live")
		e.assertNoSecrets("live ls @live", res.stdout, res.stderr)
		assertExit(t, res, 0, e.secrets)
	})

	if lv.asset != "" {
		t.Run("search_configured_asset", func(t *testing.T) {
			res := e.run("ls", "--config", e.configPath, "-q", lv.asset)
			e.assertNoSecrets("live ls -q", res.stdout, res.stderr)
			assertNoCredentialPatterns(t, "live ls -q", res.combined())
			assertExit(t, res, 0, e.secrets)
			if !strings.Contains(res.stdout, lv.asset) {
				t.Errorf("live ls -q %s did not list the configured asset; stdout:\n%s", lv.asset, res.stdout)
			}
		})
	} else {
		t.Log("JMS_TEST_ASSET not set: skipping live keyword-search assertion")
	}
}

func TestLiveMFAWithOTP(t *testing.T) {
	lv := requireLive(t, false)
	if lv.otp == "" {
		t.Skip("live MFA test skipped: JMS_TEST_OTP not set (base32 TOTP secret expected)")
	}
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	res := e.run("ls", "--config", e.configPath)
	e.assertNoSecrets("live MFA ls", res.stdout, res.stderr)
	assertNoCredentialPatterns(t, "live MFA ls", res.combined())
	assertExit(t, res, 0, e.secrets)
	if strings.TrimSpace(res.stdout) == "" {
		t.Errorf("live MFA ls produced no stdout")
	}
}

// TestLiveConfigAddInteractiveAES drives `jms config add` through a real PTY.
// It requires JMS_TEST_OTP because an MFA-protected account would otherwise
// prompt for a one-time code that the harness cannot invent; without it the
// test skips rather than hang or guess.
func TestLiveConfigAddInteractiveAES(t *testing.T) {
	lv := requireLive(t, false)
	if lv.otp == "" {
		t.Skip("live interactive config add skipped: JMS_TEST_OTP not set (needed to answer the OTP-secret prompt and satisfy MFA if the server requires it)")
	}
	e := newTestEnv(t)
	e.secrets = append(e.secrets, lv.secrets()...)
	e.secrets = append(e.secrets, liveTOTPSecrets(lv)...)
	requireBuilt(t)

	steps := configAddSteps(lv)
	res := runInteractiveCLI(t, e.dir, e.env, jmsBin,
		[]string{"config", "add", "live", "--config", e.configPath, "--credential-backend", "aes", "--set-default"},
		steps, e.secrets, 60*time.Second)
	e.assertNoSecrets("live config add", res.output)
	assertNoCredentialPatterns(t, "live config add", res.output)
	if res.exitCode != 0 {
		t.Fatalf("live config add exited %d; output (redacted):\n%s", res.exitCode, redact(res.output, e.secrets))
	}

	raw := readFileString(t, e.configPath)
	cfg := parseConfigText(t, raw)
	if versionMajor(cfg.Version) != "2" {
		t.Errorf("live config add version = %v, want 2.x", cfg.Version)
	}
	srv, ok := cfg.Servers["live"]
	if !ok {
		t.Fatalf("live config add did not save alias 'live'")
	}
	if srv.CredentialBackend != "aes" {
		t.Errorf("credential_backend = %q, want aes", srv.CredentialBackend)
	}
	if srv.Host != lv.host || srv.Username != lv.username {
		t.Errorf("saved host/username do not match the supplied values")
	}
	if srv.ID == "" {
		t.Errorf("saved server has no opaque id")
	}
	if cfg.Default != "live" {
		t.Errorf("default = %q, want live (--set-default)", cfg.Default)
	}
	if strings.Contains(raw, lv.password) || (lv.otp != "" && strings.Contains(raw, lv.otp)) {
		t.Errorf("live config add wrote a plaintext credential to config.yaml")
	}
	if !strings.HasPrefix(srv.Password, encPrefix) {
		t.Errorf("saved password is not enc:v1 encrypted")
	}
	if got, err := decryptV1(t, srv.Password, srv.Host, srv.Username); err != nil || got != lv.password {
		t.Errorf("saved password failed independent v1 decryption (err=%v, match=%v)", err, got == lv.password)
	}
	if lv.otp != "" {
		got, err := decryptV1(t, srv.OTPSecret, srv.Host, srv.Username)
		if err != nil || got != lv.otp {
			t.Errorf("saved OTP secret failed independent v1 decryption (err=%v, match=%v)", err, got == lv.otp)
		}
	}
	requireFileMode(t, e.configPath, 0o600)
	e.secrets = append(e.secrets, srv.Password, srv.OTPSecret)

	// Interactive config update in place: keep host/username, re-enter the
	// same credentials, and verify the AES entry is rewritten under a fresh id
	// and remains usable against the real server.
	previousID := srv.ID
	updateRes := runInteractiveCLI(t, e.dir, e.env, jmsBin,
		[]string{"config", "update", "live", "--config", e.configPath},
		configUpdateSteps(lv), e.secrets, 60*time.Second)
	e.assertNoSecrets("live config update", updateRes.output)
	assertNoCredentialPatterns(t, "live config update", updateRes.output)
	if updateRes.exitCode != 0 {
		t.Fatalf("live config update exited %d; output (redacted):\n%s",
			updateRes.exitCode, redact(updateRes.output, e.secrets))
	}
	updatedRaw := readFileString(t, e.configPath)
	updatedCfg := parseConfigText(t, updatedRaw)
	updatedSrv, ok := updatedCfg.Servers["live"]
	if !ok {
		t.Fatalf("live config update lost alias 'live'")
	}
	if updatedSrv.ID == "" || updatedSrv.ID == previousID {
		t.Errorf("live config update did not rotate the server id")
	}
	if updatedSrv.CredentialBackend != "aes" {
		t.Errorf("credential_backend after live update = %q, want aes preserved", updatedSrv.CredentialBackend)
	}
	if updatedSrv.Host != lv.host || updatedSrv.Username != lv.username {
		t.Errorf("updated host/username do not match the supplied values")
	}
	if updatedCfg.Default != "live" {
		t.Errorf("default after live update = %q, want live preserved", updatedCfg.Default)
	}
	if strings.Contains(updatedRaw, lv.password) || (lv.otp != "" && strings.Contains(updatedRaw, lv.otp)) {
		t.Errorf("live config update wrote a plaintext credential to config.yaml")
	}
	if !strings.HasPrefix(updatedSrv.Password, encPrefix) {
		t.Errorf("updated password is not enc:v1 encrypted")
	}
	if got, err := decryptV1(t, updatedSrv.Password, updatedSrv.Host, updatedSrv.Username); err != nil || got != lv.password {
		t.Errorf("updated password failed independent v1 decryption (err=%v, match=%v)", err, got == lv.password)
	}
	if lv.otp != "" {
		got, err := decryptV1(t, updatedSrv.OTPSecret, updatedSrv.Host, updatedSrv.Username)
		if err != nil || got != lv.otp {
			t.Errorf("updated OTP secret failed independent v1 decryption (err=%v, match=%v)", err, got == lv.otp)
		}
	}
	requireFileMode(t, e.configPath, 0o600)
	e.secrets = append(e.secrets, updatedSrv.Password, updatedSrv.OTPSecret)

	list := e.run("config", "list", "--config", e.configPath)
	assertExit(t, list, 0, e.secrets)
	e.assertNoSecrets("live config list", list.stdout, list.stderr)
	assertNoCredentialPatterns(t, "live config list", list.combined())
	if !strings.Contains(list.stdout, "live") || !strings.Contains(list.stdout, lv.host) || !strings.Contains(list.stdout, lv.username) {
		t.Errorf("live config list missing saved server metadata:\n%s", list.stdout)
	}
	if line := lineContaining(list.stdout, "live"); !strings.Contains(line, "*") {
		t.Errorf("live config list does not mark 'live' as default: %q", line)
	}

	// The saved config must be usable: metadata + AES decryption + real login.
	ls := e.run("ls", "--config", e.configPath)
	e.assertNoSecrets("live ls after add", ls.stdout, ls.stderr)
	assertNoCredentialPatterns(t, "live ls after add", ls.combined())
	assertExit(t, ls, 0, e.secrets)
}

// TestLiveExecSSH exercises the real login -> asset resolve -> connection
// token -> KoKo SSH -> remote exec path, including stdout/stderr separation,
// remote exit-code propagation and timeout cleanup. The target asset must be
// POSIX/Linux-like because the test runs `printf`, `exit` and `sleep` via sh.
func TestLiveExecSSH(t *testing.T) {
	lv := requireLive(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)

	var outputs []string
	record := func(label string, res result) {
		e.assertNoSecrets(label, res.stdout, res.stderr)
		assertNoCredentialPatterns(t, label, res.combined())
		outputs = append(outputs, res.stdout, res.stderr)
	}

	t.Run("stdout", func(t *testing.T) {
		marker := "LIVE-OUT-" + randomHex(4)
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@live", "printf '"+marker+"\\n'")
		record("live exec stdout", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != marker+"\n" {
			t.Errorf("live exec stdout = %q, want %q", res.stdout, marker+"\n")
		}
		if strings.Contains(res.stderr, marker) {
			t.Errorf("remote stdout leaked into stderr:\n%s", res.stderr)
		}
	})

	t.Run("stderr_separation", func(t *testing.T) {
		outMark := "LIVE-STDOUT-" + randomHex(4)
		errMark := "LIVE-STDERR-" + randomHex(4)
		cmd := "printf '" + outMark + "\\n'; printf '" + errMark + "\\n' >&2"
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@live", cmd)
		record("live exec stderr", res)
		assertExit(t, res, 0, e.secrets)
		if res.stdout != outMark+"\n" {
			t.Errorf("live exec stdout = %q, want only %q", res.stdout, outMark+"\n")
		}
		// Captured remote stdout must never appear in stderr. Remote stderr
		// itself is best-effort over KoKo (P0-L1): when it arrives it must be
		// on stderr only; when KoKo drops it, log the upstream limitation
		// instead of failing the CLI.
		if strings.Contains(res.stderr, errMark) {
			if strings.Contains(res.stdout, errMark) {
				t.Errorf("remote stderr leaked into stdout:\n%s", res.stdout)
			}
		} else {
			t.Logf("note: remote stderr marker %q was not delivered by KoKo on this run (known upstream best-effort stderr race, P0-L1)", errMark)
		}
		if strings.Contains(res.stderr, outMark) {
			t.Errorf("remote stdout leaked into stderr:\n%s", res.stderr)
		}
	})

	t.Run("remote_exit_code", func(t *testing.T) {
		outMark := "LIVE-BEFORE-" + randomHex(4)
		errMark := "LIVE-ERR-" + randomHex(4)
		cmd := "printf '" + outMark + "\\n'; printf '" + errMark + "\\n' >&2; exit 42"
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@live", cmd)
		record("live exec exit 42", res)
		assertExit(t, res, 42, e.secrets)
		if res.stdout != "" {
			t.Errorf("live non-zero remote exit wrote remote output to stdout: %q", res.stdout)
		}
		// Fast non-zero exit: KoKo can drop ALL remote output (stdout and
		// stderr) before the channel closes; the exit code is reliable.
		// Evidence: immediate `printf stdout; printf stderr >&2; exit 42`
		// lost stdout in 3/10 Python runs; output is best-effort here.
		// Therefore this subtest requires only: exit 42, empty stdout, no
		// generic Error line. Any output that does arrive must be on stderr
		// (never stdout); captured stdout/stderr delivery is logged, not
		// required. The delayed-exit subtest below covers output routing.
		gotStdout := strings.Contains(res.stderr, outMark)
		gotStderr := strings.Contains(res.stderr, errMark)
		t.Logf("immediate exit 42: captured remote stdout delivered=%v, remote stderr delivered=%v (both best-effort on fast non-zero exit, P0-L1)", gotStdout, gotStderr)
		if strings.Contains(res.stdout, outMark) || strings.Contains(res.stdout, errMark) {
			t.Errorf("live non-zero remote exit leaked remote output into stdout:\n%s", res.stdout)
		}
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("live non-zero remote exit added a generic Error line:\n%s", res.stderr)
		}
	})

	t.Run("remote_exit_code_delayed", func(t *testing.T) {
		outMark := "LIVE-DELAY-OUT-" + randomHex(4)
		errMark := "LIVE-DELAY-ERR-" + randomHex(4)
		// A short delay before exit lets KoKo flush captured stdout; the
		// Python reference restored stdout in 8/8 runs with a 0.3s sleep.
		// Remote stderr remains best-effort even with the delay.
		cmd := "printf '" + outMark + "\\n'; printf '" + errMark + "\\n' >&2; sleep 0.3; exit 42"
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@live", cmd)
		record("live exec exit 42 delayed", res)
		assertExit(t, res, 42, e.secrets)
		if res.stdout != "" {
			t.Errorf("delayed non-zero remote exit wrote remote output to stdout: %q", res.stdout)
		}
		if !strings.Contains(res.stderr, outMark) {
			t.Errorf("delayed non-zero exit stderr missing captured remote stdout marker %q (expected reliable with 0.3s delay):\n%s", outMark, res.stderr)
		}
		if got := strings.Count(res.stderr, outMark); got != 1 {
			t.Errorf("delayed non-zero exit: remote stdout marker appeared %d times on stderr, want exactly once (no mixing/duplication)", got)
		}
		if strings.Contains(res.stdout, outMark) || strings.Contains(res.stdout, errMark) {
			t.Errorf("delayed non-zero exit leaked remote output into stdout:\n%s", res.stdout)
		}
		if strings.Contains(res.stderr, errMark) {
			t.Logf("delayed exit 42: remote stderr delivered on stderr (best-effort, not required)")
		} else {
			t.Logf("note: remote stderr marker %q was not delivered by KoKo on this run (known upstream best-effort stderr race, P0-L1); stdout routing and exit code are still verified", errMark)
		}
		if strings.Contains(res.stderr, "Error:") {
			t.Errorf("delayed non-zero remote exit added a generic Error line:\n%s", res.stderr)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		start := time.Now()
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "-t", "1", lv.asset+"@live", "sleep 5")
		elapsed := time.Since(start)
		record("live exec timeout", res)
		assertExit(t, res, 1, e.secrets)
		if elapsed > 25*time.Second {
			t.Errorf("live timed-out command took %s to return; expected prompt cleanup after the 1s timeout", elapsed)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "timeout") && !strings.Contains(low, "timed out") && !strings.Contains(low, "deadline") {
			t.Errorf("live timeout error not explanatory: %q", res.stderr)
		}
	})

	t.Run("unknown_asset", func(t *testing.T) {
		res := e.run("exec", "--config", e.configPath, "-b", "ssh", "jms-e2e-missing-"+randomHex(6)+"@live", "echo hi")
		record("live exec unknown asset", res)
		assertExit(t, res, 1, e.secrets)
		if res.stdout != "" {
			t.Errorf("live unknown-asset error wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not found") && !strings.Contains(low, "no asset") && !strings.Contains(low, "asset") {
			t.Errorf("live unknown-asset error not explanatory: %q", res.stderr)
		}
	})

	// Final sweep over every captured stream.
	e.assertNoSecrets("live exec aggregate", outputs...)
}
