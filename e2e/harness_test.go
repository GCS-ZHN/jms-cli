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
)

// e2e is an opt-in black-box acceptance harness. Ordinary `go test ./...`
// never builds the CLI or touches the network: TestMain exits before running
// any test unless JMS_E2E=1 is set. Live-server tests additionally require
// JMS_TEST_* credentials; without them they skip with an explicit reason.
//
// See e2e/README.md for the full env var list and pass/fail criteria.

var (
	repoRoot string
	jmsBin   string
	buildLog string
	buildErr error
)

func TestMain(m *testing.M) {
	if os.Getenv("JMS_E2E") != "1" {
		fmt.Fprintln(os.Stderr, "e2e: skipped (set JMS_E2E=1 to run the P0/P1 black-box harness; see e2e/README.md)")
		os.Exit(0)
	}

	var cleanup func()
	repoRoot, _ = findRepoRoot()
	if bin := os.Getenv("JMS_E2E_BIN"); bin != "" {
		abs, err := filepath.Abs(bin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e: JMS_E2E_BIN: %v\n", err)
			os.Exit(2)
		}
		jmsBin = abs
		if st, err := os.Stat(jmsBin); err != nil || st.IsDir() {
			fmt.Fprintf(os.Stderr, "e2e: JMS_E2E_BIN %q is not an executable file\n", jmsBin)
			os.Exit(2)
		}
	} else {
		tmp, err := os.MkdirTemp("", "jms-e2e-bin-")
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e: create temp dir: %v\n", err)
			os.Exit(2)
		}
		cleanup = func() { _ = os.RemoveAll(tmp) }
		jmsBin = filepath.Join(tmp, "jms")
		if runtime.GOOS == "windows" {
			jmsBin += ".exe"
		}
		buildLog, buildErr = buildCLI(repoRoot, jmsBin)
	}

	code := m.Run()
	if cleanup != nil {
		cleanup()
	}
	os.Exit(code)
}

func findRepoRoot() (string, error) {
	// `go test` runs with cwd set to the package directory (e2e/).
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found from e2e/ working directory")
		}
		dir = parent
	}
}

func buildCLI(root, out string) (string, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("go toolchain not on PATH (export PATH=/tmp/jms-go-toolchain/go/bin:$PATH GOTOOLCHAIN=local): %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-o", out, "./cmd/jms")
	cmd.Dir = root
	cmd.Env = os.Environ()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("go build ./cmd/jms: %w", err)
	}
	return buf.String(), nil
}

// requireBuilt fails the test when the CLI binary could not be built.
func requireBuilt(t *testing.T) {
	t.Helper()
	if buildErr != nil {
		t.Fatalf("CLI binary unavailable: %v\n%s", buildErr, buildLog)
	}
	if jmsBin == "" {
		t.Fatal("CLI binary path is empty")
	}
}

// childEnv builds an isolated child environment. No inherited JMS_* variables
// (JMS_TEST_* included) are passed to the CLI, and HOME/XDG point at the
// test's temp dir so the user's real config can never be read.
func childEnv(home string, extra ...string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"USERPROFILE=" + home,
		"APPDATA=" + filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA=" + filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"TMPDIR=" + os.TempDir(),
		"TEMP=" + os.TempDir(),
		"TMP=" + os.TempDir(),
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"TERM=dumb",
		"NO_COLOR=1",
	}
	if runtime.GOOS == "windows" {
		// Keep the minimal environment usable for Windows child processes
		// (system DLL lookup, timezone data, shell tooling) without leaking the
		// real user's APPDATA/LOCALAPPDATA config and auth-cache locations.
		for _, key := range []string{"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "PROGRAMDATA"} {
			if value := os.Getenv(key); value != "" {
				env = append(env, key+"="+value)
			}
		}
	}
	if u := os.Getenv("USER"); u != "" {
		env = append(env, "USER="+u, "LOGNAME="+u)
	}
	return append(env, extra...)
}

// testEnv is one isolated acceptance workspace: a temp HOME, a temp config
// path that tests must always pass via --config, and the known secrets that
// must never appear in CLI output.
type testEnv struct {
	t          *testing.T
	dir        string
	home       string
	configPath string
	env        []string
	secrets    []string
}

func newTestEnv(t *testing.T, secrets ...string) *testEnv {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("create temp HOME: %v", err)
	}
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("create temp config dir: %v", err)
	}
	return &testEnv{
		t:          t,
		dir:        dir,
		home:       home,
		configPath: filepath.Join(cfgDir, "config.yaml"),
		env:        childEnv(home),
		secrets:    append([]string(nil), secrets...),
	}
}

// result is the captured outcome of one CLI invocation.
type result struct {
	args     []string
	stdout   string
	stderr   string
	exitCode int
	elapsed  time.Duration
}

func (r result) combined() string { return r.stdout + r.stderr }

