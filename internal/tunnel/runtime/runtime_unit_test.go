//go:build linux || darwin

package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/helper"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

func TestTargetKeyDeterministicAndFieldSensitive(t *testing.T) {
	base := Target{
		Server:    ServerIdentity{ID: "srv", Name: "prod", BaseURL: "https://jump.example.com/"},
		AssetName: "web-01",
		AssetID:   "asset-1",
		Account:   "@USER",
		Protocol:  "ssh",
	}
	key := base.key()
	if len(key) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars", len(key))
	}
	if again := base.normalize().key(); again != key {
		t.Fatalf("key not stable across normalization: %s != %s", again, key)
	}
	// Trailing slash in the server URL must not change identity.
	slash := base
	slash.Server.BaseURL = "https://jump.example.com/"
	if slash.key() != key {
		t.Fatal("trailing slash changed target key")
	}
	variants := []func(*Target){
		func(t *Target) { t.Server.ID = "other" },
		func(t *Target) { t.Server.BaseURL = "https://other.example.com" },
		func(t *Target) { t.AssetName = "web-02" },
		func(t *Target) { t.AssetID = "asset-2" },
		func(t *Target) { t.Account = "root" },
		func(t *Target) { t.Protocol = "sftp" },
	}
	for i, mutate := range variants {
		other := base
		mutate(&other)
		if other.key() == key {
			t.Errorf("variant %d produced the same target key", i)
		}
	}
	// A display alias rename must not create a second owner for the same
	// server ID and base URL.
	renamed := base
	renamed.Server.Name = "renamed"
	if renamed.key() != key {
		t.Fatal("alias rename changed the target key despite a stable server ID")
	}
	// With no stable ID or base URL, the name is the only identity anchor.
	nameOnly := Target{Server: ServerIdentity{Name: "prod"}, AssetName: "web-01", AssetID: "asset-1", Account: "@USER", Protocol: "ssh"}
	otherName := nameOnly
	otherName.Server.Name = "staging"
	if nameOnly.key() == otherName.key() {
		t.Fatal("name-only server identities collided")
	}
}

func TestSocketPathStaysWithinPlatformLimit(t *testing.T) {
	dir := shortRuntimeDir(t)
	key := strings.Repeat("ab", 32)
	sock, lock, err := socketPathFor(dir, key)
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	if len(sock) > maxSocketPathLength() {
		t.Fatalf("socket path %d bytes exceeds limit %d", len(sock), maxSocketPathLength())
	}
	if filepath.Base(sock) != "t-"+key[:24]+".sock" {
		t.Errorf("unexpected socket name %q", filepath.Base(sock))
	}
	if filepath.Base(lock) != "t-"+key[:24]+".lock" {
		t.Errorf("unexpected lock name %q", filepath.Base(lock))
	}
	// An over-long runtime directory must be rejected, not truncated.
	longDir := "/" + strings.Repeat("x", 100)
	if _, _, err := socketPathFor(longDir, key); err == nil {
		t.Fatal("expected an error for an over-long socket path")
	}
}

func TestRuntimeDirValidation(t *testing.T) {
	// Valid private directory.
	good := shortRuntimeDir(t)
	got, err := runtimeDirPath(good, false)
	if err != nil || got != filepath.Clean(good) {
		t.Fatalf("runtimeDirPath(%q) = %q, %v", good, got, err)
	}
	// Missing directory is not created when create=false.
	missing := filepath.Join(good, "missing")
	if _, err := runtimeDirPath(missing, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing dir error = %v, want os.ErrNotExist", err)
	}
	if _, err := runtimeDirPath(missing, true); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	if info, err := os.Stat(missing); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("created dir mode = %v, err = %v", info.Mode().Perm(), err)
	}

	// Group-accessible directory must be rejected.
	loose := filepath.Join(good, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeDirPath(loose, false); err == nil {
		t.Fatal("expected group-accessible runtime dir to be rejected")
	}

	// A symlink as the runtime directory must be rejected.
	realDir := filepath.Join(good, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(good, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeDirPath(link, false); err == nil {
		t.Fatal("expected symlink runtime dir to be rejected")
	}

	// A relative override is rejected.
	if _, err := runtimeDirPath("relative/dir", false); err == nil {
		t.Fatal("expected relative runtime dir to be rejected")
	}
}

func TestTargetLockContentionAndRelease(t *testing.T) {
	dir := shortRuntimeDir(t)
	path := filepath.Join(dir, "t-lock.lock")
	first, err := acquireTargetLock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := acquireTargetLock(path); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("second acquire error = %v, want ErrOwnerExists", err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stat lock: %v", err)
	} else if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("lock permissions = %04o, want owner-only", info.Mode().Perm())
	}
	if err := first.Close(); err != nil {
		t.Fatalf("release: %v", err)
	}
	second, err := acquireTargetLock(path)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	_ = second.Close()
	// The lock file must not be removed.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file removed: %v", err)
	}
}

