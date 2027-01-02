//go:build linux || darwin

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/helper"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// Test build identities. None is a bare "dev" build (which must never
// establish identity).
var (
	testBuildA = buildinfo.Info{Version: "1.0.0-test", Revision: "rev-a"}
	testBuildB = buildinfo.Info{Version: "1.0.0-test", Revision: "rev-b"}
)

// fakeHelperMode is the argv[1] used by the real-SSH integration test to run
// the production helper package in a subprocess.
const fakeHelperMode = "__fake-helper"

func TestMain(m *testing.M) {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case HiddenDaemonCommand:
			runFakeDaemonForTest()
			return
		case fakeHelperMode:
			err := helper.Serve(context.Background(), helper.Config{
				Build:    testBuildA,
				Protocol: rpc.ProtocolVersion,
				Stdin:    os.Stdin,
				Stdout:   os.Stdout,
				Stderr:   os.Stderr,
			})
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake helper:", err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// runFakeDaemonForTest runs the hidden daemon entry with the in-memory fake
// asset opener so lifecycle, socket, readiness and revalidation behavior can
// be tested with real local processes and Unix sockets.
func runFakeDaemonForTest() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fd := os.NewFile(ReadinessFD, "readiness")
	// Test-only selector (no secrets): the real-SSH end-to-end test runs the
	// production opener in the daemon subprocess; every other test uses the
	// injectable fake opener.
	var factory OpenerFactory = newFakeOpener
	if os.Getenv("JMS_TEST_TUNNEL_REAL") == "1" {
		factory = newSSHOpener
	}
	err := runDaemon(ctx, daemonOptions{
		newOpener: factory,
		stdin:     os.Stdin,
		readiness: fd,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake daemon:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// ---------------------------------------------------------------------------
// Fake JumpServer (local httptest): asset search/detail, auth rejection and
// token creation for the optional real-SSH test.
// ---------------------------------------------------------------------------

type fakeJS struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	assetID  string
	account  string
	protocol string
	notFound bool
	// signInReject makes the API login endpoint reject otherwise valid
	// credentials; mfaRequired makes it demand MFA, which a restored session
	// without an OTP secret and without an interactive provider cannot pass.
	signInReject bool
	mfaRequired  bool
	// forbiddenAuth makes rejected API requests answer 403 with a recognized
	// authentication code instead of 401.
	forbiddenAuth bool
	// validBearer is the only bearer token accepted by authenticated API
	// endpoints. It is empty after expireBearer until a login or a fresh
	// session state issues a new one.
	validBearer   string
	bearerSeq     int
	assetAttempts int
	assetRequests int
	tokenRequests int
	loginRequests int
	apiLogins     int
	formLogins    int
	// assetDelay slows asset API responses so tests can overlap concurrent
	// operations with one in-flight link-rebuild validation.
	assetDelay time.Duration
}

// Test-only refresh credentials carried in fakeJS.sessionState. They are
// placeholders, not real credentials.
const (
	fakeJSUser     = "tester"
	fakeJSPassword = "test-password"
	fakeJSBearer   = "test-bearer-token"
)

func newFakeJS(t *testing.T) *fakeJS {
	t.Helper()
	f := &fakeJS{
		t:           t,
		assetID:     "asset-1",
		account:     "@USER",
		protocol:    "ssh",
		validBearer: fakeJSBearer,
		srv:         nil,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJS) set(fn func(*fakeJS)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeJS) counts() (assetReqs, tokenReqs, loginReqs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.assetRequests, f.tokenRequests, f.loginRequests
}

// loginCounts returns successful-or-attempted API login calls and Web form
// login calls separately. Runtime sessions must never perform form logins.
func (f *fakeJS) loginCounts() (apiLogins, formLogins int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.apiLogins, f.formLogins
}

// assetAttemptsCount returns every asset API request, including rejected 401
// attempts, so tests can distinguish a renewed retry from a fresh call.
func (f *fakeJS) assetAttemptsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.assetAttempts
}

// expireBearer invalidates the bearer currently accepted by authenticated API
// endpoints. The next request receives HTTP 401 until the session renews it.
func (f *fakeJS) expireBearer() {
	f.set(func(f *fakeJS) { f.validBearer = "" })
}

// freshState issues a new bearer token and returns a matching session state
// with the test refresh credentials. It simulates a CLI-side re-login that
// hands a new in-memory session to an existing owner.
func (f *fakeJS) freshState() jumpserver.SessionState {
	f.mu.Lock()
	f.bearerSeq++
	token := fmt.Sprintf("fresh-bearer-%d", f.bearerSeq)
	f.validBearer = token
	f.mu.Unlock()
	state := f.sessionState()
	state.BearerToken = token
	return state
}

// currentBearer returns the bearer accepted by API endpoints.
func (f *fakeJS) currentBearer() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.validBearer
}

func (f *fakeJS) sessionState() jumpserver.SessionState {
	base := f.srv.URL
	return jumpserver.SessionState{
		BaseURL:     base,
		BearerToken: fakeJSBearer,
		CSRFToken:   "test-csrf-token",
		SessionID:   "test-session-id",
		Cookies: []http.Cookie{
			{Name: "jms_sessionid", Value: "test-session-id", Path: "/"},
		},
		Username: fakeJSUser,
		Password: fakeJSPassword,
	}
}

// authorizedLocked reports whether r carries the currently accepted bearer.
// The caller holds f.mu.
func (f *fakeJS) authorizedLocked(r *http.Request) bool {
	return f.validBearer != "" && r.Header.Get("Authorization") == "Bearer "+f.validBearer
}

// writeAuthRejectedLocked writes the configured explicit authentication
// rejection. The caller holds f.mu.
func (f *fakeJS) writeAuthRejectedLocked(w http.ResponseWriter) {
	if f.forbiddenAuth {
		writeTestJSON(w, http.StatusForbidden, map[string]any{"code": "token_expired"})
		return
	}
	writeTestJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
}

func (f *fakeJS) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/v1/authentication/auth/":
		if r.Method != http.MethodPost {
			writeTestJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
			return
		}
		f.apiLogins++
		f.loginRequests++
		var creds struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
			writeTestJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid request"})
			return
		}
		if f.mfaRequired {
			writeTestJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
			return
		}
		if f.signInReject || creds.Username != fakeJSUser || creds.Password != fakeJSPassword {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"detail": "invalid credentials"})
			return
		}
		f.bearerSeq++
		token := fmt.Sprintf("auto-bearer-%d", f.bearerSeq)
		f.validBearer = token
		writeTestJSON(w, http.StatusOK, map[string]any{"token": token})
		return
	case strings.HasPrefix(r.URL.Path, "/core/auth/login/"):
		// Runtime sessions may renew their API bearer from in-memory
		// credentials but must never perform a Web form login.
		f.formLogins++
		f.loginRequests++
		http.NotFound(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/api/v1/authentication/connection-token/"):
		f.tokenRequests++
		if !f.authorizedLocked(r) {
			f.writeAuthRejectedLocked(w)
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"id": "tok-1", "value": "tok-value"})
		return
	}
	const assetsBase = "/api/v1/perms/users/self/assets/"
	if !strings.HasPrefix(r.URL.Path, assetsBase) {
		http.NotFound(w, r)
		return
	}
	f.assetAttempts++
	if f.assetDelay > 0 {
		time.Sleep(f.assetDelay)
	}
	if !f.authorizedLocked(r) {
		f.writeAuthRejectedLocked(w)
		return
	}
	f.assetRequests++
	if r.URL.Path == assetsBase {
		if f.notFound {
			writeTestJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
			return
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"count": 1,
			"results": []any{
				map[string]any{
					"id":       f.assetID,
					"name":     "example-asset",
					"address":  "10.0.0.1",
					"platform": "Linux",
					"type":     "linux",
					"org_id":   "org-1",
				},
			},
		})
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, assetsBase), "/")
	if id != f.assetID {
		writeTestJSON(w, http.StatusNotFound, map[string]any{"detail": "not found"})
		return
	}
	writeTestJSON(w, http.StatusOK, map[string]any{
		"permed_accounts": []any{
			map[string]any{"alias": "@USER", "username": "user"},
			map[string]any{"alias": "root", "username": "root"},
		},
		"permed_protocols": []any{map[string]any{"name": f.protocol}},
	})
}

func writeTestJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// ---------------------------------------------------------------------------
// Fake asset opener and operations.
// ---------------------------------------------------------------------------

// fakeOpener implements the asset side without SSH. It still exercises the
// daemon's revalidation, operation relay, cancel/caller-loss and link-down
// paths through the real Opener/AssetOperation interfaces.
type fakeOpener struct {
	helper HelperConfig

	mu         sync.Mutex
	up         bool
	generation int
	failEnsure string
}

func newFakeOpener(_ jumpserver.Session, _ Target, helperCfg HelperConfig, _ buildinfo.Info) (Opener, error) {
	return &fakeOpener{helper: helperCfg}, nil
}

func (f *fakeOpener) Ensure(ctx context.Context, _ jumpserver.Asset) (LinkInfo, error) {
	if err := ctx.Err(); err != nil {
		return LinkInfo{}, err
	}
	if f.helper.Command == "fail-ensure" {
		return LinkInfo{}, fmt.Errorf("%w: fake ensure failure", ErrHelper)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.up {
		f.up = true
		f.generation++
	}
	return f.infoLocked(), nil
}

func (f *fakeOpener) infoLocked() LinkInfo {
	return LinkInfo{
		Up:           f.up,
		Helper:       f.helper.BuildInfo,
		Protocol:     f.helper.Protocol,
		Capabilities: []string{"exec", "pty", "stdio", "sftp", "tcp"},
		ServePID:     3000 + f.generation,
		ServePort:    4000 + f.generation,
	}
}

func (f *fakeOpener) LinkInfo() LinkInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.infoLocked()
}