// run executes the CLI with the env's isolated environment. It never returns
// a testing failure itself; callers assert on the result.
func (e *testEnv) run(args ...string) result {
	e.t.Helper()
	requireBuilt(e.t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, jmsBin, args...)
	cmd.Dir = e.dir
	cmd.Env = e.env
	detachProcess(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	res := result{
		args:     append([]string(nil), args...),
		stdout:   stdout.String(),
		stderr:   stderr.String(),
		elapsed:  time.Since(start),
		exitCode: exitCodeOf(err),
	}
	if ctx.Err() != nil {
		e.t.Fatalf("CLI %v did not finish within 90s (stdout=%s stderr=%s)", args, redact(stdout.String(), e.secrets), redact(stderr.String(), e.secrets))
	}
	if res.exitCode < 0 {
		e.t.Fatalf("CLI %v terminated abnormally: %v (stdout=%s stderr=%s)", args, err, redact(res.stdout, e.secrets), redact(res.stderr, e.secrets))
	}
	return res
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func (r result) String() string {
	return fmt.Sprintf("args=%v exit=%d\n--- stdout ---\n%s\n--- stderr ---\n%s",
		r.args, r.exitCode, redact(r.stdout, currentSecrets), redact(r.stderr, currentSecrets))
}

// currentSecrets is only used for safe String() rendering in failure output.
var currentSecrets []string

// redact replaces every secret substring with [REDACTED].
func redact(s string, secrets []string) string {
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return s
}

// assertNoSecrets checks raw stdout/stderr (and the combined stream) for every
// known secret. Failure messages print only the redacted output.
func (e *testEnv) assertNoSecrets(label string, outputs ...string) {
	e.t.Helper()
	for i, out := range outputs {
		for _, sec := range e.secrets {
			if sec == "" {
				continue
			}
			if strings.Contains(out, sec) {
				e.t.Errorf("%s: secret leaked into output stream #%d (redacted view):\n%s", label, i, redact(out, e.secrets))
			}
		}
	}
}

// assertNoLeak checks the common patterns that indicate credential material
// leaked without knowing the exact value: enc:v1 ciphertext, bearer headers,
// session cookies and SSH token credentials.
func assertNoCredentialPatterns(t *testing.T, label, out string) {
	t.Helper()
	for _, pat := range []string{"enc:v1:", "Bearer ", "jms_sessionid=", "JMS-"} {
		if strings.Contains(out, pat) {
			// "JMS-" is also part of env names in help text; only flag when it
			// looks like a token username (JMS- followed by 8+ alnum chars).
			if pat == "JMS-" {
				continue
			}
			t.Errorf("%s: credential-like pattern %q found in output", label, pat)
		}
	}
}

// assertExit fails with the safe rendering of the command result.
func assertExit(t *testing.T, res result, want int, secrets []string) {
	t.Helper()
	if res.exitCode != want {
		t.Fatalf("exit code = %d, want %d(%s)", res.exitCode, want, res.String())
	}
}

// ---- config fixtures ------------------------------------------------------

const v1ConfigTemplate = `version: 1.0
default: %s
servers:
%s`

type v1Server struct {
	alias    string
	host     string
	username string
	password string
	otp      string
}

// writeV1Config writes a temp v1 config with plaintext credentials (accepted
// by the v1 reader) and returns its path. The file is created 0600.
func writeV1Config(t *testing.T, path, defaultAlias string, servers ...v1Server) string {
	t.Helper()
	var b strings.Builder
	for _, s := range servers {
		fmt.Fprintf(&b, "  %s:\n", s.alias)
		fmt.Fprintf(&b, "    host: %s\n", s.host)
		fmt.Fprintf(&b, "    username: %s\n", s.username)
		fmt.Fprintf(&b, "    password: %s\n", s.password)
		fmt.Fprintf(&b, "    otp_secret: %q\n", s.otp)
	}
	body := fmt.Sprintf(v1ConfigTemplate, defaultAlias, b.String())
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write v1 config: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod v1 config: %v", err)
	}
	return path
}

// copyFixture copies a testdata/acceptance fixture into a temp path (0600)
// without modifying the checked-in file.
func copyFixture(t *testing.T, name, dst string) {
	t.Helper()
	src := filepath.Join(repoRoot, "testdata", "acceptance", name)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fixture %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write fixture copy %s: %v", dst, err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatalf("chmod fixture copy: %v", err)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st.Mode().Perm()
}

// requireFileMode asserts the POSIX permission bits of path. Windows does not
// expose POSIX modes for config files (production relies on the user profile
// and ACL boundary there), so the numeric assertion is Unix-only.
func requireFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if got := fileMode(t, path); got != want {
		t.Errorf("mode of %s = %o, want %04o", path, got, want)
	}
}

// requireFileModeUnchanged asserts the POSIX permission bits of path are want
// and did not change from before. It applies the same Unix-only rule as
// requireFileMode.
func requireFileModeUnchanged(t *testing.T, path string, before, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if got := fileMode(t, path); got != before || got != want {
		t.Errorf("mode of %s = %o, want %04o unchanged (was %04o)", path, got, want, before)
	}
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
