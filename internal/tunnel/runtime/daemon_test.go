//go:build linux || darwin

package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// collectOp drains both output streams concurrently with Wait and returns
// everything observed. It is the standard helper for completed operations.
func collectOp(t *testing.T, op *Operation) (stdout, stderr string, status ExitStatus, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&outBuf, op.Stdout())
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&errBuf, op.Stderr())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err = op.Wait(ctx)
	wg.Wait()
	_ = op.Close()
	return outBuf.String(), errBuf.String(), status, err
}

// breakFakeLink fails the fake helper through a started operation so the next
// operation must establish a fresh link. The operation itself reuses the
// healthy link and therefore makes no JumpServer API request.
func breakFakeLink(t *testing.T, ctx context.Context, client *Client) {
	t.Helper()
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "die"})
	if err != nil {
		t.Fatalf("open die to break link: %v", err)
	}
	if _, _, _, werr := collectOp(t, op); !errors.Is(werr, ErrHelper) {
		t.Fatalf("die operation error = %v, want ErrHelper", werr)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("status after breaking link: %v", err)
	}
	if status.Link != LinkDown {
		t.Fatalf("link after die = %s, want down", status.Link)
	}
}

func TestStartStatusFindDownLifecycle(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	if client.Target().AssetID != "asset-1" || client.Target().Account != "@USER" {
		t.Fatalf("client target = %+v", client.Target())
	}
	if client.DaemonInfo() != testBuildA {
		t.Fatalf("daemon info = %+v, want %+v", client.DaemonInfo(), testBuildA)
	}

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.ProtocolVersion != ProtocolVersion || status.Daemon != testBuildA || !status.Compatible {
		t.Fatalf("status identity = %+v", status)
	}
	if status.PID <= 0 || status.PID == os.Getpid() {
		t.Fatalf("daemon pid = %d, want a distinct live process", status.PID)
	}
	if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("state = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}
	if status.Target.AssetID != "asset-1" || status.Target.Account != "@USER" || status.Target.Protocol != "ssh" {
		t.Fatalf("status target = %+v", status.Target)
	}
	if status.Helper.BuildInfo != testBuildA || status.Helper.Protocol != rpc.ProtocolVersion {
		t.Fatalf("helper identity = %+v", status.Helper)
	}
	if status.Helper.ServePID <= 0 || status.Helper.ServePort <= 0 {
		t.Fatalf("helper endpoint = %d/%d", status.Helper.ServePID, status.Helper.ServePort)
	}
	if got, want := strings.Join(status.Capabilities, ","), "exec,pty,sftp,stdio,tcp"; got != want {
		t.Fatalf("capabilities = %q, want %q", got, want)
	}
	if status.ActiveOps != 0 || status.ActiveByKind != nil {
		t.Fatalf("active = %d/%v", status.ActiveOps, status.ActiveByKind)
	}
	if status.IdleTimeout != 30*time.Second {
		t.Fatalf("idle timeout = %v", status.IdleTimeout)
	}
	if status.Uptime <= 0 {
		t.Fatalf("uptime = %v", status.Uptime)
	}
	// Socket and runtime directory are owner-only.
	if info, err := os.Lstat(client.SocketPath()); err != nil {
		t.Fatalf("stat socket: %v", err)
	} else if info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, want owner-only 0600 socket", info.Mode())
	}
	if info, err := os.Stat(dir); err != nil {
		t.Fatalf("stat runtime dir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir mode = %o, want 0700", info.Mode().Perm())
	}

	// Startup revalidation made asset API calls only: no login, no token, no
	// asset session.
	assetReqs, tokenReqs, loginReqs := js.counts()
	if assetReqs != 2 {
		t.Fatalf("asset requests after startup = %d, want 2 (search+detail)", assetReqs)
	}
	if tokenReqs != 0 || loginReqs != 0 {
		t.Fatalf("startup token/login requests = %d/%d, want 0/0", tokenReqs, loginReqs)
	}

	// Find locates the owner without contacting JumpServer.
	query := queryFor(req, testBuildA)
	found, err := mgr.Find(ctx, query)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if found.SocketPath() != client.SocketPath() || found.Target() != client.Target() {
		t.Fatalf("Find returned a different owner: %s vs %s", found.SocketPath(), client.SocketPath())
	}
	// ID-only query matches too.
	if _, err := mgr.Find(ctx, Query{Server: ServerIdentity{ID: "server-id-1"}, AssetName: "example-asset", BuildInfo: testBuildA}); err != nil {
		t.Fatalf("Find by server ID: %v", err)
	}
	// Wrong account is not found.
	if _, err := mgr.Find(ctx, Query{Server: ServerIdentity{ID: "server-id-1"}, AssetName: "example-asset", Account: "root", BuildInfo: testBuildA}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find wrong account error = %v, want ErrNotFound", err)
	}

	// Status and List do not call JumpServer or count as operations.
	status2, err := mgr.Status(ctx, query)
	if err != nil {
		t.Fatalf("Manager.Status: %v", err)
	}
	if status2.PID != status.PID || !status2.Compatible {
		t.Fatalf("Manager.Status = %+v", status2)
	}
	list, err := mgr.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].PID != status.PID || !list[0].Compatible {
		t.Fatalf("List = %+v", list)
	}
	if a, tok, l := js.counts(); a != assetReqs || tok != 0 || l != 0 {
		t.Fatalf("status/find/list triggered API calls: asset=%d token=%d login=%d", a, tok, l)
	}

	// Explicit down stops the owner and removes its socket.
	if err := mgr.Down(ctx, query); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if _, err := mgr.Find(ctx, query); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find after Down error = %v, want ErrNotFound", err)
	}
	if _, err := os.Lstat(client.SocketPath()); !os.IsNotExist(err) {
		t.Fatalf("socket still present after Down: %v", err)
	}

	// The lock was released, so a fresh owner can start.
	client2, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start after Down: %v", err)
	}
	st2, err := client2.Status(ctx)
	if err != nil {
		t.Fatalf("status of restarted owner: %v", err)
	}
	if st2.PID == status.PID {
		t.Fatalf("restarted owner reused pid %d", st2.PID)
	}
	if err := mgr.Down(ctx, query); err != nil {
		t.Fatalf("Down restarted owner: %v", err)
	}
}

