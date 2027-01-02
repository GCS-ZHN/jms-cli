package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
	"go.yaml.in/yaml/v3"
)

// This file contains the opt-in CLI-level REAL KEYCHAIN acceptance test.
//
// Safety design (see e2e/README.md and CHECKLIST C5 / P0-L2):
//   - Gate order: CI/CD marker -> JMS_TEST_* creds (and OTP) -> Linux session
//     bus -> unique-service keyring preflight. Nothing touches the real
//     keychain unless every earlier gate passed.
//   - The child CLI is run with the REAL HOME (never the harness's temp HOME):
//     temp HOME + real system keyring was the cause of a macOS "keychain cannot
//     be found" dialog. XDG_CONFIG_HOME etc. still point at a temp dir, and
//     every command passes an explicit temp --config, so the user's real
//     config is never read or written.
//   - Unique random alias + temp config; the Store generates a random opaque
//     32-hex server ID. Only that generated ID's exact `<id>:password` and
//     `<id>:otp` accounts are ever created/deleted; there is no DeleteAll,
//     service-wide enumeration, or production alias/host selector.
//   - Cleanup always runs in t.Cleanup via `config remove -y` on this alias /
//     temp config. If that CLI cleanup fails or reports a keyring-cleanup
//     warning, cleanup falls back to deleting ONLY the exact two accounts for
//     the generated ID captured from this test's temp config (validated as 32
//     lowercase hex), using go-keyring directly on service `jms-cli`.
//   - The test never calls `security` (no -w, no enumeration); verification
//     uses CLI calls (`config add`, `config update`, `config list`, `ls`,
//     `exec`, `config remove`).
//   - Do not run this test routinely; the lead/owner runs it once on a desktop
//     with transient JMS_TEST_* credentials. It skips cleanly without creds,
//     under CI, or when the unique-service preflight fails.