func (f *fakeOpener) Close() error {
	f.mu.Lock()
	f.up = false
	f.mu.Unlock()
	return nil
}

func (f *fakeOpener) Open(ctx context.Context, spec OperationSpec) (AssetOperation, error) {
	f.mu.Lock()
	up := f.up
	f.mu.Unlock()
	if !up {
		return nil, fmt.Errorf("%w: fake link is down", ErrHelper)
	}
	return newFakeOp(ctx, f, spec), nil
}

// OpenForward emulates the helper TCP operation by dialing the target from the
// test process. Real RPC forwarding is covered by RPC and fake KoKo tests.
func (f *fakeOpener) OpenForward(ctx context.Context, host string, port int) (ForwardStream, error) {
	f.mu.Lock()
	up := f.up
	f.mu.Unlock()
	if !up {
		return nil, fmt.Errorf("%w: fake link is down", ErrHelper)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	stream, ok := conn.(ForwardStream)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: fake TCP connection lacks half-close", ErrHelper)
	}
	return stream, nil
}

// markDead simulates helper death: the link reports down until the next
// Ensure, which creates a new generation.
func (f *fakeOpener) markDead() {
	f.mu.Lock()
	f.up = false
	f.mu.Unlock()
}

func (f *fakeOpener) generationNow() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generation
}

// fakeOp implements AssetOperation in-process. Commands are semicolon-separated
// directives used by tests:
//
//	out=<text>   write text to stdout (no newline added)
//	err=<text>   write text to stderr
//	exit=<n>     exit status (default 0)
//	cat          echo stdin to stdout until stdin EOF
//	hold         wait until cancelled, then fail with ErrCancelled
//	sleep=<ms>   wait before finishing (cancellable)
//	die          mark the fake link dead and fail with ErrHelper
//	mark=<path>  write <path>.started, then .stopped on cancellation or
//	             .exited on a normal finish
//	count=<path> append one line when the operation starts
type fakeOp struct {
	opener *fakeOpener
	spec   OperationSpec

	cancel context.CancelFunc

	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter

	done chan struct{}

	mu      sync.Mutex
	status  ExitStatus
	err     error
	resizes [][2]int

	closeOnce sync.Once
}