func TestExecStdioSftpPTYOperations(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	// Exec: separate stdout/stderr, non-zero exit status, no stdin.
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=hello;err=warn;exit=7"})
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	if op.Stdin() != nil {
		t.Fatal("exec operation must not expose stdin")
	}
	if err := op.Resize(10, 10); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("exec Resize error = %v, want ErrUnsupported", err)
	}
	out, errOut, status, werr := collectOp(t, op)
	if werr != nil || out != "hello" || errOut != "warn" || status.Code != 7 || status.Signal != 0 {
		t.Fatalf("exec result = %q/%q/%+v/%v", out, errOut, status, werr)
	}

	// Exec success exit code 0.
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=ok"})
	if err != nil {
		t.Fatalf("open exec 2: %v", err)
	}
	out, errOut, status, werr = collectOp(t, op)
	if werr != nil || out != "ok" || errOut != "" || status.Code != 0 {
		t.Fatalf("exec2 result = %q/%q/%+v/%v", out, errOut, status, werr)
	}

	// Stdio: full-duplex stdin, half-close EOF, stdout echo, exit 0.
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "cat"})
	if err != nil {
		t.Fatalf("open stdio: %v", err)
	}
	stdin := op.Stdin()
	if stdin == nil {
		t.Fatal("stdio operation has no stdin")
	}
	if _, err := io.WriteString(stdin, "hello stdio"); err != nil {
		t.Fatalf("write stdio: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatalf("close stdio stdin: %v", err)
	}
	out, errOut, status, werr = collectOp(t, op)
	if werr != nil || out != "hello stdio" || errOut != "" || status.Code != 0 {
		t.Fatalf("stdio result = %q/%q/%+v/%v", out, errOut, status, werr)
	}

	// SFTP: raw bytes on stdout, drained stderr tail surfaced separately.
	op, err = client.Open(ctx, OperationSpec{Kind: OpSFTP, Command: ""})
	if err != nil {
		t.Fatalf("open sftp: %v", err)
	}
	// The fake sftp operation echoes stdin like cat, but its exit code and
	// stderr directives come from the helper command it was configured with;
	// use the default fake command with a cat directive by reopening below.
	_ = op.Close()

	op, err = client.Open(ctx, OperationSpec{Kind: OpSFTP, Command: "cat;err=sftp-stderr;exit=0"})
	if err != nil {
		t.Fatalf("open sftp cat: %v", err)
	}
	raw := []byte{0x00, 0x01, 0xff, 's', 'f', 't', 'p', '\n'}
	if _, err := op.Stdin().Write(raw); err != nil {
		t.Fatalf("write sftp: %v", err)
	}
	if err := op.Stdin().Close(); err != nil {
		t.Fatalf("close sftp stdin: %v", err)
	}
	out, errOut, status, werr = collectOp(t, op)
	if werr != nil || out != string(raw) || errOut != "sftp-stderr" || status.Code != 0 {
		t.Fatalf("sftp result = %q/%q/%+v/%v", out, errOut, status, werr)
	}

	// PTY: merged output, stdin echo, resize accepted, stdin EOF ends the fake
	// cat shell.
	op, err = client.Open(ctx, OperationSpec{Kind: OpPTY, Command: "cat;out=pty-head", Term: "xterm-256color", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	if err := op.Resize(120, 40); err != nil {
		t.Fatalf("pty Resize: %v", err)
	}
	if err := op.Resize(-1, 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("negative pty Resize error = %v, want ErrUnsupported", err)
	}
	if _, err := io.WriteString(op.Stdin(), "typed"); err != nil {
		t.Fatalf("write pty stdin: %v", err)
	}
	if err := op.Stdin().Close(); err != nil {
		t.Fatalf("close pty stdin: %v", err)
	}
	out, errOut, status, werr = collectOp(t, op)
	if werr != nil || out != "pty-headtyped" || errOut != "" || status.Code != 0 {
		t.Fatalf("pty result = %q/%q/%+v/%v", out, errOut, status, werr)
	}
}

func TestCancelCallerLossAndCleanupMarkers(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	markerDir := t.TempDir()

	// Explicit cancel of an exec hold: operation ends with ErrCancelled and
	// the asset-side operation is cancelled.
	marker := filepath.Join(markerDir, "cancel-exec")
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "mark=" + marker + ";hold"})
	if err != nil {
		t.Fatalf("open hold exec: %v", err)
	}
	waitFor(t, 5*time.Second, "exec operation start marker", func() bool { return fileExists(marker + ".started") })
	op.Cancel()
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, werr := op.Wait(waitCtx)
	cancel()
	if !errors.Is(werr, ErrCancelled) {
		t.Fatalf("cancelled exec Wait error = %v, want ErrCancelled", werr)
	}
	waitFor(t, 5*time.Second, "exec operation stop marker", func() bool { return fileExists(marker + ".stopped") })
	_ = op.Close()

	// PTY cancel through Resize then cancel; marker confirms cleanup.
	marker = filepath.Join(markerDir, "cancel-pty")
	op, err = client.Open(ctx, OperationSpec{Kind: OpPTY, Command: "mark=" + marker + ";hold", Term: "xterm", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("open hold pty: %v", err)
	}
	waitFor(t, 5*time.Second, "pty operation start marker", func() bool { return fileExists(marker + ".started") })
	if err := op.Resize(132, 43); err != nil {
		t.Fatalf("pty Resize on hold: %v", err)
	}
	op.Cancel()
	waitCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	_, werr = op.Wait(waitCtx)
	cancel()
	if !errors.Is(werr, ErrCancelled) {
		t.Fatalf("cancelled pty Wait error = %v, want ErrCancelled", werr)
	}
	waitFor(t, 5*time.Second, "pty operation stop marker", func() bool { return fileExists(marker + ".stopped") })
	_ = op.Close()

	// Caller loss: closing the local operation connection without Cancel must
	// make the daemon cancel the asset-side operation.
	marker = filepath.Join(markerDir, "caller-loss")
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "mark=" + marker + ";hold"})
	if err != nil {
		t.Fatalf("open hold stdio: %v", err)
	}
	waitFor(t, 5*time.Second, "stdio operation start marker", func() bool { return fileExists(marker + ".started") })
	if err := op.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, 5*time.Second, "stopped marker after caller loss", func() bool { return fileExists(marker + ".stopped") })
	waitCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	if _, werr := op.Wait(waitCtx); !errors.Is(werr, ErrClosed) {
		t.Fatalf("Wait after Close error = %v, want ErrClosed", werr)
	}
	cancel()

	// The owner is still healthy after those aborts.
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=still-alive"})
	if err != nil {
		t.Fatalf("open after cancellations: %v", err)
	}
	out, _, _, werr := collectOp(t, op)
	if werr != nil || out != "still-alive" {
		t.Fatalf("post-cancel exec = %q, %v", out, werr)
	}
}

