//go:build linux || darwin

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// startAuthTestOwner starts an owner for js in a private runtime directory and
// registers cleanup. mutate may adjust the handed session state.
func startAuthTestOwner(t *testing.T, js *fakeJS, mutate func(*jumpserver.SessionState)) (*Manager, *Client, StartRequest, context.Context) {
	t.Helper()
	ctx := context.Background()
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	req := startRequest(js, "")
	if mutate != nil {
		mutate(&req.SessionState)
	}
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })
	return mgr, client, req, ctx
}

func TestClientOpenRenewsSessionThroughCallback(t *testing.T) {
	ctx := context.Background()
	js := newFakeJS(t)
	mgr := newTestManager(t, shortRuntimeDir(t), testBuildA)
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	baseline, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if baseline.State != StateReady || baseline.Auth != AuthValid {
		t.Fatalf("baseline status = %s/%s, want ready/valid", baseline.State, baseline.Auth)
	}

	host, targetPort := startTCPEchoServer(t)
	mappings, err := client.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil || len(mappings) != 1 {
		t.Fatalf("ForwardAdd: %+v, %v", mappings, err)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("baseline forward: %v", err)
	}

	// An expired API session only matters when the asset link must be rebuilt.
	breakFakeLink(t, ctx, client)

	// The owner's in-memory renewal fails (for example an interactive MFA
	// prompt would be required); the operation reports ErrAuthExpired.
	js.expireBearer()
	js.set(func(f *fakeJS) { f.signInReject = true })
	attempts := js.assetAttemptsCount()
	apiBefore, formBefore := js.loginCounts()
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("open before renewal error = %v, want ErrAuthExpired", err)
	}
	if got := js.assetAttemptsCount(); got != attempts+1 {
		t.Fatalf("asset attempts = %d, want %d", got, attempts+1)
	}
	if api, form := js.loginCounts(); api != apiBefore+1 || form != formBefore || form != 0 {
		t.Fatalf("owner login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after failure: %v", err)
	}
	if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired || status.PID != baseline.PID {
		t.Fatalf("status after failure = %+v, want degraded/down/expired with same pid", status)
	}
	list, err := client.ForwardList(ctx)
	if err != nil || len(list) != 1 || list[0].ID != mappings[0].ID {
		t.Fatalf("forward mappings after failure = %+v, %v", list, err)
	}

	// The CLI callback performs a fresh login and hot-swaps the session. Open
	// retries the pre-start link rebuild and open request once.
	renewCalls := 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		renewCalls++
		if renewCalls > 1 {
			return jumpserver.SessionState{}, errors.New("renew callback invoked more than once")
		}
		return js.freshState(), nil
	}
	countPath := filepath.Join(t.TempDir(), "renew-exec-count")
	attempts = js.assetAttemptsCount()
	assetReqs, tokenReqs, _ := js.counts()
	apiBefore, formBefore = js.loginCounts()
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "count=" + countPath + ";out=after-renew"})
	if err != nil {
		t.Fatalf("open with RenewSessionState: %v", err)
	}
	out, _, exit, werr := collectOp(t, op)
	if werr != nil || exit.Code != 0 || out != "after-renew" {
		t.Fatalf("exec after hot-swap = %q/%+v/%v", out, exit, werr)
	}
	if renewCalls != 1 {
		t.Fatalf("renew callback calls = %d, want 1", renewCalls)
	}
	if data, err := os.ReadFile(countPath); err != nil || string(data) != "x\n" {
		t.Fatalf("command executions = %q, %v; want exactly one", data, err)
	}
	// The first open attempt still checks the old session (one rejected
	// request) because the link is down. RenewSession validates the replacement
	// with one asset revalidation, and the retried open revalidates again before
	// rebuilding the link, all without a new login.
	if got := js.assetAttemptsCount(); got != attempts+5 {
		t.Fatalf("asset attempts after hot-swap = %d, want %d", got, attempts+5)
	}
	assetReqs2, tokenReqs2, _ := js.counts()
	if assetReqs2 != assetReqs+4 || tokenReqs2 != tokenReqs {
		t.Fatalf("request counts asset=%d token=%d, want asset=%d token=%d", assetReqs2, tokenReqs2, assetReqs+4, tokenReqs)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != formBefore || form != 0 {
		t.Fatalf("login counts after hot-swap api=%d form=%d, want api=%d form=0", api, form, apiBefore)
	}

	status, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after hot-swap: %v", err)
	}
	if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid ||
		status.PID != baseline.PID || status.ForwardListeners != 1 || status.ForwardCount != 1 {
		t.Fatalf("status after hot-swap = %+v, want ready/up/valid, same owner and mapping", status)
	}
	// Forwarding, revalidation and link setup now use the swapped session.
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("forward after hot-swap: %v", err)
	}
	list, err = client.ForwardList(ctx)
	if err != nil || len(list) != 1 || list[0].ID != mappings[0].ID {
		t.Fatalf("forward mappings after hot-swap = %+v, %v", list, err)
	}
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=next"})
	if err != nil {
		t.Fatalf("open after hot-swap: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "next" {
		t.Fatalf("exec after hot-swap = %q, %v", out, werr)
	}
	if renewCalls != 1 {
		t.Fatalf("renew callback called %d times, want 1 (not called on healthy opens)", renewCalls)
	}
	status, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after next open: %v", err)
	}
	if status.Auth != AuthValid || status.State != StateReady || status.PID != baseline.PID {
		t.Fatalf("status after next open = %s/%s pid=%d, want ready/valid pid=%d", status.State, status.Auth, status.PID, baseline.PID)
	}
	// The rebuilt link is healthy: reusing it makes no asset API, token or
	// login calls and never invokes the renewal callback again.
	attemptsAfterSwap := js.assetAttemptsCount()
	reqsAfterSwap, tokensAfterSwap, loginsAfterSwap := js.counts()
	apiAfterSwap, formAfterSwap := js.loginCounts()
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=reused"})
	if err != nil {
		t.Fatalf("reused open: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "reused" {
		t.Fatalf("exec on reused link = %q, %v", out, werr)
	}
	if got := js.assetAttemptsCount(); got != attemptsAfterSwap {
		t.Fatalf("reused open made %d asset API attempts, want 0", got-attemptsAfterSwap)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqsAfterSwap || gotTok != tokensAfterSwap || gotLogin != loginsAfterSwap {
		t.Fatalf("reused open API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}
	if api, form := js.loginCounts(); api != apiAfterSwap || form != formAfterSwap {
		t.Fatalf("reused open login counts api=%d form=%d, want unchanged", api, form)
	}
	if renewCalls != 1 {
		t.Fatalf("renew callback called %d times on reused open, want 1", renewCalls)
	}
}

func TestRenewSessionValidationFailureKeepsOldSession(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)

	openOK := func(t *testing.T, want string) {
		t.Helper()
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=" + want})
		if err != nil {
			t.Fatalf("open %q: %v", want, err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != want {
			t.Fatalf("exec = %q, %v; want %q", out, werr, want)
		}
	}
	openOK(t, "old")

	// A replacement for a different server URL is rejected before any session
	// or network work.
	attempts := js.assetAttemptsCount()
	apiBefore, formBefore := js.loginCounts()
	badBase := js.sessionState()
	badBase.BaseURL = "https://other.example.invalid"
	if err := client.RenewSession(ctx, badBase); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("wrong base URL renew error = %v, want ErrIdentityChanged", err)
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("wrong base URL renew made %d asset attempts, want 0", got-attempts)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != formBefore {
		t.Fatalf("wrong base URL renew attempted logins api=%d form=%d", api, form)
	}
	openOK(t, "still-old")

	// An incomplete session state is rejected without replacing anything.
	attempts = js.assetAttemptsCount()
	invalid := js.sessionState()
	invalid.BearerToken = ""
	invalid.SessionID = ""
	if err := client.RenewSession(ctx, invalid); !errors.Is(err, ErrProtocol) {
		t.Fatalf("incomplete session renew error = %v, want ErrProtocol", err)
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("incomplete session renew made %d asset attempts, want 0", got-attempts)
	}
	openOK(t, "still-old-2")

	// A replacement whose revalidation fails (bad bearer and rejected login)
	// is rejected and never installed. The error must not echo any secret.
	badSession := js.sessionState()
	badSession.BearerToken = "bad-super-secret-bearer"
	badSession.Password = "super-secret-password"
	badSession.OTPSecret = "JBSWY3DPEHPK3PXP"
	attempts = js.assetAttemptsCount()
	apiBefore, formBefore = js.loginCounts()
	err := client.RenewSession(ctx, badSession)
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("rejected replacement error = %v, want ErrAuthExpired", err)
	}
	for _, secret := range []string{
		"bad-super-secret-bearer", "super-secret-password", "JBSWY3DPEHPK3PXP",
		fakeJSPassword, fakeJSBearer, "test-session-id", "test-csrf-token",
	} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("renew error leaked secret %q: %v", secret, err)
		}
	}
	if got := js.assetAttemptsCount(); got != attempts+1 {
		t.Fatalf("rejected replacement asset attempts = %d, want %d", got, attempts+1)
	}
	if api, form := js.loginCounts(); api != apiBefore+1 || form != formBefore || form != 0 {
		t.Fatalf("rejected replacement logins api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
	}
	openOK(t, "still-old-3")
	if status, err := client.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	} else if status.Auth != AuthValid || status.State != StateReady {
		t.Fatalf("status = %s/%s, want ready/valid after failed replacement", status.State, status.Auth)
	}

	// A replacement resolving a different asset identity is rejected too. Keep
	// only the old bearer valid so a (wrong) swap could not recover itself.
	js.set(func(f *fakeJS) { f.assetID = "asset-2" })
	err = client.RenewSession(ctx, js.freshState())
	if !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("identity-changing renew error = %v, want ErrIdentityChanged", err)
	}
	js.set(func(f *fakeJS) {
		f.assetID = "asset-1"
		f.validBearer = fakeJSBearer
		f.signInReject = true
	})
	openOK(t, "still-old-4")
	if status, err := client.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	} else if status.Auth != AuthValid || status.State != StateReady {
		t.Fatalf("status = %s/%s, want ready/valid", status.State, status.Auth)
	}
}