func TestTargetLockRejectsSymlink(t *testing.T) {
	dir := shortRuntimeDir(t)
	target := filepath.Join(dir, "outside")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "t-symlink.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireTargetLock(link); err == nil {
		t.Fatal("expected symlink lock path to be rejected")
	}
}

func TestPrepareAndRemoveOwnedSocket(t *testing.T) {
	dir := shortRuntimeDir(t)
	// Regular file is never removed.
	regular := filepath.Join(dir, "t-regular.sock")
	if err := os.WriteFile(regular, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareStaleSocket(regular); err == nil {
		t.Fatal("expected refusal to remove a regular file")
	}
	if _, err := os.Stat(regular); err != nil {
		t.Fatalf("regular file was removed: %v", err)
	}
	// A symlink is never removed.
	link := filepath.Join(dir, "t-link.sock")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	if err := prepareStaleSocket(link); err == nil {
		t.Fatal("expected refusal to remove a symlink")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink was removed: %v", err)
	}

	// An owned socket is removed as stale.
	sock := filepath.Join(dir, "t-stale.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if err := prepareStaleSocket(sock); err != nil {
		t.Fatalf("prepareStaleSocket: %v", err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale socket still present: %v", err)
	}

	// removeOwnedSocket removes only the socket with the recorded identity.
	sock2 := filepath.Join(dir, "t-owned.sock")
	l2, err := net.Listen("unix", sock2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock2, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := ownedSocketInfo(sock2)
	if err != nil {
		t.Fatal(err)
	}
	id, err := identityOf(info)
	if err != nil {
		t.Fatal(err)
	}
	_ = l2.Close()
	// Recorded identity no longer matches after removal/replacement.
	if err := os.WriteFile(sock2, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnedSocket(sock2, id); err == nil {
		t.Fatal("expected replacement file not to be removed")
	}
	if _, err := os.Stat(sock2); err != nil {
		t.Fatalf("replacement file removed: %v", err)
	}
}

func TestFrameCodecRoundTripAndBounds(t *testing.T) {
	var buf bytes.Buffer
	payload := bytes.Repeat([]byte{0xab}, streamChunkSize)
	if err := writeFrame(&buf, frameStdout, payload); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	if err := writeJSONFrame(&buf, frameExit, exitMsg{Status: ExitStatus{Code: 3, Signal: 15}}); err != nil {
		t.Fatalf("writeJSONFrame: %v", err)
	}
	if err := writeFrame(&buf, frameCancel, nil); err != nil {
		t.Fatalf("writeFrame empty: %v", err)
	}
	got, err := readFrame(&buf)
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if got.typ != frameStdout || !bytes.Equal(got.payload, payload) {
		t.Fatal("stdout frame round trip mismatch")
	}
	f, err := readFrame(&buf)
	if err != nil {
		t.Fatalf("readFrame json: %v", err)
	}
	var msg exitMsg
	if err := decodeJSONFrame(f, &msg); err != nil || msg.Status.Code != 3 || msg.Status.Signal != 15 {
		t.Fatalf("exit frame = %+v, %v", msg, err)
	}
	f, err = readFrame(&buf)
	if err != nil || f.typ != frameCancel || len(f.payload) != 0 {
		t.Fatalf("cancel frame = %+v, %v", f, err)
	}

	// Oversized outbound payload is rejected.
	if err := writeFrame(io.Discard, frameStdout, make([]byte, maxFramePayload+1)); !errors.Is(err, ErrProtocol) {
		t.Fatalf("oversized write error = %v, want ErrProtocol", err)
	}
	// Oversized declared inbound length is rejected before allocation.
	for _, length := range []uint32{0, uint32(maxFramePayload + 2), 0xffffffff} {
		hdr := []byte{byte(length >> 24), byte(length >> 16), byte(length >> 8), byte(length)}
		if _, err := readFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrProtocol) {
			t.Errorf("length %d error = %v, want ErrProtocol", length, err)
		}
	}
	// Truncated payload is io.ErrUnexpectedEOF.
	hdr := []byte{0, 0, 0, 5, byte(frameStdin), 'a', 'b'}
	if _, err := readFrame(bytes.NewReader(hdr)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated payload error = %v, want io.ErrUnexpectedEOF", err)
	}
	// Empty stream is io.EOF.
	if _, err := readFrame(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Errorf("empty stream error = %v, want io.EOF", err)
	}
}

func TestErrorCodeMapping(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{ErrIncompatible, codeIncompatible},
		{ErrAuthExpired, codeAuthExpired},
		{ErrIdentityChanged, codeIdentityChanged},
		{ErrAssetNotFound, codeAssetNotFound},
		{ErrCancelled, codeCancelled},
		{ErrHelper, codeHelper},
		{ErrUnsupported, codeUnsupported},
		{ErrStartup, codeStartup},
		{ErrOwnerExists, codeOwnerExists},
		{ErrClosed, codeClosed},
		{ErrProtocol, codeProtocol},
		{ErrUnavailable, codeUnavailable},
		{errors.New("plain"), codeInternal},
	}
	for _, tc := range cases {
		code, _ := codeForError(tc.err)
		if code != tc.code {
			t.Errorf("codeForError(%v) = %q, want %q", tc.err, code, tc.code)
		}
		got := errForCode(tc.code, "detail")
		if !errors.Is(got, tc.err) && tc.code != codeInternal {
			t.Errorf("errForCode(%q) = %v, want wrapping %v", tc.code, got, tc.err)
		}
	}
	if err := errForCode("unknown", "x"); !errors.Is(err, ErrProtocol) {
		t.Errorf("unknown code error = %v, want ErrProtocol", err)
	}
}

func TestQueryMatchingAndValidation(t *testing.T) {
	st := Status{Target: Target{
		Server:    ServerIdentity{ID: "srv", Name: "prod", BaseURL: "https://jump.example.com"},
		AssetName: "web-01",
		AssetID:   "asset-1",
		Account:   "@USER",
		Protocol:  "ssh",
	}}
	q := Query{Server: ServerIdentity{ID: "srv"}, AssetName: "web-01"}
	if !q.matches(st) {
		t.Fatal("ID-only query should match")
	}
	q = Query{Server: ServerIdentity{Name: "prod", BaseURL: "https://jump.example.com/"}, AssetName: "web-01", Account: "@USER", Protocol: "ssh"}
	if !q.matches(st) {
		t.Fatal("full query should match")
	}
	// A stable server ID wins over a stale display alias.
	if !(Query{Server: ServerIdentity{ID: "srv", Name: "renamed"}, AssetName: "web-01"}).matches(st) {
		t.Fatal("ID match should ignore a renamed display alias")
	}
	// ID plus a different BaseURL is a different server.
	if (Query{Server: ServerIdentity{ID: "srv", BaseURL: "https://other.example.com"}, AssetName: "web-01"}).matches(st) {
		t.Fatal("ID match ignored a conflicting BaseURL")
	}
	wrongs := []Query{
		{Server: ServerIdentity{ID: "other"}, AssetName: "web-01"},
		{Server: ServerIdentity{Name: "other"}, AssetName: "web-01"},
		{Server: ServerIdentity{BaseURL: "https://other"}, AssetName: "web-01"},
		{Server: ServerIdentity{ID: "srv"}, AssetName: "web-02"},
		{Server: ServerIdentity{ID: "srv"}, AssetName: "web-01", Account: "root"},
		{Server: ServerIdentity{ID: "srv"}, AssetName: "web-01", Protocol: "sftp"},
	}
	for i, w := range wrongs {
		if w.matches(st) {
			t.Errorf("wrong query %d matched", i)
		}
	}
	if err := (Query{AssetName: "x"}).validate(); err == nil {
		t.Error("empty server identity accepted")
	}
	if err := (Query{Server: ServerIdentity{ID: "srv"}}).validate(); err == nil {
		t.Error("empty asset name accepted")
	}
}

func TestTargetValidation(t *testing.T) {
	good := Target{
		Server:    ServerIdentity{ID: "srv"},
		AssetName: "web",
		AssetID:   "id",
		Account:   "@USER",
		Protocol:  "ssh",
	}
	if err := good.validate(); err != nil {
		t.Fatalf("good target rejected: %v", err)
	}
	for _, mutate := range []func(*Target){
		func(t *Target) { t.Server = ServerIdentity{} },
		func(t *Target) { t.AssetName = "" },
		func(t *Target) { t.AssetID = "" },
		func(t *Target) { t.Account = "" },
		func(t *Target) { t.Protocol = "" },
	} {
		bad := good
		mutate(&bad)
		if err := bad.validate(); err == nil {
			t.Errorf("invalid target accepted: %+v", bad)
		}
	}
}

func TestStartupConfigValidationAndRedaction(t *testing.T) {
	cfg := StartupConfig{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       testBuildA,
		Target: Target{
			Server:    ServerIdentity{ID: "srv", BaseURL: "https://jump.example.com"},
			AssetName: "web",
			AssetID:   "id",
			Account:   "@USER",
			Protocol:  "ssh",
		},
		Session: jumpserver.SessionState{
			BaseURL:     "https://jump.example.com",
			BearerToken: "super-secret-bearer",
			CSRFToken:   "secret-csrf",
			SessionID:   "secret-session",
			Username:    "secret-username",
			Password:    "super-secret-password",
			OTPSecret:   "secret-otp-seed",
		},
		Helper: HelperConfig{Command: "jms", BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion},
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	// Redaction: formatting the config must not reveal any credential.
	for _, rendered := range []string{cfg.String(), cfg.GoString(), StartRequest{
		Target: cfg.Target, SessionState: cfg.Session, BuildInfo: cfg.BuildInfo, Helper: cfg.Helper,
	}.String()} {
		for _, secret := range []string{
			"super-secret-bearer", "secret-csrf", "secret-session", "test-session",
			"secret-username", "super-secret-password", "secret-otp-seed",
		} {
			if strings.Contains(rendered, secret) {
				t.Errorf("redacted formatting leaked %q: %s", secret, rendered)
			}
		}
	}

	bad := cfg
	bad.ProtocolVersion = 99
	if !errors.Is(bad.validate(), ErrIncompatible) {
		t.Error("wrong startup protocol version not rejected as incompatible")
	}
	bad = cfg
	bad.BuildInfo = buildinfo.Info{Version: "dev"}
	if err := bad.validate(); err == nil {
		t.Error("bare dev build accepted")
	}
	bad = cfg
	bad.Target.Server.BaseURL = "https://other.example.com"
	if !errors.Is(bad.validate(), ErrIdentityChanged) {
		t.Error("server/session URL mismatch not rejected")
	}
	bad = cfg
	bad.Helper.Protocol = 0
	if err := bad.validate(); err == nil {
		t.Error("zero helper protocol accepted")
	}
	bad = cfg
	bad.IdleTimeout = -time.Second
	if err := bad.validate(); err == nil {
		t.Error("negative idle timeout accepted")
	}

	// readStartupConfig enforces the size bound.
	if _, err := readStartupConfig(bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatalf("readStartupConfig empty object: %v", err)
	}
	if _, err := readStartupConfig(bytes.NewReader(nil)); err == nil {
		t.Error("empty configuration accepted")
	}
	if _, err := readStartupConfig(strings.NewReader(strings.Repeat("x", maxStartupConfigSize+1))); err == nil {
		t.Error("oversized configuration accepted")
	}
}

func TestHelperCommandLineQuoting(t *testing.T) {
	cfg := HelperConfig{Command: "/opt/jms helper", Args: []string{"serve", "--x", "a'b", "", "line\nbreak"}}
	line, err := helperCommandLine(cfg)
	if err != nil {
		t.Fatalf("helperCommandLine: %v", err)
	}
	want := `exec '/opt/jms helper' 'serve' '--x' 'a'\''b' '' 'line
break'`
	if line != want {
		t.Fatalf("command line = %q, want %q", line, want)
	}
	if !strings.HasPrefix(line, "exec ") {
		t.Fatal("helper command must replace the shell via exec")
	}
	if _, err := helperCommandLine(HelperConfig{}); err == nil {
		t.Fatal("empty helper command accepted")
	}

	bare, err := helperCommandLine(HelperConfig{Command: "jms", Args: []string{"serve"}})
	if err != nil {
		t.Fatalf("helperCommandLine bare: %v", err)
	}
	wantBare := "PATH=" + helperLookupPath + " exec 'jms' 'serve'"
	if bare != wantBare {
		t.Fatalf("bare command line = %q, want %q", bare, wantBare)
	}
}

func TestHelperCommandLineFindsBareHelperWithCommonAndExistingPath(t *testing.T) {
	name := fmt.Sprintf("jms-helper-test-%d", os.Getpid())
	writeHelper := func(dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf 'found:%s\\n' \"$1\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(t *testing.T, home, pathEnv string) string {
		t.Helper()
		line, err := helperCommandLine(HelperConfig{Command: name, Args: []string{"serve"}})
		if err != nil {
			t.Fatalf("helperCommandLine: %v", err)
		}
		cmd := exec.Command("/bin/sh", "-c", line)
		cmd.Env = []string{"HOME=" + home, "PATH=" + pathEnv}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("run helper lookup: %v", err)
		}
		return string(out)
	}

	t.Run("home local bin without profile PATH", func(t *testing.T) {
		home := t.TempDir()
		writeHelper(filepath.Join(home, ".local", "bin"))
		if got := run(t, home, "/usr/bin:/bin"); got != "found:serve\n" {
			t.Fatalf("helper lookup output = %q, want found:serve", got)
		}
	})

	t.Run("home bin fallback", func(t *testing.T) {
		home := t.TempDir()
		writeHelper(filepath.Join(home, "bin"))
		if got := run(t, home, "/usr/bin:/bin"); got != "found:serve\n" {
			t.Fatalf("helper lookup output = %q, want found:serve", got)
		}
	})

	t.Run("existing PATH retained", func(t *testing.T) {
		home := t.TempDir()
		custom := t.TempDir()
		writeHelper(custom)
		if got := run(t, home, custom+":/usr/bin:/bin"); got != "found:serve\n" {
			t.Fatalf("helper lookup output = %q, want found:serve", got)
		}
	})
}

func TestBuildStatusFields(t *testing.T) {
	dir := shortRuntimeDir(t)
	_ = dir
	helperCfg := HelperConfig{Command: "fake", BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion}
	opener := &fakeOpener{helper: helperCfg}
	_, _ = opener.Ensure(context.Background(), jumpserver.Asset{})
	now := time.Now()
	d := &daemon{
		target:       Target{Server: ServerIdentity{ID: "srv", Name: "test", BaseURL: "https://jump"}, AssetName: "web", AssetID: "id", Account: "@USER", Protocol: "ssh"},
		buildInfo:    testBuildA,
		opener:       opener,
		pid:          1234,
		startedAt:    now.Add(-2 * time.Second),
		startMono:    now.Add(-2 * time.Second),
		lastActivity: now.Add(-10 * time.Second),
		idleTimeout:  time.Minute,
		verifiedLink: opener.LinkInfo(),
		ctx:          context.Background(),
		activityCh:   make(chan struct{}, 1),
		shutdownCh:   make(chan struct{}),
	}
	st := d.buildStatus(true)
	if st.PID != 1234 || st.State != StateReady || st.Link != LinkUp || st.Auth != AuthValid {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.Helper.ServePID != 3001 || st.Helper.ServePort != 4001 {
		t.Fatalf("helper endpoint = %d/%d, want 3001/4001", st.Helper.ServePID, st.Helper.ServePort)
	}
	if st.Uptime < 2*time.Second || st.IdleFor < 9*time.Second {
		t.Fatalf("uptime=%v idle=%v", st.Uptime, st.IdleFor)
	}
	if !st.Compatible {
		t.Fatal("compatible flag not propagated")
	}

	// Active operation: IdleFor is zero and active counts are broken out.
	d.opStarted(OpExec)
	d.opStarted(OpExec)
	d.opStarted(OpPTY)
	st = d.buildStatus(true)
	if st.ActiveOps != 3 || st.ActiveByKind["exec"] != 2 || st.ActiveByKind["pty"] != 1 {
		t.Fatalf("active counts = %d %v", st.ActiveOps, st.ActiveByKind)
	}
	if st.IdleFor != 0 {
		t.Fatalf("IdleFor while active = %v, want 0", st.IdleFor)
	}
	d.opFinished(OpExec)
	d.opFinished(OpExec)
	d.opFinished(OpPTY)
	st = d.buildStatus(true)
	if st.ActiveOps != 0 || st.IdleFor > time.Second {
		t.Fatalf("after finish: active=%d idle=%v", st.ActiveOps, st.IdleFor)
	}
	// Cumulative usage survives completion. Internal operations do not count
	// and several channels sharing a usage ID count as one CLI operation.
	d.recordUsage(OpExec, true, "")
	d.recordUsage(OpExec, true, "")
	d.recordUsage(OpPTY, true, "")
	d.recordUsage(OpSFTP, true, "one-transfer")
	d.recordUsage(OpSFTP, true, "one-transfer")
	d.recordUsage(OpSFTP, true, "second-transfer")
	d.recordUsage(OpStdio, true, "")
	d.recordUsage(OpExec, false, "")
	st = d.buildStatus(true)
	if got := st.OperationsByKind; got["exec"] != 2 || got["pty"] != 1 || got["sftp"] != 2 || got["stdio"] != 1 {
		t.Fatalf("usage counts = %v, want exec=2 pty=1 sftp=2 stdio=1", got)
	}

	// An authentication failure is only an internal diagnostic: while the
	// link is up the owner still reports ready, never a legacy auth_expired
	// state, and a successful recovery returns auth to valid.
	d.markAuthFailure()
	st = d.buildStatus(true)
	if st.State != StateReady || st.Auth != AuthExpired || st.Link != LinkUp {
		t.Fatalf("auth-failed status while link up = %+v, want ready/expired/link up", st)
	}
	if st.State == StateAuthExpired {
		t.Fatal("status must never report the legacy auth_expired state")
	}
	d.clearAuthFailure()
	st = d.buildStatus(true)
	if st.State != StateReady || st.Auth != AuthValid {
		t.Fatalf("recovered auth status = %+v, want ready/valid", st)
	}

	// Helper death: link down, degraded, serve endpoint cleared, last helper
	// identity and capabilities retained.
	opener.markDead()
	st = d.buildStatus(true)
	if st.State != StateDegraded || st.Link != LinkDown {
		t.Fatalf("dead link state = %s/%s", st.State, st.Link)
	}
	if st.Helper.ServePID != 0 || st.Helper.ServePort != 0 {
		t.Fatalf("dead helper endpoint not cleared: %+v", st.Helper)
	}
	if st.Helper.BuildInfo != testBuildA || len(st.Capabilities) == 0 {
		t.Fatalf("last helper identity/caps lost: %+v", st.Helper)
	}

	// Auth failure does not override degraded; shutdown wins over both.
	d.markAuthFailure()
	st = d.buildStatus(false)
	if st.State != StateDegraded || st.Auth != AuthExpired || st.Compatible {
		t.Fatalf("auth-failed degraded status = %+v, want degraded/expired", st)
	}
	d.requestShutdown("test")
	st = d.buildStatus(true)
	if st.State != StateShuttingDown || st.Auth != AuthExpired {
		t.Fatalf("shutting down state = %s auth=%s", st.State, st.Auth)
	}
}

// stubSession is a minimal jumpserver.Session for revalidation unit tests.
type stubSession struct {
	baseURL string

	resolveCalls int
	lastName     string
	lastAccount  string
	lastProtocol string
	resolveFn    func(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error)
}

func (s *stubSession) BaseURL() string   { return s.baseURL }
func (s *stubSession) SessionID() string { return "sid" }
func (s *stubSession) ListAssets(context.Context, string, int) ([]jumpserver.Asset, error) {
	return nil, errors.New("not used")
}
func (s *stubSession) ResolveAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	return s.revalidate(ctx, name, account, protocol)
}
func (s *stubSession) RevalidateAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	return s.revalidate(ctx, name, account, protocol)
}
func (s *stubSession) revalidate(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	s.resolveCalls++
	s.lastName, s.lastAccount, s.lastProtocol = name, account, protocol
	if s.resolveFn != nil {
		return s.resolveFn(ctx, name, account, protocol)
	}
	return jumpserver.Asset{ID: "asset-1", Name: name, Account: account, Protocol: protocol}, nil
}
func (s *stubSession) CreateConnectionToken(context.Context, jumpserver.Asset, string, string) (jumpserver.Token, error) {
	return jumpserver.Token{}, errors.New("not used")
}

func newRevalDaemon(t *testing.T, sess *stubSession) *daemon {
	t.Helper()
	helperCfg := HelperConfig{Command: "fake", BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion}
	return &daemon{
		target: Target{
			Server:    ServerIdentity{ID: "srv", BaseURL: "https://jump.example.com"},
			AssetName: "web-01",
			AssetID:   "asset-1",
			Account:   "@USER",
			Protocol:  "ssh",
		},
		buildInfo: testBuildA,
		session:   sess,
		opener:    &fakeOpener{helper: helperCfg},
		ctx:       context.Background(),
	}
}

func TestRevalidatePassesBoundOverridesAndDetectsChanges(t *testing.T) {
	sess := &stubSession{baseURL: "https://jump.example.com/"}
	d := newRevalDaemon(t, sess)
	asset, err := d.revalidate(context.Background())
	if err != nil {
		t.Fatalf("revalidate: %v", err)
	}
	if asset.ID != "asset-1" || asset.Account != "@USER" || asset.Protocol != "ssh" {
		t.Fatalf("resolved asset = %+v", asset)
	}
	if sess.lastName != "web-01" || sess.lastAccount != "@USER" || sess.lastProtocol != "ssh" {
		t.Fatalf("ResolveAsset args = %q/%q/%q; want bound name/account/protocol", sess.lastName, sess.lastAccount, sess.lastProtocol)
	}

	checks := []struct {
		name    string
		mutate  func(*jumpserver.Asset)
		wantErr error
	}{
		{"asset id", func(a *jumpserver.Asset) { a.ID = "asset-2" }, ErrIdentityChanged},
		{"account", func(a *jumpserver.Asset) { a.Account = "root" }, ErrIdentityChanged},
		{"protocol", func(a *jumpserver.Asset) { a.Protocol = "sftp" }, ErrIdentityChanged},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			s := &stubSession{baseURL: "https://jump.example.com/", resolveFn: func(_ context.Context, name, account, protocol string) (jumpserver.Asset, error) {
				a := jumpserver.Asset{ID: "asset-1", Name: name, Account: account, Protocol: protocol}
				tc.mutate(&a)
				return a, nil
			}}
			dd := newRevalDaemon(t, s)
			_, err := dd.revalidate(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("revalidate error = %v, want %v", err, tc.wantErr)
			}
			if dd.authFailureNow() {
				t.Fatal("identity change must not set the auth diagnostic")
			}
		})
	}

	// Server URL change is an identity change too.
	sess2 := &stubSession{baseURL: "https://other.example.com"}
	d2 := newRevalDaemon(t, sess2)
	if _, err := d2.revalidate(context.Background()); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("server change error = %v, want ErrIdentityChanged", err)
	}

	// Asset not found.
	sess3 := &stubSession{baseURL: "https://jump.example.com/", resolveFn: func(context.Context, string, string, string) (jumpserver.Asset, error) {
		return jumpserver.Asset{}, &jumpserver.AssetNotFoundError{Name: "web-01"}
	}}
	d3 := newRevalDaemon(t, sess3)
	if _, err := d3.revalidate(context.Background()); !errors.Is(err, ErrAssetNotFound) {
		t.Fatalf("not found error = %v, want ErrAssetNotFound", err)
	}

	// A revoked account/protocol permission is an identity change, not an
	// authentication expiry.
	sessPerm := &stubSession{baseURL: "https://jump.example.com/", resolveFn: func(context.Context, string, string, string) (jumpserver.Asset, error) {
		return jumpserver.Asset{}, fmt.Errorf("%w: account removed", jumpserver.ErrAssetPermission)
	}}
	dPerm := newRevalDaemon(t, sessPerm)
	if _, err := dPerm.revalidate(context.Background()); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("permission revocation error = %v, want ErrIdentityChanged", err)
	}
	if dPerm.authFailureNow() {
		t.Fatal("permission revocation must not set the auth diagnostic")
	}

	// An authentication rejection sets only the non-blocking diagnostic and
	// returns ErrAuthExpired. It does not latch: later calls try again, and a
	// successful revalidation clears the diagnostic.
	authCalls := 0
	authReject := true
	sess4 := &stubSession{baseURL: "https://jump.example.com/", resolveFn: func(_ context.Context, name, account, protocol string) (jumpserver.Asset, error) {
		authCalls++
		if authReject {
			return jumpserver.Asset{}, &jumpserver.AuthError{Op: "API GET", StatusCode: 401, Message: "unauthorized"}
		}
		return jumpserver.Asset{ID: "asset-1", Name: name, Account: account, Protocol: protocol}, nil
	}}
	d4 := newRevalDaemon(t, sess4)
	if _, err := d4.revalidate(context.Background()); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("auth error = %v, want ErrAuthExpired", err)
	}
	if !d4.authFailureNow() {
		t.Fatal("auth rejection did not set the auth diagnostic")
	}
	if _, err := d4.revalidate(context.Background()); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("second auth error = %v, want ErrAuthExpired", err)
	}
	if authCalls != 2 {
		t.Fatalf("auth rejection short-circuited; calls = %d, want 2", authCalls)
	}
	authReject = false
	asset, err = d4.revalidate(context.Background())
	if err != nil || asset.ID != "asset-1" {
		t.Fatalf("revalidate after restoring auth = %+v, %v", asset, err)
	}
	if d4.authFailureNow() {
		t.Fatal("successful revalidation did not clear the auth diagnostic")
	}

	// Explicit 403 authentication rejections and sessions that cannot renew
	// themselves classify as ErrAuthExpired; an ordinary 403 permission error
	// remains an API failure and never marks authentication as failed.
	for _, tc := range []struct {
		name    string
		err     error
		want    error
		authBit bool
	}{
		{"403 authentication", &jumpserver.APIError{Method: "GET", Path: "/x", StatusCode: 403, AuthRejected: true, Message: "expired"}, ErrAuthExpired, true},
		{"session cannot refresh", jumpserver.ErrSessionCookieRefresh, ErrAuthExpired, true},
		{"403 permission", &jumpserver.APIError{Method: "GET", Path: "/x", StatusCode: 403, Message: "forbidden"}, ErrUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &stubSession{baseURL: "https://jump.example.com/", resolveFn: func(context.Context, string, string, string) (jumpserver.Asset, error) {
				return jumpserver.Asset{}, tc.err
			}}
			dd := newRevalDaemon(t, s)
			if _, err := dd.revalidate(context.Background()); !errors.Is(err, tc.want) {
				t.Fatalf("revalidate error = %v, want %v", err, tc.want)
			}
			if got := dd.authFailureNow(); got != tc.authBit {
				t.Fatalf("auth diagnostic = %v, want %v", got, tc.authBit)
			}
		})
	}
}