func TestActiveCountsConcurrentOperations(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	specs := []OperationSpec{
		{Kind: OpExec, Command: "hold"},
		{Kind: OpExec, Command: "hold"},
		{Kind: OpExec, Command: "hold"},
		{Kind: OpPTY, Command: "hold", Cols: 80, Rows: 24},
		{Kind: OpStdio, Command: "hold"},
		{Kind: OpSFTP, Command: "hold"},
	}
	ops := make([]*Operation, 0, len(specs))
	for _, spec := range specs {
		op, err := client.Open(ctx, spec)
		if err != nil {
			t.Fatalf("open %s: %v", spec.Kind, err)
		}
		ops = append(ops, op)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.ActiveOps != len(specs) {
		t.Fatalf("active ops = %d, want %d", status.ActiveOps, len(specs))
	}
	wantByKind := map[string]int{"exec": 3, "pty": 1, "stdio": 1, "sftp": 1}
	for kind, want := range wantByKind {
		if got := status.ActiveByKind[kind]; got != want {
			t.Errorf("active %s = %d, want %d", kind, got, want)
		}
	}
	if status.IdleFor != 0 {
		t.Fatalf("idle for active owner = %v, want 0", status.IdleFor)
	}
	for _, op := range ops {
		op.Cancel()
	}
	for _, op := range ops {
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, werr := op.Wait(waitCtx)
		cancel()
		if !errors.Is(werr, ErrCancelled) {
			t.Errorf("cancelled operation error = %v, want ErrCancelled", werr)
		}
		_ = op.Close()
	}
	waitFor(t, 5*time.Second, "active ops to drain", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.ActiveOps == 0 && st.State == StateReady
	})
}

