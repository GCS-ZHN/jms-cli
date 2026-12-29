//go:build windows

package runtime

import (
	"context"
	"encoding/json"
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

	"golang.org/x/sys/windows"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// TestMain lets the test binary act as a minimal daemon for the readiness
// handshake tests: it connects to the parent-created readiness pipe and reports
// either a successful readiness line or, in owner-exists mode, the failure a
// per-target lock loser reports before exiting immediately.
func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == HiddenDaemonCommand {
		ready, err := openDaemonReadiness()
		if err != nil {
			os.Exit(2)
		}
		if os.Getenv("JMS_TEST_READINESS_MODE") == "owner-exists" {
			line, _ := json.Marshal(Readiness{
				OK:    false,
				Code:  codeOwnerExists,
				Error: "another tunnel owner already exists",
			})
			_, _ = ready.Write(append(line, '\n'))
			_ = ready.Close()
			os.Exit(0)
		}
		line, _ := json.Marshal(Readiness{
			OK:              true,
			ProtocolVersion: ProtocolVersion,
			PID:             os.Getpid(),
		})
		_, _ = ready.Write(append(line, '\n'))
		_ = ready.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func windowsTestRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := runtimeDirPath(filepath.Join(t.TempDir(), "jms", "tunnel"), true)
	if err != nil {
		t.Fatalf("runtimeDirPath(create): %v", err)
	}
	return dir
}

func TestWindowsRuntimeDirValidation(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	if err := checkPrivateDir(dir, false); err != nil {
		t.Fatalf("checkPrivateDir: %v", err)
	}
	// Creation is idempotent; an existing secure directory is verified, not
	// rewritten.
	if again, err := runtimeDirPath(dir, true); err != nil || again != dir {
		t.Fatalf("runtimeDirPath(again) = %q, %v", again, err)
	}
	if _, err := runtimeDirPath("relative\\dir", false); err == nil {
		t.Fatal("relative runtime directory accepted")
	}
	if _, err := runtimeDirPath(`\\server\share\jms`, false); err == nil {
		t.Fatal("UNC runtime directory accepted")
	}
	if _, err := runtimeDirPath(`//server/share/jms`, false); err == nil {
		t.Fatal("forward-slash UNC runtime directory accepted")
	}
	missing := filepath.Join(dir, "missing")
	if _, err := runtimeDirPath(missing, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing runtime directory error = %v, want os.ErrNotExist", err)
	}
	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeDirPath(file, false); err == nil {
		t.Fatal("regular file accepted as a runtime directory")
	}
}

func securitySDDL(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("get security info for %q: %v", path, err)
	}
	return sd.String()
}

func TestWindowsExistingRuntimeDirIsNotReACLed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	userSID, err := currentUserSIDString()
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately lax: Everyone gets read access. runtimeDirPath(create=true)
	// must verify and reject this existing directory, not harden it.
	sddl := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + userSID + ")(A;OICI;FR;;;WD)"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatalf("set lax DACL: %v", err)
	}
	before := securitySDDL(t, dir)
	if before == "" {
		t.Fatal("security descriptor converted to an empty SDDL")
	}
	if _, err := runtimeDirPath(dir, true); err == nil {
		t.Fatal("existing runtime directory with a lax DACL was accepted")
	}
	after := securitySDDL(t, dir)
	if after != before {
		t.Fatalf("existing runtime directory ACL was rewritten:\nbefore %s\nafter  %s", before, after)
	}
}

func TestWindowsEndpointLifecycle(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	key := strings.Repeat("ab", 32)
	endpointPath, lockPath, err := socketPathFor(dir, key)
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	if filepath.Ext(endpointPath) != ".pipe" || filepath.Ext(lockPath) != ".lock" {
		t.Fatalf("endpoint/lock paths = %q / %q", endpointPath, lockPath)
	}

	listener, id, err := bindLocalEndpoint(endpointPath)
	if err != nil {
		t.Fatalf("bindLocalEndpoint: %v", err)
	}
	if id.pipeName == "" {
		t.Fatal("bindLocalEndpoint returned an empty pipe identity")
	}
	if name, err := readEndpointFile(endpointPath); err != nil || name != id.pipeName {
		t.Fatalf("readEndpointFile = %q, %v; want %q", name, err, id.pipeName)
	}

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := dialLocalEndpoint(ctx, endpointPath, 5*time.Second)
	if err != nil {
		_ = listener.Close()
		t.Fatalf("dialLocalEndpoint: %v", err)
	}
	var server net.Conn
	select {
	case server = <-accepted:
	case <-ctx.Done():
		_ = client.Close()
		_ = listener.Close()
		t.Fatal("listener did not accept the client")
	}
	defer func() {
		_ = client.Close()
		_ = server.Close()
		_ = listener.Close()
	}()

	// Both sides verify the peer process token's user SID.
	if err := verifyListenerPeer(server); err != nil {
		t.Fatalf("verifyListenerPeer: %v", err)
	}
	if err := verifyPipeServer(client); err != nil {
		t.Fatalf("verifyPipeServer: %v", err)
	}
	go func() {
		_, _ = server.Write([]byte("ping"))
		_ = server.Close()
	}()
	data, err := io.ReadAll(client)
	if err != nil || string(data) != "ping" {
		t.Fatalf("round trip = %q, %v", data, err)
	}

	_ = client.Close()
	_ = listener.Close()
	if err := removeLocalEndpoint(endpointPath, id); err != nil {
		t.Fatalf("removeLocalEndpoint: %v", err)
	}
	if _, err := os.Lstat(endpointPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("endpoint descriptor still present: %v", err)
	}
	if err := removeLocalEndpoint(endpointPath, id); err != nil {
		t.Fatalf("second removeLocalEndpoint: %v", err)
	}
}