func TestVerifyLinkRejectsMismatches(t *testing.T) {
	cfg := HelperConfig{Command: "fake", BuildInfo: testBuildA, Protocol: rpc.ProtocolVersion, RequiredCapabilities: []string{"exec"}}
	d := &daemon{cfg: StartupConfig{Helper: cfg}}
	good := LinkInfo{Up: true, Helper: testBuildA, Protocol: rpc.ProtocolVersion, Capabilities: []string{"exec", "pty"}, ServePID: 10, ServePort: 20}
	if err := d.verifyLink(good); err != nil {
		t.Fatalf("good link rejected: %v", err)
	}
	bad := []LinkInfo{
		{Up: false, Helper: testBuildA, Protocol: rpc.ProtocolVersion, Capabilities: []string{"exec"}, ServePID: 10, ServePort: 20},
		{Up: true, Helper: testBuildB, Protocol: rpc.ProtocolVersion, Capabilities: []string{"exec"}, ServePID: 10, ServePort: 20},
		{Up: true, Helper: testBuildA, Protocol: rpc.ProtocolVersion + 1, Capabilities: []string{"exec"}, ServePID: 10, ServePort: 20},
		{Up: true, Helper: testBuildA, Protocol: rpc.ProtocolVersion, Capabilities: []string{"pty"}, ServePID: 10, ServePort: 20},
		{Up: true, Helper: testBuildA, Protocol: rpc.ProtocolVersion, Capabilities: []string{"exec"}, ServePID: 0, ServePort: 20},
	}
	for i, l := range bad {
		if err := d.verifyLink(l); !errors.Is(err, ErrHelper) {
			t.Errorf("bad link %d error = %v, want ErrHelper", i, err)
		}
	}
}