func TestRevalidationAuthExpiryAndIdentityChange(t *testing.T) {
	ctx := context.Background()
	dir := shortRuntimeDir(t)

	// Revalidation is performed only when a link is established or rebuilt.
	// Auth expiry is no longer latched. During a rebuild the owner first renews
	// the Bearer once through its in-memory refresh credentials; when that
	// fails it reports ErrAuthExpired for the operation only, keeps the owner
	// and its forward mappings alive, and reports the link as degraded. A
	// later CLI hot-swap restores the session without rebuilding immediately.
	t.Run("auth expired and recovered", func(t *testing.T) {
		js := newFakeJS(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
		countPath := filepath.Join(t.TempDir(), "exec-count")
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=ok"})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "ok" {
			t.Fatalf("exec = %q, %v", out, werr)
		}

		// A healthy operation performs no asset API request. Break the link so
		// the next operation has to validate and rebuild it.
		if got := js.assetAttemptsCount(); got != 2 {
			t.Fatalf("healthy open asset attempts = %d, want startup's 2", got)
		}
		breakFakeLink(t, ctx, client)

		// Bearer expiry triggers one bounded API refresh and one REST retry.
		js.expireBearer()
		assetReqs, tokenReqs, loginReqs := js.counts()
		apiLogins, formLogins := js.loginCounts()
		attempts := js.assetAttemptsCount()
		op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "count=" + countPath + ";out=recovered"})
		if err != nil {
			t.Fatalf("open after bearer expiry: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "recovered" {
			t.Fatalf("exec after auto renewal = %q, %v", out, werr)
		}
		if data, err := os.ReadFile(countPath); err != nil || string(data) != "x\n" {
			t.Fatalf("command executions after auto renewal = %q, %v; want exactly one", data, err)
		}
		if got := js.assetAttemptsCount(); got != attempts+3 {
			t.Fatalf("asset attempts = %d, want %d (401 + retried search + detail)", got, attempts+3)
		}
		assetReqs2, tokenReqs2, loginReqs2 := js.counts()
		if assetReqs2 != assetReqs+2 || tokenReqs2 != tokenReqs || loginReqs2 != loginReqs+1 {
			t.Fatalf("request counts asset=%d token=%d login=%d, want asset=%d token=%d login=%d",
				assetReqs2, tokenReqs2, loginReqs2, assetReqs+2, tokenReqs, loginReqs+1)
		}
		if api, form := js.loginCounts(); api != apiLogins+1 || form != formLogins || form != 0 {
			t.Fatalf("login counts api=%d form=%d, want api=%d form=0", api, form, apiLogins+1)
		}
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after auto renewal: %v", err)
		}
		if status.Auth != AuthValid || status.State != StateReady || status.Link != LinkUp {
			t.Fatalf("status after auto renewal = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
		}

		// A second expiry recovers again: nothing was latched.
		breakFakeLink(t, ctx, client)
		js.expireBearer()
		apiLogins, _ = js.loginCounts()
		op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=again"})
		if err != nil {
			t.Fatalf("open after second expiry: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "again" {
			t.Fatalf("exec after second auto renewal = %q, %v", out, werr)
		}
		if api, form := js.loginCounts(); api != apiLogins+1 || form != 0 {
			t.Fatalf("second renewal login counts api=%d form=%d, want api=%d form=0", api, form, apiLogins+1)
		}

		// Failed renewal during a rebuild leaves the link degraded and records
		// the authentication diagnostic. Forward management is not rejected and
		// the next operation still attempts the JumpServer API instead of
		// short-circuiting locally.
		breakFakeLink(t, ctx, client)
		js.expireBearer()
		js.set(func(f *fakeJS) { f.signInReject = true })
		beforeAttempts := js.assetAttemptsCount()
		beforeReqs, _, _ := js.counts()
		beforeAPI, _ := js.loginCounts()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("open with rejected renewal error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != beforeAttempts+1 {
			t.Fatalf("asset attempts after rejected renewal = %d, want %d", got, beforeAttempts+1)
		}
		if got, _, _ := js.counts(); got != beforeReqs {
			t.Fatalf("successful asset requests after rejected renewal = %d, want %d", got, beforeReqs)
		}
		if api, form := js.loginCounts(); api != beforeAPI+1 || form != 0 {
			t.Fatalf("rejected renewal login counts api=%d form=%d, want api=%d form=0", api, form, beforeAPI+1)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after failed renewal: %v", err)
		}
		if status.Auth != AuthExpired || status.State != StateDegraded || status.Link != LinkDown {
			t.Fatalf("status after failed renewal = state %s link %s auth %s, want degraded/down/expired", status.State, status.Link, status.Auth)
		}
		mappings, err := client.ForwardAdd(ctx, []ForwardSpec{{LocalPort: 0, TargetHost: "127.0.0.1", TargetPort: 9}})
		if err != nil || len(mappings) != 1 {
			t.Fatalf("ForwardAdd while auth failed = %+v, %v", mappings, err)
		}
		if _, err := client.ForwardRemove(ctx, []string{mappings[0].ID}, false); err != nil {
			t.Fatalf("ForwardRemove: %v", err)
		}
		attempts = js.assetAttemptsCount()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("second open after failed renewal error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("second open asset attempts = %d, want %d", got, attempts+1)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after second failure: %v", err)
		}
		if status.Auth != AuthExpired || status.State != StateDegraded || status.Link != LinkDown {
			t.Fatalf("status after second failure = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
		}

		// A CLI hot-swap restores the session even while API login is
		// rejected (for example while an interactive MFA prompt is needed). It
		// validates the replacement but does not rebuild the link by itself.
		if err := client.RenewSession(ctx, js.freshState()); err != nil {
			t.Fatalf("RenewSession: %v", err)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after renew: %v", err)
		}
		if status.Auth != AuthValid || status.State != StateDegraded || status.Link != LinkDown {
			t.Fatalf("status after renew = %s/%s/%s, want degraded/down/valid", status.State, status.Link, status.Auth)
		}
		// The next operation validates the swapped session, rebuilds the link
		// and succeeds.
		op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=swapped"})
		if err != nil {
			t.Fatalf("open after RenewSession: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "swapped" {
			t.Fatalf("exec after RenewSession = %q, %v", out, werr)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after swapped open: %v", err)
		}
		if status.Auth != AuthValid || status.State != StateReady || status.Link != LinkUp {
			t.Fatalf("status after swapped open = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
		}
	})

	// Identity change: resolved asset ID differs from the bound identity. It is
	// detected when a rebuild revalidates the bound asset.
	t.Run("asset id changed", func(t *testing.T) {
		js := newFakeJS(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
		breakFakeLink(t, ctx, client)
		js.set(func(f *fakeJS) { f.assetID = "asset-2" })
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrIdentityChanged) {
			t.Fatalf("open error = %v, want ErrIdentityChanged", err)
		}
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.Auth != AuthValid || status.State != StateDegraded || status.Link != LinkDown || status.ActiveOps != 0 {
			t.Fatalf("status after identity change = %+v", status)
		}
		// The failed open did not start an operation.
		js.set(func(f *fakeJS) { f.assetID = "asset-1" })
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=back"})
		if err != nil {
			t.Fatalf("open after restoring identity: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "back" {
			t.Fatalf("exec = %q, %v", out, werr)
		}
		if status, err := client.Status(ctx); err != nil {
			t.Fatalf("Status after restored identity: %v", err)
		} else if status.State != StateReady || status.Link != LinkUp {
			t.Fatalf("status after restored identity = %s/%s, want ready/up", status.State, status.Link)
		}
	})

	// Asset no longer resolvable when a rebuild needs to validate it.
	t.Run("asset not found", func(t *testing.T) {
		js := newFakeJS(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
		breakFakeLink(t, ctx, client)
		js.set(func(f *fakeJS) { f.notFound = true })
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAssetNotFound) {
			t.Fatalf("open error = %v, want ErrAssetNotFound", err)
		}
	})
}

func TestHealthyOperationsDoNotRevalidate(t *testing.T) {
	js := newFakeJS(t)
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	// Startup validates the asset once (search + detail). After that, every
	// command reusing this healthy tunnel is pure data-plane traffic.
	if got := js.assetAttemptsCount(); got != 2 {
		t.Fatalf("startup asset attempts = %d, want 2", got)
	}
	attempts := js.assetAttemptsCount()
	reqs, tokens, logins := js.counts()
	apiBefore, formBefore := js.loginCounts()
	js.set(func(f *fakeJS) { f.assetID = "asset-2" })

	operations := []struct {
		name string
		spec OperationSpec
		out  string
	}{
		{"exec", OperationSpec{Kind: OpExec, Command: "out=exec"}, "exec"},
		{"pty", OperationSpec{Kind: OpPTY, Command: "out=pty", Term: "xterm", Cols: 80, Rows: 24}, "pty"},
		{"sftp", OperationSpec{Kind: OpSFTP, Command: "out=sftp"}, "sftp"},
		{"stdio", OperationSpec{Kind: OpStdio, Command: "out=stdio"}, "stdio"},
	}
	for _, tc := range operations {
		op, err := client.Open(ctx, tc.spec)
		if err != nil {
			t.Fatalf("open %s on healthy link: %v", tc.name, err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != tc.out {
			t.Fatalf("%s on healthy link = %q, %v", tc.name, out, werr)
		}
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("healthy operations made %d asset API attempts, want 0", got-attempts)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqs || gotTok != tokens || gotLogin != logins {
		t.Fatalf("healthy operations API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != formBefore {
		t.Fatalf("healthy operations login counts api=%d form=%d, want unchanged", api, form)
	}
	if status, err := client.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("status after healthy operations = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}

	// The revoked identity is only observed when the link must be established
	// again. A rebuild validates once and refuses before starting the command.
	breakFakeLink(t, ctx, client)
	attempts = js.assetAttemptsCount()
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("rebuild open error = %v, want ErrIdentityChanged", err)
	}
	if got := js.assetAttemptsCount(); got != attempts+2 {
		t.Fatalf("rebuild asset attempts = %d, want %d (search + detail)", got, attempts+2)
	}
	js.set(func(f *fakeJS) { f.assetID = "asset-1" })
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=rebuilt"})
	if err != nil {
		t.Fatalf("open after restoring identity: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "rebuilt" {
		t.Fatalf("rebuilt exec = %q, %v", out, werr)
	}
}

func TestHelperDeathDegradedAndReensure(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	before, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if before.Helper.ServePID == 0 {
		t.Fatal("helper serve pid missing before death")
	}

	// The operation marks the fake helper dead and fails.
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "die"})
	if err != nil {
		t.Fatalf("open die: %v", err)
	}
	_, _, _, werr := collectOp(t, op)
	if !errors.Is(werr, ErrHelper) {
		t.Fatalf("die operation error = %v, want ErrHelper", werr)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after death: %v", err)
	}
	if status.State != StateDegraded || status.Link != LinkDown {
		t.Fatalf("state after helper death = %s/%s, want degraded/down", status.State, status.Link)
	}
	if status.Helper.ServePID != 0 || status.Helper.ServePort != 0 {
		t.Fatalf("dead helper endpoint = %d/%d, want 0/0", status.Helper.ServePID, status.Helper.ServePort)
	}
	if status.Helper.BuildInfo != testBuildA || len(status.Capabilities) == 0 {
		t.Fatalf("last helper identity lost: %+v caps=%v", status.Helper, status.Capabilities)
	}

	// A new operation re-establishes the link once before starting and works.
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=back"})
	if err != nil {
		t.Fatalf("open after helper death: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "back" {
		t.Fatalf("exec after re-ensure = %q, %v", out, werr)
	}
	after, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after re-ensure: %v", err)
	}
	if after.State != StateReady || after.Link != LinkUp {
		t.Fatalf("state after re-ensure = %s/%s", after.State, after.Link)
	}
	if after.Helper.ServePID == 0 || after.Helper.ServePID == before.Helper.ServePID {
		t.Fatalf("serve pid did not change: before=%d after=%d", before.Helper.ServePID, after.Helper.ServePID)
	}
}

func TestDownAbortsActiveOperations(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "down")
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "mark=" + marker + ";hold"})
	if err != nil {
		t.Fatalf("open hold: %v", err)
	}
	waitFor(t, 5*time.Second, "start marker", func() bool { return fileExists(marker + ".started") })
	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("Down: %v", err)
	}
	waitFor(t, 5*time.Second, "operation stop marker after down", func() bool { return fileExists(marker + ".stopped") })
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, werr := op.Wait(waitCtx)
	cancel()
	if !errors.Is(werr, ErrUnavailable) && !errors.Is(werr, ErrCancelled) {
		t.Fatalf("active operation after Down error = %v, want ErrUnavailable or ErrCancelled", werr)
	}
	_ = op.Close()
	if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find after Down = %v, want ErrNotFound", err)
	}
}

func TestIdleTimeoutStatusDoesNotReset(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	req.IdleTimeout = 800 * time.Millisecond
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	query := queryFor(req, testBuildA)
	time.Sleep(500 * time.Millisecond) // past half the idle window
	if st, err := client.Status(ctx); err != nil {
		t.Fatalf("Status at 500ms: %v", err)
	} else if st.State != StateReady {
		t.Fatalf("state at 500ms = %s", st.State)
	}
	if _, err := mgr.Find(ctx, query); err != nil {
		t.Fatalf("Find at 500ms: %v", err)
	}
	// If Status/Find reset the idle timer, the owner would live until ~1.3s.
	// Without resetting it must be gone by ~800ms plus scheduling jitter.
	time.Sleep(550 * time.Millisecond) // t ~= 1050ms
	if _, err := mgr.Find(ctx, query); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find at 1050ms error = %v, want ErrNotFound (idle timeout should have fired at 800ms)", err)
	}
	if _, err := os.Lstat(client.SocketPath()); !os.IsNotExist(err) {
		t.Fatalf("socket remains after idle shutdown: %v", err)
	}
	// The lock is released; a new owner can start.
	req2 := startRequest(js, "")
	client2, err := mgr.Start(ctx, req2)
	if err != nil {
		t.Fatalf("Start after idle shutdown: %v", err)
	}
	_ = mgr.Down(ctx, queryFor(req2, testBuildA))
	_ = client2
}