func TestClientOpenRenewCallbackFailureKeepsAuthExpired(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)

	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=ok"})
	if err != nil {
		t.Fatalf("baseline open: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "ok" {
		t.Fatalf("baseline exec = %q, %v", out, werr)
	}

	breakFakeLink(t, ctx, client)
	js.expireBearer()
	js.set(func(f *fakeJS) { f.signInReject = true })
	assertNoSecrets := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, secret := range []string{
			fakeJSPassword, fakeJSBearer, "test-session-id", "test-csrf-token", "super-secret-password",
		} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked %q: %v", secret, err)
			}
		}
	}

	// The renewal callback itself fails.
	called := 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		called++
		return jumpserver.SessionState{}, errors.New("interactive MFA prompt unavailable")
	}
	_, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"})
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("callback failure error = %v, want ErrAuthExpired", err)
	}
	assertNoSecrets(t, err)
	if called != 1 {
		t.Fatalf("callback calls = %d, want 1", called)
	}
	if status, serr := client.Status(ctx); serr != nil {
		t.Fatalf("Status: %v", serr)
	} else if status.Auth != AuthExpired || status.State != StateDegraded || status.Link != LinkDown {
		t.Fatalf("status after callback failure = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
	}

	// The callback returns a replacement that the owner rejects for a
	// mismatched server URL.
	called = 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		called++
		state := js.sessionState()
		state.BaseURL = "https://other.example.invalid"
		return state, nil
	}
	_, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"})
	if !errors.Is(err, ErrAuthExpired) || !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("mismatched replacement error = %v, want ErrAuthExpired and ErrIdentityChanged", err)
	}
	assertNoSecrets(t, err)
	if called != 1 {
		t.Fatalf("callback calls = %d, want 1", called)
	}

	// The callback returns an invalid session state; the owner rejects it and
	// the old (still expired) session remains.
	called = 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		called++
		state := js.sessionState()
		state.BearerToken = ""
		state.SessionID = ""
		state.Password = "super-secret-password"
		return state, nil
	}
	_, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"})
	if !errors.Is(err, ErrAuthExpired) || !errors.Is(err, ErrProtocol) {
		t.Fatalf("invalid replacement error = %v, want ErrAuthExpired and ErrProtocol", err)
	}
	assertNoSecrets(t, err)
	if called != 1 {
		t.Fatalf("callback calls = %d, want 1", called)
	}

	// A valid replacement recovers the owner and the retried open succeeds.
	called = 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		called++
		return js.freshState(), nil
	}
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=renewed"})
	if err != nil {
		t.Fatalf("open after valid renewal: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "renewed" {
		t.Fatalf("exec after valid renewal = %q, %v", out, werr)
	}
	if called != 1 {
		t.Fatalf("callback calls = %d, want 1", called)
	}
	if status, serr := client.Status(ctx); serr != nil {
		t.Fatalf("Status: %v", serr)
	} else if status.Auth != AuthValid || status.State != StateReady || status.Link != LinkUp {
		t.Fatalf("status after valid renewal = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}
	// Healthy operations never invoke the callback.
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=healthy"})
	if err != nil {
		t.Fatalf("healthy open: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "healthy" {
		t.Fatalf("healthy exec = %q, %v", out, werr)
	}
	if called != 1 {
		t.Fatalf("callback called %d times, want 1", called)
	}
}

func TestConcurrentOpenRenewalIsSingleFlight(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)
	// Leave the owner in its pending-refresh state first.
	breakFakeLink(t, ctx, client)
	js.expireBearer()
	js.set(func(f *fakeJS) { f.signInReject = true })
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("setup open error = %v, want ErrAuthExpired", err)
	}

	var mu sync.Mutex
	renewCalls := 0
	started := make(chan struct{})
	release := make(chan struct{})
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		mu.Lock()
		renewCalls++
		call := renewCalls
		mu.Unlock()
		if call == 1 {
			close(started)
			<-release
		}
		return js.freshState(), nil
	}

	const workers = 4
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=concurrent"})
			if err != nil {
				results <- err
				return
			}
			out, _, _, err := collectOp(t, op)
			if err == nil && out != "concurrent" {
				err = fmt.Errorf("output = %q, want concurrent", out)
			}
			results <- err
		}()
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("renew callback did not start")
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < workers; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent open %d: %v", i, err)
		}
	}
	mu.Lock()
	gotCalls := renewCalls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("renew callback calls = %d, want 1", gotCalls)
	}
}