func TestNormalizeRPCError(t *testing.T) {
	if got := normalizeRPCError(nil); got != nil {
		t.Fatalf("nil -> %v", got)
	}
	cases := []struct {
		err  error
		want error
	}{
		{context.Canceled, ErrCancelled},
		{rpc.ErrInvalidRequest, ErrUnsupported},
		{rpc.ErrSFTPUnavailable, ErrUnsupported},
		{rpc.ErrUnsupportedPlatform, ErrUnsupported},
		{rpc.ErrAuth, ErrHelper},
		{rpc.ErrStreamClosed, ErrHelper},
		{rpc.ErrBuildMismatch, ErrHelper},
		{&rpc.ServerError{Code: rpc.ErrorCodeExecFailed, Message: "boom"}, ErrHelper},
		{errors.New("other"), ErrHelper},
	}
	for _, tc := range cases {
		got := normalizeRPCError(tc.err)
		if !errors.Is(got, tc.want) {
			t.Errorf("normalizeRPCError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestClassifiedErrorsAndOwnerExists(t *testing.T) {
	if !isClassified(ErrOwnerExists) || !isClassified(fmtErrorf()) {
		t.Fatal("isClassified misclassified known errors")
	}
	if isClassified(errors.New("plain")) {
		t.Fatal("plain error classified as sentinel")
	}
}

func fmtErrorf() error {
	return errors.Join(ErrIncompatible, errors.New("detail"))
}

func TestExtractJSONObjectsAndTokenPromptSuffix(t *testing.T) {
	line := []byte(`[user@fake ~]$ {"announce":true,"build":{"version":"v","revision":"r"},"note":"a}b\"c"} trailing`)
	objects := extractJSONObjects(line)
	if len(objects) != 1 {
		t.Fatalf("extractJSONObjects found %d objects: %q", len(objects), objects)
	}
	ann, err := helper.ParseAnnouncement(objects[0])
	if err != nil || !ann.Announce {
		t.Fatalf("embedded announcement parse = %+v, %v", ann, err)
	}
	if !hasTokenPromptSuffix([]byte("[user@fake ~]$ JMS_SERVE_TOKEN")) {
		t.Fatal("prompt-prefixed token prompt not recognized")
	}
	if !helper.IsTokenPrompt([]byte("JMS_SERVE_TOKEN\r\n")) {
		t.Fatal("plain token prompt not recognized by helper")
	}
	if hasTokenPromptSuffix([]byte("JMS_SERVE_TOKEN")) {
		t.Fatal("plain token prompt should be recognized by IsTokenPrompt, not the suffix helper")
	}
	if objs := extractJSONObjects([]byte("Last login: no json here {broken")); len(objs) != 0 {
		t.Fatalf("malformed JSON extracted: %q", objs)
	}
}

func TestHelperCommandLineExecutesWithShellQuoting(t *testing.T) {
	line, err := helperCommandLine(HelperConfig{Command: "/bin/echo", Args: []string{"a b", "c'd"}})
	if err != nil {
		t.Fatalf("helperCommandLine: %v", err)
	}
	out, err := exec.Command("/bin/sh", "-c", line).Output()
	if err != nil {
		t.Fatalf("run quoted helper command: %v", err)
	}
	if string(out) != "a b c'd\n" {
		t.Fatalf("quoted command output = %q, want %q", out, "a b c'd\n")
	}
}