func TestActiveOperationsKeepOwnerAlive(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	req.IdleTimeout = 300 * time.Millisecond
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "hold"})
	if err != nil {
		t.Fatalf("open hold: %v", err)
	}
	time.Sleep(700 * time.Millisecond) // far longer than the idle timeout
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status while active: %v", err)
	}
	if status.State != StateReady || status.ActiveOps != 1 || status.ActiveByKind["exec"] != 1 {
		t.Fatalf("status while active = %+v", status)
	}
	op.Cancel()
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if _, werr := op.Wait(waitCtx); !errors.Is(werr, ErrCancelled) {
		t.Fatalf("Wait after cancel = %v, want ErrCancelled", werr)
	}
	cancel()
	_ = op.Close()
	// After the last operation finishes, the idle clock restarts and the
	// owner exits.
	waitFor(t, 4*time.Second, "owner to exit after idle window", func() bool {
		_, err := mgr.Find(ctx, queryFor(req, testBuildA))
		return errors.Is(err, ErrNotFound)
	})
}

func TestFailedOpenDoesNotResetIdle(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	req.IdleTimeout = 800 * time.Millisecond
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Break the link so the later open has to revalidate before rebuilding.
	breakFakeLink(t, ctx, client)
	time.Sleep(500 * time.Millisecond)
	js.set(func(f *fakeJS) { f.assetID = "asset-2" })
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("open error = %v, want ErrIdentityChanged", err)
	}
	// A failed open must not reset the idle clock: gone by ~800ms, not ~1.3s.
	time.Sleep(550 * time.Millisecond)
	if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner still alive after failed open past idle window: %v", err)
	}
}