func TestConcurrentFailedRebuildSharesValidation(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)
	breakFakeLink(t, ctx, client)
	js.expireBearer()
	js.set(func(f *fakeJS) {
		f.signInReject = true
		f.assetDelay = time.Second
	})
	attempts := js.assetAttemptsCount()
	apiBefore, formBefore := js.loginCounts()

	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=never"})
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("concurrent rebuild error = %v, want ErrAuthExpired", err)
		}
	}
	if got := js.assetAttemptsCount(); got != attempts+1 {
		t.Fatalf("concurrent failed rebuild made %d asset attempts, want 1 shared attempt", got-attempts)
	}
	if api, form := js.loginCounts(); api != apiBefore+1 || form != formBefore || form != 0 {
		t.Fatalf("concurrent failed rebuild login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
	}
	if status, err := client.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	} else if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired {
		t.Fatalf("status after concurrent failed rebuild = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
	}
}

func TestHealthyLinkIgnoresExpiredAPISession(t *testing.T) {
	js := newFakeJS(t)
	_, client, _, ctx := startAuthTestOwner(t, js, nil)

	op, err := client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "cat"})
	if err != nil {
		t.Fatalf("open stdio: %v", err)
	}
	defer op.Close()
	roundTrip := func(want string) {
		t.Helper()
		werr := make(chan error, 1)
		go func() {
			_, err := io.WriteString(op.Stdin(), want)
			werr <- err
		}()
		buf := make([]byte, len(want))
		rerr := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(op.Stdout(), buf)
			rerr <- err
		}()
		select {
		case err := <-werr:
			if err != nil {
				t.Fatalf("stdin write: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stdin write timed out")
		}
		select {
		case err := <-rerr:
			if err != nil {
				t.Fatalf("stdout read: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stdout read timed out")
		}
		if string(buf) != want {
			t.Fatalf("echo = %q, want %q", buf, want)
		}
	}
	roundTrip("hello")

	// The API bearer is now unusable, but the established SSH/helper link is
	// still healthy. New operations and the active stream are pure data-plane
	// traffic and must not consult JumpServer or fail with an auth error.
	js.expireBearer()
	js.set(func(f *fakeJS) { f.signInReject = true })
	attempts := js.assetAttemptsCount()
	reqs, tokens, logins := js.counts()
	apiLogins, formLogins := js.loginCounts()
	op2, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=still"})
	if err != nil {
		t.Fatalf("open on healthy link with expired API session: %v", err)
	}
	if out, _, _, werr := collectOp(t, op2); werr != nil || out != "still" {
		t.Fatalf("exec on healthy link = %q, %v", out, werr)
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("open on healthy link made %d asset API attempts, want 0", got-attempts)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqs || gotTok != tokens || gotLogin != logins {
		t.Fatalf("open on healthy link API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}
	if api, form := js.loginCounts(); api != apiLogins || form != formLogins {
		t.Fatalf("open on healthy link login counts api=%d form=%d, want unchanged", api, form)
	}
	// The daemon may still be finishing the short exec relay after the local
	// client has received its exit frame; wait for it to drain before checking
	// the active-operation projection.
	waitFor(t, 5*time.Second, "healthy exec operation to finish", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.ActiveOps == 1 && st.ActiveByKind["stdio"] == 1
	})
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("status = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}
	if status.ActiveOps != 1 || status.ActiveByKind["stdio"] != 1 {
		t.Fatalf("active operations = %d %v, want one stdio", status.ActiveOps, status.ActiveByKind)
	}
	roundTrip("after-auth-expiry")
	if err := op.Stdin().Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	exit, werr := op.Wait(waitCtx)
	cancel()
	if werr != nil || exit.Code != 0 {
		t.Fatalf("active stdio Wait = %+v, %v; want exit 0", exit, werr)
	}
	waitFor(t, 5*time.Second, "active stream to finish", func() bool {
		st, err := client.Status(ctx)
		return err == nil && st.ActiveOps == 0 && st.State == StateReady && st.Link == LinkUp
	})

	// A rebuild is different: it needs authentication and does validate the
	// asset again, so the unrecoverable rejection is reported there.
	breakFakeLink(t, ctx, client)
	attempts = js.assetAttemptsCount()
	apiLogins, _ = js.loginCounts()
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("open while rebuilding with expired API session error = %v, want ErrAuthExpired", err)
	}
	if got := js.assetAttemptsCount(); got != attempts+1 {
		t.Fatalf("rebuild asset attempts = %d, want %d", got, attempts+1)
	}
	if api, form := js.loginCounts(); api != apiLogins+1 || form != 0 {
		t.Fatalf("rebuild login counts api=%d form=%d, want api=%d form=0", api, form, apiLogins+1)
	}
	if status, err := client.Status(ctx); err != nil {
		t.Fatalf("Status after failed rebuild: %v", err)
	} else if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired {
		t.Fatalf("status after failed rebuild = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
	}
}

func TestAuthFailureWithoutCredentialsAndWithMFARequired(t *testing.T) {
	t.Run("no refresh credentials with 401", func(t *testing.T) {
		js := newFakeJS(t)
		_, client, _, ctx := startAuthTestOwner(t, js, func(state *jumpserver.SessionState) {
			state.Username = ""
			state.Password = ""
			state.OTPSecret = ""
		})
		breakFakeLink(t, ctx, client)
		js.expireBearer()
		attempts := js.assetAttemptsCount()
		reqs, _, _ := js.counts()
		apiBefore, formBefore := js.loginCounts()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("open without credentials error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("asset attempts = %d, want %d", got, attempts+1)
		}
		if got, _, _ := js.counts(); got != reqs {
			t.Fatalf("successful asset requests = %d, want %d", got, reqs)
		}
		if api, form := js.loginCounts(); api != apiBefore || form != formBefore || form != 0 {
			t.Fatalf("login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore)
		}
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired {
			t.Fatalf("status = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
		}
		// The next operation tries the API again instead of short-circuiting.
		attempts = js.assetAttemptsCount()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("second open error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("second open asset attempts = %d, want %d", got, attempts+1)
		}
		if api, form := js.loginCounts(); api != apiBefore || form != 0 {
			t.Fatalf("second open login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore)
		}
		// Forward management never contacts JumpServer and is not rejected.
		mappings, err := client.ForwardAdd(ctx, []ForwardSpec{{LocalPort: 0, TargetHost: "127.0.0.1", TargetPort: 9}})
		if err != nil || len(mappings) != 1 {
			t.Fatalf("ForwardAdd while auth failed = %+v, %v", mappings, err)
		}
		if _, err := client.ForwardRemove(ctx, []string{mappings[0].ID}, false); err != nil {
			t.Fatalf("ForwardRemove: %v", err)
		}
		// A CLI hot-swap validates and installs the session but leaves the link
		// for the next operation to rebuild.
		if err := client.RenewSession(ctx, js.freshState()); err != nil {
			t.Fatalf("RenewSession: %v", err)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after renew: %v", err)
		}
		if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthValid {
			t.Fatalf("status after renew = %s/%s/%s, want degraded/down/valid", status.State, status.Link, status.Auth)
		}
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=back"})
		if err != nil {
			t.Fatalf("open after renew: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "back" {
			t.Fatalf("exec after renew = %q, %v", out, werr)
		}
		if status, err := client.Status(ctx); err != nil {
			t.Fatalf("Status after rebuilt open: %v", err)
		} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
			t.Fatalf("status after rebuilt open = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
		}
	})

	t.Run("MFA required without OTP secret", func(t *testing.T) {
		js := newFakeJS(t)
		_, client, _, ctx := startAuthTestOwner(t, js, nil)
		breakFakeLink(t, ctx, client)
		js.expireBearer()
		js.set(func(f *fakeJS) { f.mfaRequired = true })
		attempts := js.assetAttemptsCount()
		apiBefore, formBefore := js.loginCounts()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("open with MFA required error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("asset attempts = %d, want %d", got, attempts+1)
		}
		if api, form := js.loginCounts(); api != apiBefore+1 || form != formBefore || form != 0 {
			t.Fatalf("login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
		}
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired {
			t.Fatalf("status = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
		}
		// The next operation still attempts the API.
		attempts = js.assetAttemptsCount()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("second open error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("second open asset attempts = %d, want %d", got, attempts+1)
		}
		// An interactive CLI login can still hot-swap the session.
		if err := client.RenewSession(ctx, js.freshState()); err != nil {
			t.Fatalf("RenewSession: %v", err)
		}
		status, err = client.Status(ctx)
		if err != nil {
			t.Fatalf("Status after renew: %v", err)
		}
		if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthValid {
			t.Fatalf("status after renew = %s/%s/%s, want degraded/down/valid", status.State, status.Link, status.Auth)
		}
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=after-mfa"})
		if err != nil {
			t.Fatalf("open after renew: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "after-mfa" {
			t.Fatalf("exec after renew = %q, %v", out, werr)
		}
		if status, err := client.Status(ctx); err != nil {
			t.Fatalf("Status after rebuilt open: %v", err)
		} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
			t.Fatalf("status after rebuilt open = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
		}
	})

	t.Run("403 authentication rejection without credentials", func(t *testing.T) {
		js := newFakeJS(t)
		_, client, _, ctx := startAuthTestOwner(t, js, func(state *jumpserver.SessionState) {
			state.Username = ""
			state.Password = ""
		})
		breakFakeLink(t, ctx, client)
		js.set(func(f *fakeJS) { f.forbiddenAuth = true })
		js.expireBearer()
		attempts := js.assetAttemptsCount()
		apiBefore, formBefore := js.loginCounts()
		if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
			t.Fatalf("403 auth rejection error = %v, want ErrAuthExpired", err)
		}
		if got := js.assetAttemptsCount(); got != attempts+1 {
			t.Fatalf("asset attempts = %d, want %d", got, attempts+1)
		}
		if api, form := js.loginCounts(); api != apiBefore || form != formBefore {
			t.Fatalf("login counts api=%d form=%d, want unchanged", api, form)
		}
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired {
			t.Fatalf("status = %s/%s/%s, want degraded/down/expired", status.State, status.Link, status.Auth)
		}
	})

	t.Run("403 authentication rejection auto renews", func(t *testing.T) {
		js := newFakeJS(t)
		_, client, _, ctx := startAuthTestOwner(t, js, nil)
		breakFakeLink(t, ctx, client)
		js.set(func(f *fakeJS) { f.forbiddenAuth = true })
		js.expireBearer()
		attempts := js.assetAttemptsCount()
		reqs, _, _ := js.counts()
		apiBefore, formBefore := js.loginCounts()
		op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=ok"})
		if err != nil {
			t.Fatalf("open with 403 auth rejection: %v", err)
		}
		if out, _, _, werr := collectOp(t, op); werr != nil || out != "ok" {
			t.Fatalf("exec = %q, %v", out, werr)
		}
		if got := js.assetAttemptsCount(); got != attempts+3 {
			t.Fatalf("asset attempts = %d, want %d", got, attempts+3)
		}
		if got, _, _ := js.counts(); got != reqs+2 {
			t.Fatalf("successful asset requests = %d, want %d", got, reqs+2)
		}
		if api, form := js.loginCounts(); api != apiBefore+1 || form != formBefore || form != 0 {
			t.Fatalf("login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
		}
		if status, err := client.Status(ctx); err != nil {
			t.Fatalf("Status: %v", err)
		} else if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
			t.Fatalf("status = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
		}
	})
}

func TestSessionSlotDelegationAndSwap(t *testing.T) {
	sessionA := &stubSession{baseURL: "https://a.example/"}
	sessionB := &stubSession{baseURL: "https://b.example/"}
	slot := newSessionSlot(sessionA)
	if slot.BaseURL() != "https://a.example/" || slot.SessionID() != "sid" {
		t.Fatalf("initial slot = %q/%q", slot.BaseURL(), slot.SessionID())
	}
	if _, err := slot.RevalidateAsset(context.Background(), "web-01", "@USER", "ssh"); err != nil {
		t.Fatalf("slot revalidate A: %v", err)
	}
	if sessionA.resolveCalls != 1 || sessionB.resolveCalls != 0 {
		t.Fatalf("resolve calls after A = %d/%d, want 1/0", sessionA.resolveCalls, sessionB.resolveCalls)
	}
	slot.set(sessionB)
	if slot.BaseURL() != "https://b.example/" || slot.SessionID() != "sid" {
		t.Fatalf("swapped slot = %q/%q", slot.BaseURL(), slot.SessionID())
	}
	asset, err := slot.RevalidateAsset(context.Background(), "web-01", "@USER", "ssh")
	if err != nil || asset.ID != "asset-1" {
		t.Fatalf("slot revalidate B = %+v, %v", asset, err)
	}
	if sessionA.resolveCalls != 1 || sessionB.resolveCalls != 1 {
		t.Fatalf("resolve calls after swap = %d/%d, want 1/1", sessionA.resolveCalls, sessionB.resolveCalls)
	}
	if _, err := slot.ResolveAsset(context.Background(), "web-01", "@USER", "ssh"); err != nil {
		t.Fatalf("slot resolve asset: %v", err)
	}
	if sessionB.resolveCalls != 2 {
		t.Fatalf("swap did not redirect ResolveAsset: B calls = %d, want 2", sessionB.resolveCalls)
	}
	if _, err := slot.ListAssets(context.Background(), "", 1); err == nil {
		t.Fatal("expected ListAssets error from stub")
	}
	if _, err := slot.CreateConnectionToken(context.Background(), jumpserver.Asset{}, "ssh", "web_cli"); err == nil {
		t.Fatal("expected CreateConnectionToken error from stub")
	}
	// A session without live revalidation support cannot prove permissions.
	minimalSlot := newSessionSlot(&minimalSession{baseURL: "https://b.example/"})
	if _, err := minimalSlot.RevalidateAsset(context.Background(), "web-01", "@USER", "ssh"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("minimal session revalidate error = %v, want ErrUnavailable", err)
	}
	var nilSlot *sessionSlot
	if nilSlot.BaseURL() != "" || nilSlot.SessionID() != "" {
		t.Fatal("nil slot returned non-empty identity")
	}
	if _, err := nilSlot.RevalidateAsset(context.Background(), "web-01", "@USER", "ssh"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil slot revalidate error = %v, want ErrUnavailable", err)
	}
}

// minimalSession implements jumpserver.Session but not RevalidateAsset.
type minimalSession struct{ baseURL string }

func (m *minimalSession) BaseURL() string   { return m.baseURL }
func (m *minimalSession) SessionID() string { return "sid" }
func (m *minimalSession) ListAssets(context.Context, string, int) ([]jumpserver.Asset, error) {
	return nil, nil
}
func (m *minimalSession) ResolveAsset(context.Context, string, string, string) (jumpserver.Asset, error) {
	return jumpserver.Asset{}, errors.New("not used")
}
func (m *minimalSession) CreateConnectionToken(context.Context, jumpserver.Asset, string, string) (jumpserver.Token, error) {
	return jumpserver.Token{}, errors.New("not used")
}

// sessionUsingOpener creates a connection token through the session it was
// constructed with before delegating Ensure. It proves the production wiring
// hands the opener the same swappable session the daemon uses.
type sessionUsingOpener struct {
	Opener
	session jumpserver.Session

	mu     sync.Mutex
	tokens int
}

func (o *sessionUsingOpener) Ensure(ctx context.Context, asset jumpserver.Asset) (LinkInfo, error) {
	if _, err := o.session.CreateConnectionToken(ctx, asset, "ssh", "web_cli"); err != nil {
		return LinkInfo{}, fmt.Errorf("%w: create connection token: %w", ErrHelper, err)
	}
	o.mu.Lock()
	o.tokens++
	o.mu.Unlock()
	return o.Opener.Ensure(ctx, asset)
}

func (o *sessionUsingOpener) tokenCalls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.tokens
}

// OpenForward forwards the optional TCP ability of the wrapped opener so the
// in-process owner can exercise healthy forward connections as well.
func (o *sessionUsingOpener) OpenForward(ctx context.Context, host string, port int) (ForwardStream, error) {
	forward, ok := o.Opener.(ForwardOpener)
	if !ok {
		return nil, fmt.Errorf("%w: wrapped opener does not support forwarding", ErrUnsupported)
	}
	return forward.OpenForward(ctx, host, port)
}

func rawDaemonHello(t *testing.T, socketPath string, msg helloMsg) frame {
	t.Helper()
	conn, err := net.DialTimeout("unix", socketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial owner endpoint: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeJSONFrame(conn, frameHello, msg); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	f, err := readFrame(conn)
	if err != nil {
		t.Fatalf("read hello response: %v", err)
	}
	return f
}

func TestRunDaemonRenewSwapsSessionForRevalidateAndOpener(t *testing.T) {
	ctx := context.Background()
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	req := startRequest(js, "")
	req.Helper = HelperConfig{
		Command:   "fake",
		Args:      []string{"ignored"},
		BuildInfo: testBuildA,
		Protocol:  req.Helper.Protocol,
	}
	cfg := StartupConfig{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       testBuildA,
		Target:          req.Target,
		Session:         req.SessionState,
		Helper:          req.Helper,
		IdleTimeout:     30 * time.Second,
		DisableIdle:     true,
		RuntimeDir:      dir,
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("encode startup config: %v", err)
	}
	openerCh := make(chan *sessionUsingOpener, 1)
	factory := func(session jumpserver.Session, target Target, helperCfg HelperConfig, build buildinfo.Info) (Opener, error) {
		base, err := newFakeOpener(session, target, helperCfg, build)
		if err != nil {
			return nil, err
		}
		wrapped := &sessionUsingOpener{Opener: base, session: session}
		openerCh <- wrapped
		return wrapped, nil
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- runDaemon(runCtx, daemonOptions{
			newOpener: factory,
			stdin:     bytes.NewReader(data),
			readiness: io.Discard,
		})
	}()
	t.Cleanup(func() {
		cancelRun()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("runDaemon did not stop")
		}
	})
	targetKey := req.Target.key()
	endpointPath, _, err := socketPathFor(dir, targetKey)
	if err != nil {
		t.Fatalf("socketPathFor: %v", err)
	}
	waitFor(t, 10*time.Second, "in-process owner endpoint", func() bool {
		_, err := os.Lstat(endpointPath)
		return err == nil
	})
	opener := <-openerCh
	if _, ok := opener.session.(*sessionSlot); !ok {
		t.Fatalf("opener session type = %T, want *sessionSlot shared with daemon", opener.session)
	}
	client := &Client{
		target:          req.Target,
		targetKey:       targetKey,
		socketPath:      endpointPath,
		buildInfo:       testBuildA,
		protocolVersion: ProtocolVersion,
		daemon:          testBuildA,
		probeTimeout:    time.Second,
	}

	// Startup: one token for link setup, two authenticated asset requests.
	if got := opener.tokenCalls(); got != 1 {
		t.Fatalf("startup token calls = %d, want 1", got)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid {
		t.Fatalf("startup status = %s/%s/%s, want ready/up/valid", status.State, status.Link, status.Auth)
	}
	pid := status.PID

	// A new forward mapping and its accepted TCP connections also reuse the
	// healthy link: no asset validation and no additional connection token.
	host, targetPort := startTCPEchoServer(t)
	mappings, err := client.ForwardAdd(ctx, []ForwardSpec{{
		LocalPort: 0, TargetHost: host, TargetPort: targetPort,
	}})
	if err != nil || len(mappings) != 1 {
		t.Fatalf("ForwardAdd on healthy link: %+v, %v", mappings, err)
	}
	localAddr := net.JoinHostPort(mappings[0].Bind, strconv.Itoa(mappings[0].LocalPort))
	attemptsBeforeForward := js.assetAttemptsCount()
	reqsBeforeForward, tokensBeforeForward, loginsBeforeForward := js.counts()
	if err := echoRoundTrip(localAddr); err != nil {
		t.Fatalf("forward on healthy link: %v", err)
	}
	if got := opener.tokenCalls(); got != 1 {
		t.Fatalf("token calls after healthy forward = %d, want 1", got)
	}
	if got := js.assetAttemptsCount(); got != attemptsBeforeForward {
		t.Fatalf("healthy forward made %d asset attempts, want 0", got-attemptsBeforeForward)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqsBeforeForward || gotTok != tokensBeforeForward || gotLogin != loginsBeforeForward {
		t.Fatalf("healthy forward API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}

	// Break the link, expire the bearer and reject owner renewal: the rebuild
	// fails with ErrAuthExpired and does not reach link setup.
	breakFakeLink(t, ctx, client)
	js.expireBearer()
	js.set(func(f *fakeJS) { f.signInReject = true })
	attempts := js.assetAttemptsCount()
	apiBefore, _ := js.loginCounts()
	if _, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=x"}); !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("open with failed renewal error = %v, want ErrAuthExpired", err)
	}
	if got := opener.tokenCalls(); got != 1 {
		t.Fatalf("token calls after failed revalidation = %d, want 1", got)
	}
	if got := js.assetAttemptsCount(); got != attempts+1 {
		t.Fatalf("asset attempts after failed revalidation = %d, want %d", got, attempts+1)
	}
	if api, form := js.loginCounts(); api != apiBefore+1 || form != 0 {
		t.Fatalf("login counts api=%d form=%d, want api=%d form=0", api, form, apiBefore+1)
	}
	status, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after failure: %v", err)
	}
	if status.State != StateDegraded || status.Link != LinkDown || status.Auth != AuthExpired || status.PID != pid {
		t.Fatalf("status after failure = %+v, want degraded/down/expired, same owner", status)
	}

	// Hot-swap through Client.Open's callback. The replacement validation and
	// the retried open both revalidate, and the opener's Ensure must obtain a
	// connection token through the new session.
	renewCalls := 0
	client.RenewSessionState = func(context.Context) (jumpserver.SessionState, error) {
		renewCalls++
		return js.freshState(), nil
	}
	countPath := filepath.Join(t.TempDir(), "in-process-count")
	attempts = js.assetAttemptsCount()
	reqs, tokensBefore, _ := js.counts()
	apiBefore, _ = js.loginCounts()
	op, err := client.Open(ctx, OperationSpec{Kind: OpExec, Command: "count=" + countPath + ";out=after-swap"})
	if err != nil {
		t.Fatalf("open with renew callback: %v", err)
	}
	out, _, exit, werr := collectOp(t, op)
	if werr != nil || exit.Code != 0 || out != "after-swap" {
		t.Fatalf("exec after swap = %q/%+v/%v", out, exit, werr)
	}
	if renewCalls != 1 {
		t.Fatalf("renew callback calls = %d, want 1", renewCalls)
	}
	if data, err := os.ReadFile(countPath); err != nil || string(data) != "x\n" {
		t.Fatalf("command executions = %q, %v; want exactly one", data, err)
	}
	// The first open attempt checks the old session (one rejected request),
	// renew validation and the retried open each revalidate, and the opener
	// creates one token for link setup through the swapped session.
	if got := js.assetAttemptsCount(); got != attempts+5 {
		t.Fatalf("asset attempts after swap = %d, want %d", got, attempts+5)
	}
	reqs2, tokens2, _ := js.counts()
	if reqs2 != reqs+4 || tokens2 != tokensBefore+1 {
		t.Fatalf("request counts asset=%d token=%d, want asset=%d token=%d", reqs2, tokens2, reqs+4, tokensBefore+1)
	}
	if got := opener.tokenCalls(); got != 2 {
		t.Fatalf("token calls after swap = %d, want 2 (startup + ensure with swapped session)", got)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != 0 {
		t.Fatalf("login counts after swap api=%d form=%d, want api=%d form=0", api, form, apiBefore)
	}
	status, err = client.Status(ctx)
	if err != nil {
		t.Fatalf("Status after swap: %v", err)
	}
	if status.State != StateReady || status.Link != LinkUp || status.Auth != AuthValid || status.PID != pid {
		t.Fatalf("status after swap = %+v, want ready/up/valid, same owner", status)
	}

	// A following operation reuses the rebuilt link: it neither revalidates the
	// asset nor creates another connection token.
	attemptsBeforeNext := js.assetAttemptsCount()
	reqsBeforeNext, tokensBeforeNext, loginsBeforeNext := js.counts()
	op, err = client.Open(ctx, OperationSpec{Kind: OpExec, Command: "out=next"})
	if err != nil {
		t.Fatalf("open after swap: %v", err)
	}
	if out, _, _, werr := collectOp(t, op); werr != nil || out != "next" {
		t.Fatalf("exec after swap = %q, %v", out, werr)
	}
	if got := opener.tokenCalls(); got != 2 {
		t.Fatalf("token calls after next open = %d, want 2", got)
	}
	if got := js.assetAttemptsCount(); got != attemptsBeforeNext {
		t.Fatalf("next open made %d asset attempts, want 0", got-attemptsBeforeNext)
	}
	if got, gotTok, gotLogin := js.counts(); got != reqsBeforeNext || gotTok != tokensBeforeNext || gotLogin != loginsBeforeNext {
		t.Fatalf("next open API counts asset=%d token=%d login=%d, want unchanged", got, gotTok, gotLogin)
	}

	// Renew requests from a different build or without a target key are
	// rejected before any session work or API request.
	apiBefore, _ = js.loginCounts()
	attempts = js.assetAttemptsCount()
	emptyKey := rawDaemonHello(t, endpointPath, helloMsg{
		ProtocolVersion: ProtocolVersion, BuildInfo: testBuildA, TargetKey: "", Kind: kindRenew,
	})
	if emptyKey.typ != frameError {
		t.Fatalf("renew hello without target key frame = %d, want error", emptyKey.typ)
	}
	var emptyMsg errorMsg
	if err := decodeJSONFrame(emptyKey, &emptyMsg); err != nil {
		t.Fatalf("decode empty-key error: %v", err)
	}
	if emptyMsg.Code != codeIncompatible || !strings.Contains(emptyMsg.Message, "target key") {
		t.Fatalf("renew hello without target key = %+v, want incompatible target key", emptyMsg)
	}
	wrongBuild := rawDaemonHello(t, endpointPath, helloMsg{
		ProtocolVersion: ProtocolVersion, BuildInfo: testBuildB, TargetKey: targetKey, Kind: kindRenew,
	})
	if wrongBuild.typ != frameError {
		t.Fatalf("renew hello wrong build frame = %d, want error", wrongBuild.typ)
	}
	var buildMsg errorMsg
	if err := decodeJSONFrame(wrongBuild, &buildMsg); err != nil {
		t.Fatalf("decode wrong-build error: %v", err)
	}
	if buildMsg.Code != codeIncompatible || !strings.Contains(buildMsg.Message, "build") {
		t.Fatalf("renew hello wrong build = %+v, want incompatible build", buildMsg)
	}
	valid := rawDaemonHello(t, endpointPath, helloMsg{
		ProtocolVersion: ProtocolVersion, BuildInfo: testBuildA, TargetKey: targetKey, Kind: kindRenew,
	})
	if valid.typ != frameHelloOK {
		t.Fatalf("valid renew hello frame = %d, want hello OK", valid.typ)
	}
	if got := js.assetAttemptsCount(); got != attempts {
		t.Fatalf("rejected renew hellos made %d asset attempts, want 0", got-attempts)
	}
	if api, form := js.loginCounts(); api != apiBefore || form != 0 {
		t.Fatalf("rejected renew hellos attempted logins api=%d form=%d", api, form)
	}
}