func newFakeOp(ctx context.Context, opener *fakeOpener, spec OperationSpec) *fakeOp {
	opCtx, cancel := context.WithCancel(ctx)
	op := &fakeOp{
		opener: opener,
		spec:   spec,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	op.stdoutR, op.stdoutW = io.Pipe()
	if spec.Kind != OpPTY {
		op.stderrR, op.stderrW = io.Pipe()
	}
	if spec.Kind != OpExec {
		op.stdinR, op.stdinW = io.Pipe()
	}
	go op.run(opCtx)
	return op
}

// parseDirectives splits "key=value;flag" into a map. Flags map to "".
func parseDirectives(command string) map[string]string {
	out := map[string]string{}
	for _, field := range strings.Split(command, ";") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if key, value, ok := strings.Cut(field, "="); ok {
			out[key] = value
			continue
		}
		out[field] = ""
	}
	return out
}

func (o *fakeOp) run(ctx context.Context) {
	dirs := parseDirectives(o.spec.Command)
	if countPath := dirs["count"]; countPath != "" {
		if file, err := os.OpenFile(countPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = file.WriteString("x\n")
			_ = file.Close()
		}
	}
	mark := dirs["mark"]
	if mark != "" {
		_ = os.WriteFile(mark+".started", []byte("1"), 0o600)
	}
	finish := func(status ExitStatus, err error) {
		if mark != "" {
			name := mark + ".exited"
			if err != nil {
				name = mark + ".stopped"
			}
			_ = os.WriteFile(name, []byte("1"), 0o600)
		}
		if err != nil {
			_ = o.stdoutW.CloseWithError(err)
			if o.stderrW != nil {
				_ = o.stderrW.CloseWithError(err)
			}
		} else {
			_ = o.stdoutW.Close()
			if o.stderrW != nil {
				_ = o.stderrW.Close()
			}
		}
		// A finished fake operation can no longer consume stdin; unblocking a
		// pending stdin writer mirrors a real helper whose child exited.
		if o.stdinW != nil {
			_ = o.stdinW.Close()
		}
		o.mu.Lock()
		o.status = status
		o.err = err
		o.mu.Unlock()
		close(o.done)
	}
	if out := dirs["out"]; out != "" {
		_, _ = io.WriteString(o.stdoutW, out)
	}
	_, hasCat := dirs["cat"]
	// For SFTP cat the err directive is the drained sftp-server tail and is
	// written only after the session ends.
	if errText := dirs["err"]; errText != "" && o.stderrW != nil && !(o.spec.Kind == OpSFTP && hasCat) {
		_, _ = io.WriteString(o.stderrW, errText)
	}
	if _, ok := dirs["die"]; ok {
		o.opener.markDead()
		finish(ExitStatus{Code: 1}, fmt.Errorf("%w: fake helper died", ErrHelper))
		return
	}
	if sleepText := dirs["sleep"]; sleepText != "" {
		var ms int
		_, _ = fmt.Sscanf(sleepText, "%d", &ms)
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			finish(ExitStatus{}, fmt.Errorf("%w: fake operation cancelled", ErrCancelled))
			return
		}
	}
	if _, ok := dirs["cat"]; ok {
		copyDone := make(chan struct{})
		go func() {
			defer close(copyDone)
			_, _ = io.Copy(o.stdoutW, o.stdinR)
		}()
		select {
		case <-copyDone:
		case <-ctx.Done():
			_ = o.stdinR.CloseWithError(ErrCancelled)
			<-copyDone
			finish(ExitStatus{}, fmt.Errorf("%w: fake operation cancelled", ErrCancelled))
			return
		}
		if o.spec.Kind == OpSFTP {
			if errText := dirs["err"]; errText != "" && o.stderrW != nil {
				_, _ = io.WriteString(o.stderrW, errText)
			}
		}
		code := 0
		if exitText := dirs["exit"]; exitText != "" {
			_, _ = fmt.Sscanf(exitText, "%d", &code)
		}
		finish(ExitStatus{Code: code}, nil)
		return
	}
	if _, ok := dirs["hold"]; ok {
		<-ctx.Done()
		finish(ExitStatus{}, fmt.Errorf("%w: fake operation cancelled", ErrCancelled))
		return
	}
	code := 0
	if exitText := dirs["exit"]; exitText != "" {
		_, _ = fmt.Sscanf(exitText, "%d", &code)
	}
	finish(ExitStatus{Code: code}, nil)
}