func TestIncompatibleOwnerNeverTakenOver(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgrA := newTestManager(t, dir, testBuildA)
	mgrB := newTestManager(t, dir, testBuildB)
	ctx := context.Background()
	reqA := startRequest(js, "")
	reqA.BuildInfo = testBuildA
	reqB := startRequest(js, "")
	reqB.BuildInfo = testBuildB

	clientA, err := mgrA.Start(ctx, reqA)
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}
	t.Cleanup(func() { _ = mgrA.Down(context.Background(), queryFor(reqA, testBuildA)) })
	statusA, err := clientA.Status(ctx)
	if err != nil {
		t.Fatalf("status A: %v", err)
	}

	// Find from build B must not return the incompatible owner.
	queryB := queryFor(reqB, testBuildB)
	_, err = mgrB.Find(ctx, queryB)
	if !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Find from incompatible build error = %v, want ErrIncompatible", err)
	}
	if msg := err.Error(); !strings.Contains(msg, testBuildA.String()) || !strings.Contains(msg, testBuildB.String()) {
		t.Fatalf("incompatible error does not expose both builds: %s", msg)
	}

	// Status from build B is still readable, marked incompatible.
	statusB, err := mgrB.Status(ctx, queryB)
	if err != nil {
		t.Fatalf("Status from incompatible build: %v", err)
	}
	if statusB.Compatible || statusB.Daemon != testBuildA {
		t.Fatalf("status from B = compatible:%v daemon:%s", statusB.Compatible, statusB.Daemon)
	}
	// List from both perspectives.
	listB, err := mgrB.List(ctx)
	if err != nil || len(listB) != 1 || listB[0].Compatible {
		t.Fatalf("List B = %+v, %v", listB, err)
	}
	listA, err := mgrA.List(ctx)
	if err != nil || len(listA) != 1 || !listA[0].Compatible {
		t.Fatalf("List A = %+v, %v", listA, err)
	}

	// Start from build B for the same target must fail, not take over.
	if _, err := mgrB.Start(ctx, reqB); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Start from incompatible build error = %v, want ErrIncompatible", err)
	}
	// The original owner is untouched: same PID, only one owner.
	still, err := mgrA.Status(ctx, queryFor(reqA, testBuildA))
	if err != nil {
		t.Fatalf("status A after B Start attempt: %v", err)
	}
	if still.PID != statusA.PID {
		t.Fatalf("owner PID changed from %d to %d", statusA.PID, still.PID)
	}
	if list, _ := mgrA.List(ctx); len(list) != 1 {
		t.Fatalf("owner count after failed takeover = %d, want 1", len(list))
	}

	// Explicit Down from an incompatible build is allowed for cleanup.
	if err := mgrB.Down(ctx, queryB); err != nil {
		t.Fatalf("Down from incompatible build: %v", err)
	}
	if _, err := mgrA.Find(ctx, queryFor(reqA, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner still present after Down: %v", err)
	}

	// Now build B can create its own owner.
	clientB, err := mgrB.Start(ctx, reqB)
	if err != nil {
		t.Fatalf("Start B after Down: %v", err)
	}
	stB, err := clientB.Status(ctx)
	if err != nil {
		t.Fatalf("status B: %v", err)
	}
	if stB.Daemon != testBuildB || !stB.Compatible {
		t.Fatalf("owner B status = %+v", stB)
	}
	if err := mgrB.Down(ctx, queryB); err != nil {
		t.Fatalf("Down B: %v", err)
	}

	// A bare development build cannot establish identity.
	dev := buildinfo.Info{Version: "dev"}
	mgrDev := newTestManager(t, dir, dev)
	reqDev := startRequest(js, "")
	reqDev.BuildInfo = dev
	if _, err := mgrDev.Start(ctx, reqDev); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Start with bare dev build error = %v, want ErrIncompatible", err)
	}
	if _, err := mgrDev.Find(ctx, Query{Server: reqA.Target.Server, AssetName: reqA.Target.AssetName, BuildInfo: dev}); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Find with bare dev build error = %v, want ErrIncompatible", err)
	}
}

func TestConcurrentStartCreatesOneOwner(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	ctx := context.Background()
	req := startRequest(js, "")
	query := queryFor(req, testBuildA)
	const n = 5
	start := make(chan struct{})
	type result struct {
		client *Client
		err    error
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		mgr := newTestManager(t, dir, testBuildA)
		wg.Add(1)
		go func(i int, mgr *Manager) {
			defer wg.Done()
			<-start
			client, err := mgr.Start(ctx, req)
			results[i] = result{client: client, err: err}
		}(i, mgr)
	}
	close(start)
	wg.Wait()
	pid := 0
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("concurrent Start %d: %v", i, r.err)
		}
		st, err := r.client.Status(ctx)
		if err != nil {
			t.Fatalf("status from client %d: %v", i, err)
		}
		if pid == 0 {
			pid = st.PID
		} else if st.PID != pid {
			t.Fatalf("client %d sees pid %d, want shared pid %d", i, st.PID, pid)
		}
	}
	list, err := newTestManager(t, dir, testBuildA).List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("owners after concurrent start = %d, %v", len(list), err)
	}
	if err := newTestManager(t, dir, testBuildA).Down(ctx, query); err != nil {
		t.Fatalf("Down: %v", err)
	}
}

