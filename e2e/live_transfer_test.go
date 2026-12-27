package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P1 transfer live acceptance: REAL SFTP (direct and same-asset relay) and
// REAL local rsync through `jms ssh-pipe`, against the authorized real
// JumpServer from JMS_TEST_*. Local transfer/engine tests are regression only
// and never acceptance evidence; no fake transfer backend is used here.
//
// Safety:
//   - Remote test names are freshly generated `jms-p1-xfer-<kind>-<randomhex>`
//     relative paths in the asset HOME (no leading slash). The SFTP chroot
//     default "./" maps these to the same relative paths for md5/rm commands.
//   - t.Cleanup removes ONLY those exact generated paths through the real CLI
//     exec channel (`rm -f -- '<file>'` or `rm -rf -- '<dir>'`). No wildcards,
//     no directory scans, no pre-existing paths. A cleanup failure is reported
//     and never silently ignored.
//   - No keyring is used; temp HOME + explicit --config are used for the CLI,
//     and JMS_TEST_* is never forwarded to children.
//   - All tests require JMS_E2E=1 plus JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET
//     (requireLiveP1); otherwise they skip before any network activity.

const transferRemotePrefix = "jms-p1-xfer-"

// uniqueTransferRemoteName returns a unique, shell-safe, top-level name for
// one generated remote test artifact. It contains only lowercase letters,
// digits and '-' and never a slash, so cleanup can match it exactly.
func uniqueTransferRemoteName(kind string) string {
	return transferRemotePrefix + kind + "-" + randomHex(8)
}

// isSafeGeneratedRemoteName accepts only our generated top-level names. It is
// the hard guard before any remote cleanup command is constructed.
func isSafeGeneratedRemoteName(name string) bool {
	if !strings.HasPrefix(name, transferRemotePrefix) || len(name) > 120 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return !strings.HasSuffix(name, "-") && !strings.Contains(name, "..")
}

// shellSingleQuote quotes a validated remote path for a POSIX shell.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// cleanupGeneratedRemotePath removes exactly one generated remote path through
// the real CLI SSH exec channel. It never runs wildcard removal or scans.
func cleanupGeneratedRemotePath(t *testing.T, e *testEnv, lv liveCreds, rel string, recursive bool) {
	t.Helper()
	if !isSafeGeneratedRemoteName(rel) {
		t.Errorf("cleanup: refusing to remove non-generated remote path %q", rel)
		return
	}
	flag := "-f"
	if recursive {
		flag = "-rf"
	}
	cmd := "rm " + flag + " -- " + shellSingleQuote(rel)
	res, ok := runCLIForCleanup(e, "exec", "--config", e.configPath, "-b", "ssh", lv.asset+"@live", cmd)
	if !ok || res.exitCode != 0 {
		msg := fmt.Sprintf("cleanup of generated remote path %q failed (ok=%v exit=%d stderr=%s)",
			rel, ok, res.exitCode, redact(res.stderr, e.secrets))
		if t.Failed() {
			t.Logf("%s", msg)
		} else {
			t.Errorf("%s", msg)
		}
	}
}

// registerGeneratedRemoteCleanup validates rel now and schedules exact cleanup
// before t.TempDir removal (t.Cleanup is LIFO and the env's temp dir was
// created before this registration).
func registerGeneratedRemoteCleanup(t *testing.T, e *testEnv, lv liveCreds, rel string, recursive bool) {
	t.Helper()
	if !isSafeGeneratedRemoteName(rel) {
		t.Fatalf("internal error: unsafe generated remote path %q", rel)
	}
	t.Cleanup(func() { cleanupGeneratedRemotePath(t, e, lv, rel, recursive) })
}

func randomTestBytes(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate random test bytes: %v", err)
	}
	return buf
}

func writeLocalTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create local test dir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write local test file: %v", err)
	}
}

func readLocalTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read local test file: %v", err)
	}
	return data
}

// assertTransferOutputClean checks the known live secrets and credential-like
// patterns in captured CLI/rsync output (redacted in failure messages).
func assertTransferOutputClean(t *testing.T, e *testEnv, label string, outputs ...string) {
	t.Helper()
	e.assertNoSecrets(label, outputs...)
	assertNoCredentialPatterns(t, label, strings.Join(outputs, "\n"))
}