func (o *fakeOp) Stdin() io.WriteCloser {
	if o.spec.Kind == OpExec {
		return nil
	}
	return o.stdinW
}

func (o *fakeOp) Stdout() io.Reader { return o.stdoutR }

func (o *fakeOp) Stderr() io.Reader {
	if o.spec.Kind == OpPTY {
		return emptyReader{}
	}
	return o.stderrR
}

func (o *fakeOp) Resize(cols, rows int) error {
	if o.spec.Kind != OpPTY {
		return fmt.Errorf("%w: resize only for pty", ErrUnsupported)
	}
	o.mu.Lock()
	o.resizes = append(o.resizes, [2]int{cols, rows})
	o.mu.Unlock()
	return nil
}

func (o *fakeOp) resizeCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.resizes)
}

func (o *fakeOp) Cancel() { o.cancel() }

func (o *fakeOp) Wait(ctx context.Context) (ExitStatus, error) {
	select {
	case <-o.done:
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.status, o.err
	default:
	}
	select {
	case <-o.done:
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.status, o.err
	case <-ctx.Done():
		return ExitStatus{}, ctx.Err()
	}
}

func (o *fakeOp) Close() error {
	o.closeOnce.Do(func() {
		o.cancel()
		if o.stdinW != nil {
			_ = o.stdinW.Close()
		}
		select {
		case <-o.done:
		case <-time.After(2 * time.Second):
			_ = o.stdinR.CloseWithError(ErrClosed)
			<-o.done
		}
	})
	return nil
}

// ---------------------------------------------------------------------------
// Test harness helpers.
// ---------------------------------------------------------------------------

// shortRuntimeDir creates a private runtime directory whose derived socket
// path fits the Unix socket path limit even under long macOS temp paths.
func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	candidates := []string{os.TempDir(), "/tmp"}
	for _, base := range candidates {
		dir, err := os.MkdirTemp(base, "jmst-")
		if err != nil {
			continue
		}
		sockLen := len(dir) + 1 + len("t-") + 24 + len(".sock")
		if sockLen <= maxSocketPathLength() {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("cannot create a short-enough runtime directory for Unix sockets")
	return ""
}

// newTestManager returns a Manager configured for the test binary.
func newTestManager(t *testing.T, dir string, buildInfo buildinfo.Info) *Manager {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return &Manager{
		BuildInfo:      buildInfo,
		Executable:     exe,
		RuntimeDir:     dir,
		StartupTimeout: 15 * time.Second,
		StopTimeout:    5 * time.Second,
		ProbeTimeout:   time.Second,
	}
}

// startRequest builds a resolved-target StartRequest for the fake server.
func startRequest(js *fakeJS, account string) StartRequest {
	if account == "" {
		account = "@USER"
	}
	return StartRequest{
		Target: Target{
			Server: ServerIdentity{
				ID:      "server-id-1",
				Name:    "test",
				BaseURL: js.srv.URL,
			},
			AssetName: "example-asset",
			AssetID:   "asset-1",
			Account:   account,
			Protocol:  "ssh",
		},
		SessionState: js.sessionState(),
		BuildInfo:    testBuildA,
		Helper: HelperConfig{
			Command:   "fake",
			Args:      []string{"ignored"},
			BuildInfo: testBuildA,
			Protocol:  rpc.ProtocolVersion,
		},
		IdleTimeout: 30 * time.Second,
	}
}

// queryFor builds a Find/Status/Down query matching req.
func queryFor(req StartRequest, buildInfo buildinfo.Info) Query {
	return Query{
		Server:          req.Target.Server,
		AssetName:       req.Target.AssetName,
		Account:         req.Target.Account,
		Protocol:        req.Target.Protocol,
		BuildInfo:       buildInfo,
		ProtocolVersion: ProtocolVersion,
	}
}

// waitFor polls cond until it is true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