func TestFindAndDownAmbiguityAcrossAccounts(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	reqUser := startRequest(js, "@USER")
	reqRoot := startRequest(js, "root")
	c1, err := mgr.Start(ctx, reqUser)
	if err != nil {
		t.Fatalf("Start @USER: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(reqUser, testBuildA)) })
	c2, err := mgr.Start(ctx, reqRoot)
	if err != nil {
		t.Fatalf("Start root: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(reqRoot, testBuildA)) })
	if c1.SocketPath() == c2.SocketPath() {
		t.Fatal("different accounts share one owner socket")
	}

	// Empty account matches both: ambiguity for Find, Status and Down.
	ambiguous := Query{Server: reqUser.Target.Server, AssetName: "example-asset", BuildInfo: testBuildA, ProtocolVersion: ProtocolVersion}
	if _, err := mgr.Find(ctx, ambiguous); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("Find ambiguous error = %v, want ErrAmbiguous", err)
	}
	if _, err := mgr.Status(ctx, ambiguous); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("Status ambiguous error = %v, want ErrAmbiguous", err)
	}
	if err := mgr.Down(ctx, ambiguous); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("Down ambiguous error = %v, want ErrAmbiguous", err)
	}

	// Narrowing by account selects each owner.
	foundRoot, err := mgr.Find(ctx, queryFor(reqRoot, testBuildA))
	if err != nil {
		t.Fatalf("Find root: %v", err)
	}
	if foundRoot.Target().Account != "root" || foundRoot.SocketPath() != c2.SocketPath() {
		t.Fatalf("Find root selected %+v", foundRoot.Target())
	}
	if err := mgr.Down(ctx, queryFor(reqUser, testBuildA)); err != nil {
		t.Fatalf("Down @USER: %v", err)
	}
	// root remains.
	if st, err := mgr.Status(ctx, queryFor(reqRoot, testBuildA)); err != nil || st.ActiveOps != 0 {
		t.Fatalf("root owner after killing @USER: %+v, %v", st, err)
	}
	if _, err := mgr.Find(ctx, queryFor(reqUser, testBuildA)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find @USER after Down = %v, want ErrNotFound", err)
	}
	if err := mgr.Down(ctx, queryFor(reqRoot, testBuildA)); err != nil {
		t.Fatalf("Down root: %v", err)
	}
}

func TestStaleSocketCleanupOnlyOwned(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	old, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	sockPath := client.SocketPath()

	// Abruptly kill the daemon: it cannot clean up its socket or lock.
	proc, err := os.FindProcess(old.PID)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill daemon: %v", err)
	}
	waitFor(t, 5*time.Second, "daemon process to die", func() bool {
		_, err := mgr.Find(ctx, queryFor(req, testBuildA))
		return errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnavailable)
	})
	// The stale socket file remains.
	if _, err := os.Lstat(sockPath); err != nil {
		t.Fatalf("expected stale socket to remain after SIGKILL: %v", err)
	}

	// Foreign entries in the runtime directory must be ignored and untouched.
	foreign := filepath.Join(dir, "t-foreign.sock")
	if err := os.WriteFile(foreign, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "t-evil.sock")
	if err := os.Symlink(foreign, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.List(ctx); err != nil {
		t.Fatalf("List with foreign entries: %v", err)
	}

	// Starting again removes the owned stale socket and binds a new owner.
	client2, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start over stale socket: %v", err)
	}
	newStatus, err := client2.Status(ctx)
	if err != nil {
		t.Fatalf("Status of new owner: %v", err)
	}
	if newStatus.PID == old.PID {
		t.Fatalf("new owner reused dead pid %d", old.PID)
	}
	// Foreign entries survive cleanup.
	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if _, err := os.Lstat(foreign); err != nil {
		t.Fatalf("foreign entry removed: %v", err)
	}
	if _, err := os.Lstat(symlink); err != nil {
		t.Fatalf("symlink entry removed: %v", err)
	}
	if _, err := os.Lstat(client2.SocketPath()); !os.IsNotExist(err) {
		t.Fatalf("own socket not removed after Down: %v", err)
	}
}

func TestStartupFailuresLeaveNoOwner(t *testing.T) {
	ctx := context.Background()

	t.Run("identity mismatch at startup", func(t *testing.T) {
		js := newFakeJS(t)
		js.set(func(f *fakeJS) { f.assetID = "asset-other" })
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		if _, err := mgr.Start(ctx, req); !errors.Is(err, ErrIdentityChanged) {
			t.Fatalf("Start with changed asset error = %v, want ErrIdentityChanged", err)
		}
		if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed startup left an owner: %v", err)
		}
		// Fixing the identity lets startup succeed (no leftover lock).
		js.set(func(f *fakeJS) { f.assetID = "asset-1" })
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start after fix: %v", err)
		}
		_ = mgr.Down(ctx, queryFor(req, testBuildA))
		_ = client
	})

	t.Run("auth expired at startup without refresh credentials", func(t *testing.T) {
		js := newFakeJS(t)
		js.expireBearer()
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		req.SessionState.Username = ""
		req.SessionState.Password = ""
		if _, err := mgr.Start(ctx, req); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("Start with expired auth error = %v, want ErrAuthExpired", err)
		}
		if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed startup left an owner: %v", err)
		}
		if api, form := js.loginCounts(); api != 0 || form != 0 {
			t.Fatalf("startup without refresh credentials attempted logins api=%d form=%d, want 0/0", api, form)
		}
	})

	t.Run("auth expired at startup with interactive MFA required", func(t *testing.T) {
		js := newFakeJS(t)
		js.expireBearer()
		js.set(func(f *fakeJS) { f.mfaRequired = true })
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		if _, err := mgr.Start(ctx, req); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("Start with MFA-required renewal error = %v, want ErrAuthExpired", err)
		}
		if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed startup left an owner: %v", err)
		}
		if api, form := js.loginCounts(); api != 1 || form != 0 {
			t.Fatalf("startup with MFA required logins api=%d form=%d, want 1/0", api, form)
		}
		// Allowing MFA-free login lets a fresh owner start afterwards: the
		// startup failure was not latched in any runtime state.
		js.set(func(f *fakeJS) { f.mfaRequired = false })
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start after allowing renewal: %v", err)
		}
		_ = mgr.Down(ctx, queryFor(req, testBuildA))
		_ = client
	})

	t.Run("ensure failure", func(t *testing.T) {
		js := newFakeJS(t)
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		req := startRequest(js, "")
		req.Helper.Command = "fail-ensure"
		if _, err := mgr.Start(ctx, req); !errors.Is(err, ErrHelper) {
			t.Fatalf("Start with failing helper error = %v, want ErrHelper", err)
		}
		req.Helper.Command = "fake"
		client, err := mgr.Start(ctx, req)
		if err != nil {
			t.Fatalf("Start after ensure failure: %v", err)
		}
		_ = mgr.Down(ctx, queryFor(req, testBuildA))
		_ = client
	})

	t.Run("invalid helper configuration", func(t *testing.T) {
		js := newFakeJS(t)
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		bad := []func(*HelperConfig){
			func(h *HelperConfig) { h.Command = "" },
			func(h *HelperConfig) { h.BuildInfo = buildinfo.Info{Version: "dev"} },
			func(h *HelperConfig) { h.Protocol = 0 },
		}
		for i, mutate := range bad {
			req := startRequest(js, "")
			mutate(&req.Helper)
			if _, err := mgr.Start(ctx, req); err == nil {
				t.Errorf("invalid helper config %d accepted", i)
			}
		}
		if _, err := mgr.Find(ctx, queryFor(startRequest(js, ""), testBuildA)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("invalid starts left an owner: %v", err)
		}
	})

	t.Run("missing owner operations", func(t *testing.T) {
		js := newFakeJS(t)
		dir := shortRuntimeDir(t)
		mgr := newTestManager(t, dir, testBuildA)
		query := queryFor(startRequest(js, ""), testBuildA)
		if _, err := mgr.Find(ctx, query); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Find on empty dir = %v, want ErrNotFound", err)
		}
		if _, err := mgr.Status(ctx, query); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Status on empty dir = %v, want ErrNotFound", err)
		}
		if err := mgr.Down(ctx, query); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Down on empty dir = %v, want ErrNotFound", err)
		}
		if list, err := mgr.List(ctx); err != nil || len(list) != 0 {
			t.Fatalf("List on empty dir = %v, %v", list, err)
		}
	})

	t.Run("runtime dir symlink rejected", func(t *testing.T) {
		js := newFakeJS(t)
		base := shortRuntimeDir(t)
		real := filepath.Join(base, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		mgr := newTestManager(t, link, testBuildA)
		if _, err := mgr.Start(ctx, startRequest(js, "")); err == nil {
			t.Fatal("Start accepted a symlinked runtime directory")
		}
	})
}