// realHomeChildEnv builds a child environment that preserves the real HOME so
// the OS keyring helper can reach the login keychain/bus, while XDG_* remain
// temp and every command still uses an explicit temp --config. No JMS_* env
// is forwarded. Only desktop/keyring session variables are passed through.
func realHomeChildEnv(realHome, tempHome string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + realHome,
		"XDG_CONFIG_HOME=" + filepath.Join(tempHome, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(tempHome, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(tempHome, ".cache"),
		"TMPDIR=" + os.TempDir(),
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"TERM=xterm",
		"NO_COLOR=1",
	}
	if u := os.Getenv("USER"); u != "" {
		env = append(env, "USER="+u, "LOGNAME="+u)
	}
	// Preserve only session/keyring plumbing needed to reach a real desktop
	// keyring. These are not JMS credentials; JMS_* is deliberately absent.
	for _, name := range []string{
		"DBUS_SESSION_BUS_ADDRESS",
		"XDG_RUNTIME_DIR",
		"XDG_CURRENT_DESKTOP",
		"XDG_SESSION_TYPE",
		"DISPLAY",
		"WAYLAND_DISPLAY",
		"GNOME_KEYRING_CONTROL",
	} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// newRealHomeKeyringEnv creates a testEnv whose child CLI keeps the real HOME
// (required for the real OS keyring) but uses a temp config path and temp XDG
// dirs. It never touches newTestEnv's temp HOME.
func newRealHomeKeyringEnv(t *testing.T, lv liveCreds) *testEnv {
	t.Helper()
	realHome, err := os.UserHomeDir()
	if err != nil || realHome == "" {
		t.Fatalf("real HOME unavailable; refusing to run the CLI keyring test without real HOME (temp HOME + real keyring can cause OS dialogs): %v", err)
	}
	dir := t.TempDir()
	tempHome := filepath.Join(dir, "temp-home")
	if err := os.MkdirAll(filepath.Join(tempHome, ".config"), 0o700); err != nil {
		t.Fatalf("create temp XDG dir: %v", err)
	}
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("create temp config dir: %v", err)
	}
	return &testEnv{
		t:          t,
		dir:        dir,
		home:       realHome, // informational: real HOME is preserved
		configPath: filepath.Join(cfgDir, "config.yaml"),
		env:        realHomeChildEnv(realHome, tempHome),
		secrets:    append(append([]string(nil), lv.secrets()...), liveTOTPSecrets(lv)...),
	}
}

// ciMarkerEnv returns the first CI/CD marker variable that is set. The CLI
// keyring test skips before any keychain access when one is present.
func ciMarkerEnv() (string, bool) {
	for _, name := range []string{
		"CI",
		"GITHUB_ACTIONS",
		"GITLAB_CI",
		"JENKINS_URL",
		"CIRCLECI",
		"BUILDKITE",
		"TF_BUILD",
		"CODEBUILD_BUILD_ID",
		"TRAVIS",
		"DRONE",
		"TEAMCITY_VERSION",
		"AZURE_PIPELINES",
	} {
		if os.Getenv(name) != "" {
			return name, true
		}
	}
	return "", false
}

// preflightRealKeyring performs an isolated preflight on a unique throwaway
// service (never "jms-cli") using go-keyring directly. It skips the test when
// the keyring is unavailable/unusable and cleans up only its exact probe
// account. It does not enumerate or batch-delete anything.
func preflightRealKeyring(t *testing.T, what string) {
	t.Helper()
	service := fmt.Sprintf("jms-cli-e2e-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	account := "preflight-" + randomHex(8)
	const value = "jms-e2e-keyring-preflight-not-a-real-secret"
	t.Cleanup(func() {
		if err := keyring.Delete(service, account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			t.Logf("preflight cleanup: exact-account delete on unique test service failed: %v", err)
		}
	})
	if err := keyring.Set(service, account, value); err != nil {
		t.Skipf("real OS keyring unavailable (preflight set failed on unique test service): %v; skipping %s", err, what)
	}
	if got, err := keyring.Get(service, account); err != nil || got != value {
		t.Skipf("real OS keyring unavailable (preflight get failed on unique test service: %v); skipping %s", err, what)
	}
	if err := keyring.Delete(service, account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		t.Skipf("real OS keyring unavailable for clean teardown (preflight delete failed): %v; skipping %s", err, what)
	}
	t.Logf("real OS keyring preflight succeeded on unique test service; proceeding with %s", what)
}

// runCLIForCleanup runs the CLI without t.Fatal/t.Helper so t.Cleanup can
// always run its fallback even if the CLI call fails or times out.
func runCLIForCleanup(e *testEnv, args ...string) (result, bool) {
	if jmsBin == "" {
		return result{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, jmsBin, args...)
	cmd.Dir = e.dir
	cmd.Env = e.env
	detachProcess(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return result{}, false
	}
	return result{
		args:     append([]string(nil), args...),
		stdout:   stdout.String(),
		stderr:   stderr.String(),
		exitCode: exitCodeOf(err),
	}, true
}

// isGeneratedServerID reports whether id has the shape produced by the config
// Store (16 random bytes, lowercase hex). Used to guard the exact-account
// cleanup fallback so it can only ever target an ID generated for this test.
func isGeneratedServerID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// keychainCleanupWarning reports whether CLI stderr mentions a keyring/keychain
// cleanup failure from `config remove`.
func keychainCleanupWarning(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(stderr, "Warning:") ||
		strings.Contains(low, "could not be deleted") ||
		strings.Contains(low, "keyring") && strings.Contains(low, "warn")
}

// deleteExactGeneratedAccounts is the last-resort cleanup fallback. It deletes
// ONLY `<id>:password` and `<id>:otp` for the validated 32-hex ID generated by
// this test's temp config, on the fixed `jms-cli` service the CLI used. No
// other accounts/services are touched; no enumeration or DeleteAll is used.
func deleteExactGeneratedAccounts(t *testing.T, id string) {
	t.Helper()
	if !isGeneratedServerID(id) {
		t.Logf("cleanup fallback skipped: generated server id shape is not safe for exact-account deletion")
		return
	}
	for _, field := range []string{"password", "otp"} {
		account := id + ":" + field
		if err := keyring.Delete("jms-cli", account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			t.Logf("cleanup fallback: exact-account delete failed for generated %s account: %v", field, err)
		}
	}
}

// TestLiveConfigAddInteractiveKeyring is the carefully isolated CLI-level real
// keychain test. It is skipped unless:
//   - the host is not CI/CD (checked before any keychain access),
//   - JMS_TEST_HOST/USERNAME/PASSWORD/OTP are set (and not in CI), and
//   - a unique-test-service keyring preflight succeeds.
//
// It preserves the REAL HOME (never temp HOME), uses a temp --config and a
// unique random alias, and cleans up via t.Cleanup with `config remove -y`.
// Do not run it automatically from routine verification; the lead/owner runs
// it once on a desktop with transient credentials.
func TestLiveConfigAddInteractiveKeyring(t *testing.T) {
	if name, ok := ciMarkerEnv(); ok {
		t.Skipf("CLI real keychain test skipped under CI/CD (%s is set); no keychain access attempted", name)
	}
	lv := requireLive(t, false)
	if lv.otp == "" {
		t.Skip("CLI real keychain test skipped: JMS_TEST_OTP not set (needed for the OTP-secret prompt and any MFA challenge)")
	}
	switch runtime.GOOS {
	case "darwin", "linux":
	default:
		t.Skipf("CLI real keychain test is only covered on macOS and Linux (GOOS=%s)", runtime.GOOS)
	}
	if runtime.GOOS == "linux" && os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("CLI real keychain test skipped: no D-Bus session bus (DBUS_SESSION_BUS_ADDRESS is unset); run on a desktop session")
	}
	requireBuilt(t)

	// Isolated preflight on a unique throwaway service; skips if unavailable.
	preflightRealKeyring(t, "CLI real keychain test")

	// Real HOME preserved; temp config + unique alias; no JMS_* forwarded.
	e := newRealHomeKeyringEnv(t, lv)
	alias := "e2e-kr-" + randomHex(6)

	// State shared with t.Cleanup. keyringCleanupDone is set only after the
	// explicit CLI remove succeeds without keyring-cleanup warnings.
	generatedID := ""
	keyringCleanupDone := false
	captureIDFromConfig := func() string {
		data, err := os.ReadFile(e.configPath)
		if err != nil {
			return ""
		}
		var cfg parsedConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return ""
		}
		return cfg.Servers[alias].ID
	}

	// Cleanup MUST run even on failure, via `config remove -y` on this alias +
	// temp config. Fallback deletes only the exact generated-ID accounts.
	t.Cleanup(func() {
		if keyringCleanupDone {
			return
		}
		rem, ok := runCLIForCleanup(e, "config", "remove", alias, "-y", "--config", e.configPath)
		clean := ok && rem.exitCode == 0 && !keychainCleanupWarning(rem.stderr)
		if clean {
			t.Logf("cleanup: `config remove -y` succeeded for the unique test alias")
			return
		}
		id := captureIDFromConfig()
		if id == "" {
			id = generatedID
		}
		if id != "" {
			t.Logf("cleanup: `config remove -y` did not complete cleanly (ok=%v exit=%d); attempting exact-account fallback for this test's generated server id only", ok, rem.exitCode)
			deleteExactGeneratedAccounts(t, id)
		} else {
			t.Logf("cleanup: `config remove -y` did not complete cleanly and no generated server id was available; manual check may be needed for unique alias %q on service jms-cli", alias)
		}
	})

	steps := configAddSteps(lv)
	res := runInteractiveCLI(t, e.dir, e.env, jmsBin,
		[]string{"config", "add", alias, "--config", e.configPath, "--credential-backend", "keyring", "--set-default"},
		steps, e.secrets, 120*time.Second)
	e.assertNoSecrets("live keyring add", res.output)
	assertNoCredentialPatterns(t, "live keyring add", res.output)
	if res.exitCode != 0 {
		t.Fatalf("live keyring config add exited %d; output (redacted):\n%s", res.exitCode, redact(res.output, e.secrets))
	}

	raw := readFileString(t, e.configPath)
	cfg := parseConfigText(t, raw)
	if versionMajor(cfg.Version) != "2" {
		t.Errorf("live keyring config version = %v, want 2.x", cfg.Version)
	}
	srv, ok := cfg.Servers[alias]
	if !ok {
		t.Fatalf("live keyring config add did not save the unique test alias")
	}
	generatedID = srv.ID
	if !isGeneratedServerID(generatedID) {
		t.Errorf("keyring-backed server id is not the expected generated 32-hex shape (len=%d)", len(generatedID))
	}
	if srv.CredentialBackend != "keyring" {
		t.Errorf("credential_backend = %q, want keyring", srv.CredentialBackend)
	}
	if srv.Host != lv.host || srv.Username != lv.username {
		t.Errorf("saved host/username do not match the supplied values")
	}
	if srv.Password != "" || srv.OTPSecret != "" {
		t.Errorf("keyring-backed temp config unexpectedly contains secret fields")
	}
	if strings.Contains(raw, lv.password) || strings.Contains(raw, lv.otp) || strings.Contains(raw, encPrefix) {
		t.Errorf("keyring-backed temp config contains plaintext/ciphertext credential material")
	}
	if cfg.Default != alias {
		t.Errorf("default = %q, want unique alias after --set-default", cfg.Default)
	}
	requireFileMode(t, e.configPath, 0o600)

	// Interactive config update in place: keep host/username, re-enter the
	// same credentials, and verify a fresh keyring id is committed and usable.
	previousID := generatedID
	updateRes := runInteractiveCLI(t, e.dir, e.env, jmsBin,
		[]string{"config", "update", alias, "--config", e.configPath},
		configUpdateSteps(lv), e.secrets, 120*time.Second)
	e.assertNoSecrets("live keyring update", updateRes.output)
	assertNoCredentialPatterns(t, "live keyring update", updateRes.output)
	if updateRes.exitCode != 0 {
		t.Fatalf("live keyring config update exited %d; output (redacted):\n%s",
			updateRes.exitCode, redact(updateRes.output, e.secrets))
	}
	if strings.Contains(updateRes.output, "Warning:") || keychainCleanupWarning(updateRes.output) {
		t.Errorf("live keyring config update reported a warning/keyring cleanup issue:\n%s",
			redact(updateRes.output, e.secrets))
	}
	updatedRaw := readFileString(t, e.configPath)
	updatedCfg := parseConfigText(t, updatedRaw)
	updatedSrv, ok := updatedCfg.Servers[alias]
	if !ok {
		t.Fatalf("live keyring config update lost the unique test alias")
	}
	generatedID = updatedSrv.ID
	if generatedID == "" || generatedID == previousID {
		t.Errorf("live keyring config update did not rotate the server id")
	}
	if !isGeneratedServerID(generatedID) {
		t.Errorf("updated keyring-backed server id is not the expected generated 32-hex shape (len=%d)", len(generatedID))
	}
	if updatedSrv.CredentialBackend != "keyring" {
		t.Errorf("credential_backend after update = %q, want keyring preserved", updatedSrv.CredentialBackend)
	}
	if updatedSrv.Host != lv.host || updatedSrv.Username != lv.username {
		t.Errorf("updated host/username do not match the supplied values")
	}
	if updatedSrv.Password != "" || updatedSrv.OTPSecret != "" {
		t.Errorf("keyring-backed temp config contains secret fields after update")
	}
	if strings.Contains(updatedRaw, lv.password) || strings.Contains(updatedRaw, lv.otp) || strings.Contains(updatedRaw, encPrefix) {
		t.Errorf("keyring-backed temp config contains plaintext/ciphertext credential material after update")
	}
	if updatedCfg.Default != alias {
		t.Errorf("default after keyring update = %q, want unique alias preserved", updatedCfg.Default)
	}
	requireFileMode(t, e.configPath, 0o600)

	// Verify via CLI calls using the keyring-backed temp config (real HOME).
	list := e.run("config", "list", "--config", e.configPath)
	assertExit(t, list, 0, e.secrets)
	e.assertNoSecrets("live keyring list", list.stdout, list.stderr)
	assertNoCredentialPatterns(t, "live keyring list", list.combined())
	if !strings.Contains(list.stdout, alias) || !strings.Contains(list.stdout, lv.host) || !strings.Contains(list.stdout, lv.username) {
		t.Errorf("live keyring config list missing saved metadata:\n%s", list.stdout)
	}

	ls := e.run("ls", "--config", e.configPath)
	e.assertNoSecrets("live keyring ls", ls.stdout, ls.stderr)
	assertNoCredentialPatterns(t, "live keyring ls", ls.combined())
	assertExit(t, ls, 0, e.secrets)
	if strings.TrimSpace(ls.stdout) == "" {
		t.Errorf("live keyring ls produced no stdout")
	}

	if lv.asset != "" {
		marker := "KEYRING-OK-" + randomHex(4)
		execRes := e.run("exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@"+alias, "printf '"+marker+"\\n'")
		e.assertNoSecrets("live keyring exec", execRes.stdout, execRes.stderr)
		assertNoCredentialPatterns(t, "live keyring exec", execRes.combined())
		assertExit(t, execRes, 0, e.secrets)
		if execRes.stdout != marker+"\n" {
			t.Errorf("live keyring exec stdout = %q, want %q", execRes.stdout, marker+"\n")
		}
	} else {
		t.Log("JMS_TEST_ASSET not set: skipping live keyring SSH exec sub-check (config list + ls still verify keyring resolution)")
	}

	// Explicit cleanup via CLI on the unique alias/temp config. The cleanup
	// registered above remains the fallback if anything fails before this.
	rem := e.run("config", "remove", alias, "-y", "--config", e.configPath)
	e.assertNoSecrets("live keyring remove", rem.stdout, rem.stderr)
	assertExit(t, rem, 0, e.secrets)
	if keychainCleanupWarning(rem.stderr) {
		t.Errorf("`config remove -y` reported a keyring cleanup warning; residual entries may remain (cleanup fallback will attempt exact-account deletion for the generated id):\n%s", rem.stderr)
	} else {
		keyringCleanupDone = true
	}

	// Verify via CLI only (no keychain enumeration): alias gone from list.
	cfgAfter := parseConfigFile(t, e.configPath)
	if _, still := cfgAfter.Servers[alias]; still {
		t.Errorf("unique test alias still present in temp config after cleanup remove")
	}
	listAfter := e.run("config", "list", "--config", e.configPath)
	assertExit(t, listAfter, 0, e.secrets)
	e.assertNoSecrets("live keyring list after remove", listAfter.stdout, listAfter.stderr)
	if strings.Contains(listAfter.stdout, alias) {
		t.Errorf("unique test alias still listed after cleanup remove:\n%s", listAfter.stdout)
	}
}