func assertTempConfigUnchanged(t *testing.T, e *testEnv, before string, beforeMode os.FileMode) {
	t.Helper()
	if got := readFileString(t, e.configPath); got != before {
		t.Errorf("live transfer command mutated the temp config")
	}
	if got := fileMode(t, e.configPath); got != 0o600 || got != beforeMode {
		t.Errorf("config mode after live transfer = %o, want 0600 unchanged", got)
	}
}

// TestLiveSFTPDirectRoundTrip uploads a real random local file through
// `jms sftp` (default md5 verification), downloads it to a different local
// path, and compares the bytes. Cleanup removes only the exact generated
// remote filename.
func TestLiveSFTPDirectRoundTrip(t *testing.T) {
	lv := requireLiveP1(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	remoteFile := uniqueTransferRemoteName("file")
	registerGeneratedRemoteCleanup(t, e, lv, remoteFile, false)

	localSrc := filepath.Join(t.TempDir(), "upload-"+randomHex(4)+".bin")
	payload := randomTestBytes(t, 8192)
	writeLocalTestFile(t, localSrc, payload)

	up := e.run("sftp", "--config", e.configPath, localSrc, lv.asset+"@live:"+remoteFile)
	assertTransferOutputClean(t, e, "sftp direct upload", up.stdout, up.stderr)
	assertExit(t, up, 0, e.secrets)

	localDst := filepath.Join(t.TempDir(), "download-"+randomHex(4)+".bin")
	down := e.run("sftp", "--config", e.configPath, lv.asset+"@live:"+remoteFile, localDst)
	assertTransferOutputClean(t, e, "sftp direct download", down.stdout, down.stderr)
	assertExit(t, down, 0, e.secrets)

	got := readLocalTestFile(t, localDst)
	if !bytes.Equal(got, payload) {
		t.Errorf("direct roundtrip mismatch: downloaded %d bytes, want %d bytes", len(got), len(payload))
	}
	assertTempConfigUnchanged(t, e, before, beforeMode)
}

// TestLiveSFTPRecursiveSkipHidden uploads a local tree with `-R --skip-hidden`
// and downloads the whole remote tree back WITHOUT --skip-hidden. Any hidden
// path that was uploaded would therefore appear in the downloaded tree; it
// must be absent, while the visible top-level and nested files must match.
// Cleanup removes only the exact generated remote directory.
func TestLiveSFTPRecursiveSkipHidden(t *testing.T) {
	lv := requireLiveP1(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	remoteDir := uniqueTransferRemoteName("dir")
	registerGeneratedRemoteCleanup(t, e, lv, remoteDir, true)

	tail := randomHex(6)
	localRoot := filepath.Join(t.TempDir(), "tree-"+tail)
	visibleTop := "visible-" + tail + ".txt"
	nestedVisible := "nested-" + tail + ".txt"
	hiddenTop := ".hidden-" + tail + ".txt"
	hiddenNested := ".hidden-nested-" + tail + ".txt"
	hiddenDirFile := "secret-" + tail + ".txt"

	writeLocalTestFile(t, filepath.Join(localRoot, visibleTop), []byte("visible-top-"+tail+"\n"))
	writeLocalTestFile(t, filepath.Join(localRoot, "sub", nestedVisible), []byte("nested-visible-"+tail+"\n"))
	writeLocalTestFile(t, filepath.Join(localRoot, hiddenTop), []byte("hidden-top-"+tail+"\n"))
	writeLocalTestFile(t, filepath.Join(localRoot, "sub", hiddenNested), []byte("hidden-nested-"+tail+"\n"))
	writeLocalTestFile(t, filepath.Join(localRoot, ".hiddendir", hiddenDirFile), []byte("hidden-dir-"+tail+"\n"))

	up := e.run("sftp", "--config", e.configPath, "-R", "--skip-hidden", localRoot, lv.asset+"@live:"+remoteDir)
	assertTransferOutputClean(t, e, "sftp recursive upload", up.stdout, up.stderr)
	assertExit(t, up, 0, e.secrets)

	// Download WITHOUT --skip-hidden: this reveals exactly what exists remotely.
	localOut := filepath.Join(t.TempDir(), "out-"+tail)
	down := e.run("sftp", "--config", e.configPath, "-R", lv.asset+"@live:"+remoteDir, localOut)
	assertTransferOutputClean(t, e, "sftp recursive download", down.stdout, down.stderr)
	assertExit(t, down, 0, e.secrets)

	if got := readLocalTestFile(t, filepath.Join(localOut, visibleTop)); string(got) != "visible-top-"+tail+"\n" {
		t.Errorf("visible top-level file content mismatch after roundtrip")
	}
	if got := readLocalTestFile(t, filepath.Join(localOut, "sub", nestedVisible)); string(got) != "nested-visible-"+tail+"\n" {
		t.Errorf("nested visible file content mismatch after roundtrip")
	}
	for _, rel := range []string{
		hiddenTop,
		filepath.Join("sub", hiddenNested),
		filepath.Join(".hiddendir", hiddenDirFile),
	} {
		if _, err := os.Stat(filepath.Join(localOut, rel)); !os.IsNotExist(err) {
			t.Errorf("hidden path %q was uploaded despite --skip-hidden (or download unexpectedly fetched it)", rel)
		}
	}
	assertTempConfigUnchanged(t, e, before, beforeMode)
}

// textSaysRelayUnsupported reports whether text says relay is not
// supported/implemented yet (used for both --help and a failed relay call).
func textSaysRelayUnsupported(text string) bool {
	low := strings.ToLower(text)
	relayMentioned := strings.Contains(low, "relay") || strings.Contains(low, "remote-to-remote") || strings.Contains(low, "remote to remote")
	unsupported := strings.Contains(low, "not supported") || strings.Contains(low, "unsupported") ||
		strings.Contains(low, "not implemented") || strings.Contains(low, "not yet")
	return relayMentioned && unsupported
}

// relayUnsupported reports whether a failed remote-to-remote sftp invocation
// cleanly says relay is not supported/implemented yet. Such a result is
// recorded as BLOCKED/skip (not a pass, not a fake); other failures are bugs.
func relayUnsupported(res result) bool {
	return res.exitCode != 0 && textSaysRelayUnsupported(res.combined())
}

// TestLiveSFTPRelay exercises same-asset remote-to-remote relay:
// local file -> sftp upload to remoteSrc -> relay remoteSrc -> remoteDst ->
// sftp download remoteDst -> compare bytes. Both generated remote files are
// cleaned up exactly. If the current CLI reports that relay is not yet
// supported, the test skips with that exact redacted error (BLOCKED, not a
// fake pass). Cross-server relay is NOT covered here: only one authorized
// server/asset is configured; see P1_CHECKLIST limitations.
func TestLiveSFTPRelay(t *testing.T) {
	lv := requireLiveP1(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	// The current CLI's `sftp --help` explicitly says remote-to-remote relay
	// is not implemented in this build. Detect that before uploading anything
	// and record BLOCKED/skip with the exact help text; if relay is wired
	// later, this check no longer triggers and the real relay runs.
	help := e.run("sftp", "--help")
	if textSaysRelayUnsupported(help.combined()) {
		t.Skipf("same-asset SFTP relay is not implemented in this CLI build (BLOCKED, not acceptance evidence): %s",
			redact(strings.TrimSpace(help.combined()), e.secrets))
	}

	remoteSrc := uniqueTransferRemoteName("relay-src")
	remoteDst := uniqueTransferRemoteName("relay-dst")
	registerGeneratedRemoteCleanup(t, e, lv, remoteSrc, false)
	registerGeneratedRemoteCleanup(t, e, lv, remoteDst, false)

	localSrc := filepath.Join(t.TempDir(), "relay-src-"+randomHex(4)+".bin")
	payload := randomTestBytes(t, 4096)
	writeLocalTestFile(t, localSrc, payload)

	up := e.run("sftp", "--config", e.configPath, localSrc, lv.asset+"@live:"+remoteSrc)
	assertTransferOutputClean(t, e, "sftp relay source upload", up.stdout, up.stderr)
	assertExit(t, up, 0, e.secrets)

	rel := e.run("sftp", "--config", e.configPath, lv.asset+"@live:"+remoteSrc, lv.asset+"@live:"+remoteDst)
	assertTransferOutputClean(t, e, "sftp same-asset relay", rel.stdout, rel.stderr)
	if rel.exitCode != 0 {
		if relayUnsupported(rel) {
			t.Skipf("same-asset SFTP relay is not supported by the current CLI (BLOCKED, not acceptance evidence): exit=%d stderr=%s",
				rel.exitCode, redact(rel.stderr, e.secrets))
		}
		t.Fatalf("same-asset SFTP relay failed: exit=%d stdout=%q stderr=%q",
			rel.exitCode, redact(rel.stdout, e.secrets), redact(rel.stderr, e.secrets))
	}

	localDst := filepath.Join(t.TempDir(), "relay-dst-"+randomHex(4)+".bin")
	down := e.run("sftp", "--config", e.configPath, lv.asset+"@live:"+remoteDst, localDst)
	assertTransferOutputClean(t, e, "sftp relay destination download", down.stdout, down.stderr)
	assertExit(t, down, 0, e.secrets)

	got := readLocalTestFile(t, localDst)
	if !bytes.Equal(got, payload) {
		t.Errorf("same-asset relay mismatch: downloaded %d bytes, want %d bytes", len(got), len(payload))
	}
	assertTempConfigUnchanged(t, e, before, beforeMode)
}

// localRsyncPath returns a usable local rsync (preferring the Homebrew 3.4.4
// documented for this environment) or skips the rsync upload test.
func localRsyncPath(t *testing.T) string {
	t.Helper()
	candidates := []string{"/opt/homebrew/bin/rsync"}
	if p, err := exec.LookPath("rsync"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return c
		}
	}
	t.Skip("rsync upload test skipped: no local rsync found (/opt/homebrew/bin/rsync or PATH)")
	return ""
}

// sshPipeUnavailableText reports whether output says the ssh-pipe command is
// not available/implemented yet (skip cleanly, BLOCKED) rather than a real
// transfer failure.
func sshPipeUnavailableText(s string) bool {
	low := strings.ToLower(s)
	if strings.Contains(low, "unknown command") && strings.Contains(low, "ssh-pipe") {
		return true
	}
	if strings.Contains(low, "ssh-pipe") && (strings.Contains(low, "not implemented") ||
		strings.Contains(low, "unsupported") || strings.Contains(low, "not available") ||
		strings.Contains(low, "not yet")) {
		return true
	}
	return false
}

// TestLiveSSHPipeRsyncUpload uploads a unique local directory with the local
// rsync via `-e "<jms> ssh-pipe --config <temp>"` to a unique remote directory,
// requires rsync exit 0, and verifies the uploaded files by downloading them
// back with `jms sftp` and comparing bytes. Cleanup removes only the exact
// generated remote directory. Skips cleanly if rsync is absent or ssh-pipe is
// unavailable/unsupported. rsync DOWNLOAD is deliberately not tested (known
// upstream half-close limitation, excluded from the migration gate).
func TestLiveSSHPipeRsyncUpload(t *testing.T) {
	lv := requireLiveP1(t, true)
	rsyncPath := localRsyncPath(t) // skips if rsync is absent
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	// Pre-check ssh-pipe availability without touching remote resources. If
	// the command is missing/unsupported, skip cleanly (BLOCKED, not fake).
	help := e.run("ssh-pipe", "--help")
	if help.exitCode != 0 && sshPipeUnavailableText(help.combined()) {
		t.Skipf("ssh-pipe is not available in the current CLI (BLOCKED, not acceptance evidence): exit=%d output=%s",
			help.exitCode, redact(help.combined(), e.secrets))
	}

	remoteDir := uniqueTransferRemoteName("rsync")
	registerGeneratedRemoteCleanup(t, e, lv, remoteDir, true)

	tail := randomHex(6)
	localRoot := filepath.Join(t.TempDir(), "rsync-tree-"+tail)
	topName := "rsync-file-" + tail + ".txt"
	nestedName := "rsync-nested-" + tail + ".txt"
	topData := []byte("rsync-top-content-" + tail + "\n")
	nestedData := []byte("rsync-nested-content-" + tail + "\n")
	writeLocalTestFile(t, filepath.Join(localRoot, topName), topData)
	writeLocalTestFile(t, filepath.Join(localRoot, "sub", nestedName), nestedData)

	sshPipeCmd := jmsBin + " ssh-pipe --config " + e.configPath
	if strings.ContainsAny(jmsBin, " \t\r\n") || strings.ContainsAny(e.configPath, " \t\r\n") {
		t.Skip("rsync upload test skipped: jms binary/config path contains whitespace, which cannot be safely represented in rsync -e without shell-specific quoting")
	}
	// Classic rsync (3.4.4) invokes the -e program as
	//   <pipe> -l <asset> <server> <remote command...>
	// for target asset@server:path; ssh-pipe's classic form handles that.
	rsyncArgs := []string{
		"-r",
		"-e", sshPipeCmd,
		localRoot + string(os.PathSeparator),
		lv.asset + "@live:" + remoteDir + "/",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rsyncPath, rsyncArgs...)
	cmd.Dir = e.dir
	cmd.Env = e.env
	var rsyncOut, rsyncErr bytes.Buffer
	cmd.Stdout = &rsyncOut
	cmd.Stderr = &rsyncErr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("rsync upload timed out after 120s (child killed); output (redacted):\nstdout:\n%s\nstderr:\n%s",
			redact(rsyncOut.String(), e.secrets), redact(rsyncErr.String(), e.secrets))
	}
	rsyncExit := exitCodeOf(runErr)
	assertTransferOutputClean(t, e, "rsync upload", rsyncOut.String(), rsyncErr.String())
	if rsyncExit != 0 {
		combined := rsyncOut.String() + "\n" + rsyncErr.String()
		if sshPipeUnavailableText(combined) {
			t.Skipf("ssh-pipe is unavailable/unsupported in the current CLI (BLOCKED, not acceptance evidence): rsync exit=%d output=%s",
				rsyncExit, redact(combined, e.secrets))
		}
		t.Fatalf("local rsync upload failed: exit=%d; rsync stdout (redacted):\n%s\nrsync stderr (redacted):\n%s",
			rsyncExit, redact(rsyncOut.String(), e.secrets), redact(rsyncErr.String(), e.secrets))
	}
	// rsync's stdout carries the transfer protocol/own messages; our binary
	// must not write CLI log lines there. (CLI diagnostics belong on stderr.)
	if out := rsyncOut.String(); strings.Contains(out, "level=INFO") || strings.Contains(out, "msg=") {
		t.Errorf("rsync stdout appears polluted by CLI logging/protocol output:\n%s", redact(out, e.secrets))
	}
	if errOut := rsyncErr.String(); strings.Contains(errOut, "Error:") {
		t.Errorf("rsync exited 0 but stderr contains a CLI fatal error line:\n%s", redact(errOut, e.secrets))
	}

	// Verify remote content via real SFTP downloads (not fake, not cat output).
	for rel, want := range map[string][]byte{
		topName:                          topData,
		filepath.Join("sub", nestedName): nestedData,
	} {
		localVerify := filepath.Join(t.TempDir(), "verify-"+randomHex(4)+".bin")
		remoteFile := remoteDir + "/" + filepath.ToSlash(rel)
		down := e.run("sftp", "--config", e.configPath, lv.asset+"@live:"+remoteFile, localVerify)
		assertTransferOutputClean(t, e, "rsync verify sftp download", down.stdout, down.stderr)
		assertExit(t, down, 0, e.secrets)
		got := readLocalTestFile(t, localVerify)
		if !bytes.Equal(got, want) {
			t.Errorf("rsync-uploaded file %q content mismatch: downloaded %d bytes, want %d bytes", rel, len(got), len(want))
		}
	}
	assertTempConfigUnchanged(t, e, before, beforeMode)
}