func TestLargeStreamsBackpressureAndFlowControl(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	// Large stdout (> several frame/window sizes) must arrive complete and
	// in order.
	const outSize = 600 * 1024
	large := strings.Repeat("0123456789abcdef", outSize/16)
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=" + large + ";exit=3"})
	if err != nil {
		t.Fatalf("open large exec: %v", err)
	}
	out, errOut, status, werr := collectOp(t, op)
	if werr != nil || errOut != "" || status.Code != 3 {
		t.Fatalf("large exec result: len=%d stderr=%q status=%+v err=%v", len(out), errOut, status, werr)
	}
	if out != large {
		sumWant := sha256.Sum256([]byte(large))
		sumGot := sha256.Sum256([]byte(out))
		t.Fatalf("large stdout mismatch: got %d bytes sha=%s, want %d bytes sha=%s",
			len(out), hex.EncodeToString(sumGot[:]), len(large), hex.EncodeToString(sumWant[:]))
	}

	// Large stdin (> stdin flow-control window) must be echoed completely
	// while stdout is consumed concurrently. This exercises credit-based
	// backpressure in both directions.
	input := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz012345"), 40*1024) // 1.25 MiB
	op, err = client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "cat"})
	if err != nil {
		t.Fatalf("open large stdio: %v", err)
	}
	writeErr := make(chan error, 1)
	go func() {
		_, werr := op.Stdin().Write(input)
		if werr == nil {
			werr = op.Stdin().Close()
		}
		writeErr <- werr
	}()
	var got bytes.Buffer
	readDone := make(chan error, 1)
	go func() {
		_, rerr := io.Copy(&got, op.Stdout())
		readDone <- rerr
	}()
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	status, werr = op.Wait(waitCtx)
	cancel()
	if werr != nil || status.Code != 0 {
		t.Fatalf("large stdio Wait = %+v, %v", status, werr)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("large stdin write: %v", err)
	}
	if err := <-readDone; err != nil {
		t.Fatalf("large stdout read: %v", err)
	}
	if !bytes.Equal(got.Bytes(), input) {
		t.Fatalf("large stdio echo mismatch: got %d bytes, want %d", got.Len(), len(input))
	}
	_ = op.Close()
}

func TestDisableIdleNeverExpires(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()

	// DisableIdle=true: even a tiny explicit timeout is ignored, and a zero
	// timeout means "never expire" rather than the 30-minute default.
	req := startRequest(js, "")
	req.DisableIdle = true
	req.IdleTimeout = 150 * time.Millisecond
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start with disabled idle: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.IdleDisabled || status.IdleTimeout != 0 {
		t.Fatalf("idle status = disabled:%v timeout:%v, want true/0", status.IdleDisabled, status.IdleTimeout)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := mgr.Find(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("owner with disabled idle expired: %v", err)
	}
	if err := mgr.Down(ctx, queryFor(req, testBuildA)); err != nil {
		t.Fatalf("Down: %v", err)
	}

	// Zero IdleTimeout with DisableIdle=false selects the 30-minute default.
	req2 := startRequest(js, "")
	req2.IdleTimeout = 0
	req2.DisableIdle = false
	client2, err := mgr.Start(ctx, req2)
	if err != nil {
		t.Fatalf("Start with default idle: %v", err)
	}
	st2, err := client2.Status(ctx)
	if err != nil {
		t.Fatalf("Status default idle: %v", err)
	}
	if st2.IdleDisabled || st2.IdleTimeout != DefaultIdleTimeout {
		t.Fatalf("default idle = disabled:%v timeout:%v, want false/%v", st2.IdleDisabled, st2.IdleTimeout, DefaultIdleTimeout)
	}
	if err := mgr.Down(ctx, queryFor(req2, testBuildA)); err != nil {
		t.Fatalf("Down default idle: %v", err)
	}
}