func TestWindowsEndpointRejectsForeignFiles(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	// A file with a foreign basename is never removed, even when its content
	// looks like a pipe name.
	foreign := filepath.Join(dir, "t-not-a-target.pipe")
	if err := os.WriteFile(foreign, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareStaleEndpoint(foreign); err == nil {
		t.Fatal("expected refusal to remove a foreign endpoint file")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign file was removed: %v", err)
	}

	// A directory with the valid endpoint name is never removed.
	key := strings.Repeat("ab", 32)
	endpointPath, _, err := socketPathFor(dir, key)
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	if err := os.Mkdir(endpointPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareStaleEndpoint(endpointPath); err == nil {
		t.Fatal("expected refusal to remove a directory named like an endpoint")
	}
	if info, err := os.Stat(endpointPath); err != nil || !info.IsDir() {
		t.Fatalf("endpoint-named directory was removed or replaced: %v, %v", info, err)
	}
	if err := os.Remove(endpointPath); err != nil {
		t.Fatal(err)
	}

	// A link with the valid endpoint name is refused (when link creation is
	// available in this environment).
	target := filepath.Join(dir, "link-target.pipe")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, endpointPath); err == nil {
		if err := prepareStaleEndpoint(endpointPath); err == nil {
			t.Fatal("expected refusal to remove a linked endpoint")
		}
		if _, err := os.Lstat(endpointPath); err != nil {
			t.Fatalf("linked endpoint was removed: %v", err)
		}
		if err := os.Remove(endpointPath); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Remove(target)
}

func TestWindowsPrepareStaleEndpointRecoversInvalidDescriptors(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	contents := []string{
		"",
		"   \n",
		"garbage",
		`\\.\pipe\jms-tunnel-` + strings.Repeat("ab", 8),
	}
	for i, content := range contents {
		key := fmt.Sprintf("%064x", i+1)
		endpointPath, _, err := socketPathFor(dir, key)
		if err != nil {
			t.Fatalf("socketPathFor: %v", err)
		}
		if err := os.WriteFile(endpointPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write invalid descriptor: %v", err)
		}
		if err := prepareStaleEndpoint(endpointPath); err != nil {
			t.Fatalf("prepareStaleEndpoint(%q content): %v", content, err)
		}
		if _, err := os.Lstat(endpointPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid descriptor %d still present: %v", i, err)
		}
	}

	// Binding succeeds after stale invalid descriptors are recovered.
	endpointPath, _, err := socketPathFor(dir, strings.Repeat("ef", 32))
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	listener, id, err := bindLocalEndpoint(endpointPath)
	if err != nil {
		t.Fatalf("bindLocalEndpoint after recovery: %v", err)
	}
	_ = listener.Close()
	if err := removeLocalEndpoint(endpointPath, id); err != nil {
		t.Fatalf("removeLocalEndpoint: %v", err)
	}
}

func TestWindowsEndpointDescriptorShareDelete(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	endpointPath, _, err := socketPathFor(dir, strings.Repeat("cd", 32))
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	listener, id, err := bindLocalEndpoint(endpointPath)
	if err != nil {
		t.Fatalf("bindLocalEndpoint: %v", err)
	}
	defer func() { _ = listener.Close() }()

	// Hold a reader handle open. Readers use delete sharing so status/down
	// probes never block the daemon's shutdown unlink.
	utf16Path, err := windows.UTF16PtrFromString(endpointPath)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := windows.CreateFile(utf16Path,
		windows.GENERIC_READ|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatalf("hold endpoint descriptor open: %v", err)
	}
	defer windows.CloseHandle(hold)

	if _, err := readEndpointFile(endpointPath); err != nil {
		t.Fatalf("readEndpointFile while descriptor is open: %v", err)
	}
	if err := removeLocalEndpoint(endpointPath, id); err != nil {
		t.Fatalf("removeLocalEndpoint while reader holds descriptor: %v", err)
	}
	if _, err := os.Lstat(endpointPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descriptor still present after unlink: %v", err)
	}
}

func TestWindowsTargetLockContentionAndRelease(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	path := filepath.Join(dir, "t-lock.lock")
	first, err := acquireTargetLock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := acquireTargetLock(path); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("second acquire error = %v, want ErrOwnerExists", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("second release: %v", err)
	}
	second, err := acquireTargetLock(path)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("release second: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed: %v", err)
	}
}

func TestWindowsOwnerStoppedTreatsUnreachableEndpointAsStopped(t *testing.T) {
	dir := windowsTestRuntimeDir(t)
	endpointPath, _, err := socketPathFor(dir, strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	// A valid descriptor whose pipe has no listener simulates the window after
	// a down-acknowledged owner closed its listener but before it unlinks the
	// descriptor (or after a crashed cleanup left it stale).
	pipeName, err := tunnelPipeName([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("tunnelPipeName: %v", err)
	}
	if err := os.WriteFile(endpointPath, []byte(pipeName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{}
	if !m.ownerStopped(context.Background(), endpointPath, buildinfo.Info{}, 12345) {
		t.Fatal("unreachable Windows endpoint with a descriptor was not treated as stopped")
	}
}

func TestWindowsReadinessPipeEnvironmentValidation(t *testing.T) {
	t.Setenv(ReadinessPipeEnv, "")
	if _, err := openDaemonReadiness(); err == nil {
		t.Fatal("missing readiness pipe environment accepted")
	}
	t.Setenv(ReadinessPipeEnv, `\\server\pipe\jms-tunnel-ready-`+strings.Repeat("ab", 16))
	if _, err := openDaemonReadiness(); err == nil {
		t.Fatal("remote readiness pipe accepted")
	}
}

func TestWindowsReadinessChannelRoundTrip(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, HiddenDaemonCommand)
	cmd.Stdin = nil
	cmd.Stdout = nil
	ch, err := newDaemonReadinessChannel(cmd)
	if err != nil {
		t.Fatalf("newDaemonReadinessChannel: %v", err)
	}
	defer ch.close()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start readiness child: %v", err)
	}
	ch.afterStart()
	proc, err := openDaemonProcessHandle(cmd.Process.Pid)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("openDaemonProcessHandle: %v", err)
	}
	defer proc.Close()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	reader, err := ch.wait(ctx, 15*time.Second, cmd.Process.Pid, exited, proc)
	if err != nil {
		t.Fatalf("readiness wait: %v", err)
	}
	defer func() { _ = reader.Close() }()
	ready, err := readReadiness(ctx, reader, 15*time.Second, exited)
	if err != nil {
		t.Fatalf("readReadiness: %v", err)
	}
	if !ready.OK || ready.PID != cmd.Process.Pid {
		t.Fatalf("readiness = %+v, want OK from pid %d", ready, cmd.Process.Pid)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("readiness child did not exit")
	}
}

// TestWindowsReadinessChannelFastFailureLine reproduces a lock-contention
// loser: the child connects, writes an owner_exists readiness failure and
// exits immediately. The parent must still receive the failure line (the
// exited/accepted race must not lose it), verify the child through the held
// process handle after cmd.Wait, and classify the result as ErrOwnerExists so
// Manager.Start can reuse the winner.
func TestWindowsReadinessChannelFastFailureLine(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	for i := 0; i < 5; i++ {
		cmd := exec.Command(exe, HiddenDaemonCommand)
		cmd.Stdin = nil
		cmd.Stdout = nil
		ch, err := newDaemonReadinessChannel(cmd)
		if err != nil {
			t.Fatalf("iteration %d: newDaemonReadinessChannel: %v", i, err)
		}
		cmd.Env = append(cmd.Env, "JMS_TEST_READINESS_MODE=owner-exists")
		if err := cmd.Start(); err != nil {
			ch.close()
			t.Fatalf("iteration %d: start readiness child: %v", i, err)
		}
		ch.afterStart()
		proc, err := openDaemonProcessHandle(cmd.Process.Pid)
		exited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exited)
		}()
		if err != nil {
			_ = cmd.Process.Kill()
			ch.close()
			t.Fatalf("iteration %d: openDaemonProcessHandle: %v", i, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		reader, waitErr := ch.wait(ctx, 15*time.Second, cmd.Process.Pid, exited, proc)
		var ready *Readiness
		var readErr error
		if waitErr == nil {
			ready, readErr = readReadiness(ctx, reader, 15*time.Second, exited)
			_ = reader.Close()
		}
		cancel()
		proc.Close()
		ch.close()
		if waitErr != nil {
			t.Fatalf("iteration %d: readiness wait: %v", i, waitErr)
		}
		if readErr != nil {
			t.Fatalf("iteration %d: readReadiness: %v", i, readErr)
		}
		if ready.OK || ready.Code != codeOwnerExists {
			t.Fatalf("iteration %d: readiness = %+v, want owner_exists failure", i, ready)
		}
		classified := errForCode(ready.Code, ready.Error)
		if !errors.Is(classified, ErrOwnerExists) {
			t.Fatalf("iteration %d: classified error = %v, want ErrOwnerExists", i, classified)
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("iteration %d: readiness child did not exit", i)
		}
	}
}
