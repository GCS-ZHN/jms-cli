package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
	transportssh "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
)

// defaultTestConfig is a v1 plaintext config, which the config package
// resolves without any keyring access. The password is a fake test value.
const defaultTestConfig = `version: 1.0
default: fake
servers:
  fake:
    host: fake.invalid
    username: alice
    password: secret-password-value
    otp_secret: ""
`

// twoServerConfig is a v1 plaintext config with two servers and "one" as the
// default. Passwords are distinct fake values so leaks are easy to detect.
const twoServerConfig = `version: 1.0
default: one
servers:
  one:
    host: one.invalid
    username: u1
    password: pass-one-secret
    otp_secret: ""
  two:
    host: two.invalid
    username: u2
    password: pass-two-secret
    otp_secret: ""
`

// fakeKeyring is an in-memory config.Keyring. Tests inject it through
// config.OpenWithKeyring so the real OS keyring is never consulted.
type fakeKeyring struct {
	mu      sync.Mutex
	entries map[string]string
	failSet error
	sets    []string
	gets    []string
	dels    []string
}

func newFakeKeyring() *fakeKeyring {
	return &fakeKeyring{entries: make(map[string]string)}
}

func (k *fakeKeyring) Set(account, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sets = append(k.sets, account)
	if k.failSet != nil {
		return k.failSet
	}
	k.entries[account] = secret
	return nil
}

func (k *fakeKeyring) Get(account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets = append(k.gets, account)
	value, ok := k.entries[account]
	if !ok {
		return "", config.ErrSecretNotFound
	}
	return value, nil
}

func (k *fakeKeyring) Delete(account string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dels = append(k.dels, account)
	delete(k.entries, account)
	return nil
}

// calls returns the total number of keyring operations performed so far.
func (k *fakeKeyring) calls() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.sets) + len(k.gets) + len(k.dels)
}

// snapshot returns copies of the recorded operations.
func (k *fakeKeyring) snapshot() (sets, gets, dels []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.sets...), append([]string(nil), k.gets...), append([]string(nil), k.dels...)
}

// fakeSession is an in-memory jumpserver.Session.
type fakeSession struct {
	baseURL   string
	sessionID string

	assets    []jumpserver.Asset
	listErr   error
	listCalls []listCall

	asset        jumpserver.Asset
	resolveErr   error
	resolveCalls []resolveCall

	tokenCalls int
}

type listCall struct {
	keyword string
	limit   int
}

type resolveCall struct {
	name     string
	account  string
	protocol string
}

func (f *fakeSession) BaseURL() string   { return f.baseURL }
func (f *fakeSession) SessionID() string { return f.sessionID }

func (f *fakeSession) ListAssets(_ context.Context, keyword string, limit int) ([]jumpserver.Asset, error) {
	f.listCalls = append(f.listCalls, listCall{keyword: keyword, limit: limit})
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]jumpserver.Asset(nil), f.assets...), nil
}

func (f *fakeSession) ResolveAsset(_ context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	f.resolveCalls = append(f.resolveCalls, resolveCall{name: name, account: account, protocol: protocol})
	if f.resolveErr != nil {
		return jumpserver.Asset{}, f.resolveErr
	}
	asset := f.asset
	if asset.Name == "" {
		asset.Name = name
	}
	if asset.Account == "" {
		// Mirror jumpserver.Session.ResolveAsset: an explicit account override
		// wins; otherwise the fake selects @USER.
		if account != "" {
			asset.Account = account
		} else {
			asset.Account = "@USER"
		}
	}
	if asset.Protocol == "" {
		if protocol != "" {
			asset.Protocol = protocol
		} else {
			asset.Protocol = "ssh"
		}
	}
	return asset, nil
}

func (f *fakeSession) CreateConnectionToken(_ context.Context, _ jumpserver.Asset, _, _ string) (jumpserver.Token, error) {
	f.tokenCalls++
	return jumpserver.Token{ID: "fake-token-id", Value: "fake-token-value"}, nil
}

// fakeTerminal is an in-memory transport.Terminal.
type fakeTerminal struct {
	name string

	result     transport.ExecResult
	execErr    error
	waitForCtx bool
	closeErr   error

	mu          sync.Mutex
	commands    []string
	timeouts    []time.Duration
	hasDeadline []bool
	closeCalls  int
	closed      bool
}

func (t *fakeTerminal) Execute(ctx context.Context, command string, opts transport.ExecOptions) (transport.ExecResult, error) {
	_, hasDeadline := ctx.Deadline()
	t.mu.Lock()
	t.commands = append(t.commands, command)
	t.timeouts = append(t.timeouts, opts.Timeout)
	t.hasDeadline = append(t.hasDeadline, hasDeadline)
	t.mu.Unlock()

	if t.waitForCtx {
		<-ctx.Done()
		return t.result, fmt.Errorf("ssh: command execution failed: ssh: command timed out: %w", ctx.Err())
	}
	if t.execErr != nil {
		return t.result, t.execErr
	}
	return t.result, nil
}

func (t *fakeTerminal) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.closeCalls++
	return t.closeErr
}

func (t *fakeTerminal) BackendName() string {
	if t.name != "" {
		return t.name
	}
	return "ssh"
}

// fakeInteractiveTerminal is a fakeTerminal that also implements
// transport.InteractiveTerminal. Login tests use it for the happy path and for
// injected interactive errors; leaving openResult at a plain fakeTerminal
// exercises a backend that cannot run interactive sessions.
type fakeInteractiveTerminal struct {
	*fakeTerminal

	interactiveErr   error
	waitForCtx       bool
	interactiveCalls int
	ctxErrAtCall     error
}

func (t *fakeInteractiveTerminal) Interactive(ctx context.Context) error {
	t.mu.Lock()
	t.interactiveCalls++
	t.ctxErrAtCall = ctx.Err()
	t.mu.Unlock()

	if t.waitForCtx {
		<-ctx.Done()
		return fmt.Errorf("ssh: command execution failed: interactive relay: %w", ctx.Err())
	}
	if t.interactiveErr != nil {
		return t.interactiveErr
	}
	return nil
}

// fakeSSHConn is an SSHConn fake for ssh-pipe tests. It records Close so the
// tests can prove the connection is released on every path.
type fakeSSHConn struct {
	client     *xssh.Client
	closeErr   error
	closed     bool
	closeCalls int
}

func (c *fakeSSHConn) Client() *xssh.Client { return c.client }

func (c *fakeSSHConn) Close() error {
	c.closed = true
	c.closeCalls++
	return c.closeErr
}

// directCall records one injected transfer.Direct invocation.
type directCall struct {
	session jumpserver.Session
	asset   jumpserver.Asset
	spec    transfer.TransferSpec
	opts    transfer.Options
}

// relayTransferCall records one injected transfer.Relay invocation.
type relayTransferCall struct {
	srcSession jumpserver.Session
	srcAsset   jumpserver.Asset
	dstSession jumpserver.Session
	dstAsset   jumpserver.Asset
	spec       transfer.RelaySpec
	opts       transfer.Options
}

// dialCall records one injected ssh-pipe Dial invocation.
type dialCall struct {
	session jumpserver.Session
	asset   jumpserver.Asset
	opts    transportssh.DialOptions
}

// relayCall records one injected ssh-pipe bridge invocation.
type relayCall struct {
	client        *xssh.Client
	remoteCommand string
	stdin         io.Reader
	stdout        io.Writer
	stderr        io.Writer
}

// testHarness bundles a temp config path, captured streams, injectable fakes
// and recorded call information for one CLI test.
type testHarness struct {
	t          *testing.T
	dir        string
	configPath string

	input  io.Reader
	stdout bytes.Buffer
	stderr bytes.Buffer

	keyring     *fakeKeyring
	session     *fakeSession
	terminal    *fakeTerminal
	interactive *fakeInteractiveTerminal

	// configurable fake behaviour
	loginErr error
	// onLogin, when set, runs during the injected Login call, after the
	// server being validated is recorded and before authentication completes.
	// Tests use it to model concurrent config or keyring changes.
	onLogin        func()
	openBackendErr error
	requireMFA     bool
	authEvent      *jumpserver.AuthEvent
	// openResult is what the injected OpenBackend returns. Nil means the
	// exec-only fakeTerminal; set it to h.interactive (or another fake) to
	// model an interactive or otherwise custom backend.
	openResult transport.Terminal
	// signalCh is delivered by the injected NotifySignals. Nil models a
	// signal source that never fires; a buffered channel lets tests trigger
	// graceful cancellation deterministically.
	signalCh chan os.Signal
	// sftp injection.
	runDirect func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error)
	runRelay  func(ctx context.Context, srcSession jumpserver.Session, srcAsset jumpserver.Asset, dstSession jumpserver.Session, dstAsset jumpserver.Asset, spec transfer.RelaySpec, opts transfer.Options) (transfer.Summary, error)
	// sessionByServer overrides the session returned by Login for a server
	// alias, so relay tests can give each endpoint a distinct session.
	sessionByServer map[string]*fakeSession
	// loginErrByServer makes Login fail for specific server aliases.
	loginErrByServer map[string]error
	// ssh-pipe injection.
	dialFn  func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts transportssh.DialOptions) (SSHConn, error)
	dialErr error
	relayFn func(ctx context.Context, client *xssh.Client, remoteCommand string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	sshConn *fakeSSHConn

	// recorded calls
	loginCalls           int
	loginServers         []config.Server
	lastLoginOpts        jumpserver.LoginOptions
	configExistedAtLogin bool
	mfaCalls             int
	mfaCodeSeen          string
	openCalls            int
	openBackends         []string
	openedAssets         []jumpserver.Asset
	openedSessions       []jumpserver.Session
	signalRegistrations  int
	signalStops          int
	directCalls          []directCall
	relayTransferCalls   []relayTransferCall
	dialCalls            []dialCall
	relayCalls           []relayCall
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dir := t.TempDir()
	return &testHarness{
		t:          t,
		dir:        dir,
		configPath: filepath.Join(dir, "config.yaml"),
		input:      strings.NewReader(""),
		keyring:    newFakeKeyring(),
		session:    &fakeSession{baseURL: "https://fake.invalid", sessionID: "fake-session"},
		terminal:   &fakeTerminal{},
		interactive: &fakeInteractiveTerminal{
			fakeTerminal: &fakeTerminal{},
		},
		sshConn: &fakeSSHConn{client: &xssh.Client{}},
	}
}

// deps builds the Deps injected into Run. Login mimics the library's MFA
// provider contract closely enough to test the callback wiring.
func (h *testHarness) deps() Deps {
	return Deps{
		Stdin:     h.input,
		Stdout:    &h.stdout,
		Stderr:    &h.stderr,
		StdinFile: nil, // never a real terminal in tests
		Login: func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
			h.loginCalls++
			h.loginServers = append(h.loginServers, server)
			h.lastLoginOpts = opts
			if h.authEvent != nil && opts.AuthObserver != nil {
				opts.AuthObserver(*h.authEvent)
			}
			session := h.session
			if override, ok := h.sessionByServer[server.Name]; ok && override != nil {
				session = override
			}
			if _, statErr := os.Stat(h.configPath); statErr == nil {
				h.configExistedAtLogin = true
			}
			if h.onLogin != nil {
				h.onLogin()
			}
			if h.requireMFA {
				h.mfaCalls++
				if opts.MFA == nil {
					return nil, &jumpserver.MFARequiredError{
						Message: "MFA required but no otp_secret configured and no otp_prompt callback provided.",
					}
				}
				code, err := opts.MFA(ctx)
				if err != nil {
					return nil, fmt.Errorf("jumpserver: MFA provider failed: %w", err)
				}
				h.mfaCodeSeen = code
				if code != "123456" {
					return nil, &jumpserver.AuthError{Op: "MFA", Message: "MFA failed: invalid verification code"}
				}
			}
			if err, ok := h.loginErrByServer[server.Name]; ok && err != nil {
				return nil, err
			}
			if h.loginErr != nil {
				return nil, h.loginErr
			}
			return session, nil
		},
		OpenBackend: func(ctx context.Context, backend string, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error) {
			h.openCalls++
			h.openBackends = append(h.openBackends, backend)
			h.openedAssets = append(h.openedAssets, asset)
			h.openedSessions = append(h.openedSessions, session)
			if h.openBackendErr != nil {
				return nil, h.openBackendErr
			}
			if h.openResult != nil {
				return h.openResult, nil
			}
			return h.terminal, nil
		},
		OpenStore: func(path string) (*config.Store, error) {
			return config.OpenWithKeyring(path, h.keyring)
		},
		NotifySignals: func() (<-chan os.Signal, func()) {
			h.signalRegistrations++
			return h.signalCh, func() {
				h.signalStops++
			}
		},
		RunDirect: func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error) {
			h.directCalls = append(h.directCalls, directCall{session: session, asset: asset, spec: spec, opts: opts})
			if h.runDirect != nil {
				return h.runDirect(ctx, session, asset, spec, opts)
			}
			direction := "download"
			if spec.IsUpload {
				direction = "upload"
			}
			return transfer.Summary{
				Direction:  direction,
				Files:      1,
				Tasks:      1,
				Workers:    opts.Workers,
				TotalBytes: 42,
			}, nil
		},
		RunRelay: func(ctx context.Context, srcSession jumpserver.Session, srcAsset jumpserver.Asset, dstSession jumpserver.Session, dstAsset jumpserver.Asset, spec transfer.RelaySpec, opts transfer.Options) (transfer.Summary, error) {
			h.relayTransferCalls = append(h.relayTransferCalls, relayTransferCall{
				srcSession: srcSession,
				srcAsset:   srcAsset,
				dstSession: dstSession,
				dstAsset:   dstAsset,
				spec:       spec,
				opts:       opts,
			})
			if h.runRelay != nil {
				return h.runRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, spec, opts)
			}
			return transfer.Summary{
				Direction:  "relay",
				Files:      1,
				Tasks:      1,
				Workers:    opts.Workers,
				TotalBytes: 77,
			}, nil
		},
		Dial: func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts transportssh.DialOptions) (SSHConn, error) {
			h.dialCalls = append(h.dialCalls, dialCall{session: session, asset: asset, opts: opts})
			if h.dialFn != nil {
				return h.dialFn(ctx, session, asset, opts)
			}
			if h.dialErr != nil {
				return nil, h.dialErr
			}
			return h.sshConn, nil
		},
		RelayBridge: func(ctx context.Context, client *xssh.Client, remoteCommand string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
			h.relayCalls = append(h.relayCalls, relayCall{
				client:        client,
				remoteCommand: remoteCommand,
				stdin:         stdin,
				stdout:        stdout,
				stderr:        stderr,
			})
			if h.relayFn != nil {
				return h.relayFn(ctx, client, remoteCommand, stdin, stdout, stderr)
			}
			return 0, nil
		},
	}
}

// run invokes the CLI with the harness streams and returns its exit code.
// Output buffers are reset for each invocation.
func (h *testHarness) run(args ...string) int {
	h.t.Helper()
	h.stdout.Reset()
	h.stderr.Reset()
	return Run(context.Background(), args, h.deps())
}

// runWithInput sets stdin for the next invocation and runs the CLI.
func (h *testHarness) runWithInput(input string, args ...string) int {
	h.t.Helper()
	h.input = strings.NewReader(input)
	return h.run(args...)
}

func (h *testHarness) out() string      { return h.stdout.String() }
func (h *testHarness) errOut() string   { return h.stderr.String() }
func (h *testHarness) combined() string { return h.out() + h.errOut() }

// writeConfig writes body to the harness config path with mode 0600.
func (h *testHarness) writeConfig(body string) {
	h.t.Helper()
	if err := os.WriteFile(h.configPath, []byte(body), 0o600); err != nil {
		h.t.Fatalf("write test config: %v", err)
	}
}

// writeDefaultConfig writes defaultTestConfig.
func (h *testHarness) writeDefaultConfig() {
	h.t.Helper()
	h.writeConfig(defaultTestConfig)
}

// readConfig returns the raw config file bytes.
func (h *testHarness) readConfig() string {
	h.t.Helper()
	data, err := os.ReadFile(h.configPath)
	if err != nil {
		h.t.Fatalf("read test config: %v", err)
	}
	return string(data)
}

// configMode returns the config file permissions.
func (h *testHarness) configMode() os.FileMode {
	h.t.Helper()
	info, err := os.Stat(h.configPath)
	if err != nil {
		h.t.Fatalf("stat test config: %v", err)
	}
	return info.Mode().Perm()
}

// requireConfigMode fails when the config file's POSIX permission bits differ
// from want. Windows does not expose POSIX mode bits (the config lives inside
// the user profile), so this assertion stays Unix-only instead of being
// weakened on Linux/macOS.
func (h *testHarness) requireConfigMode(want os.FileMode) {
	h.t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if got := h.configMode(); got != want {
		h.t.Errorf("config mode = %o, want %04o", got, want)
	}
}

// requireConfigModeUnchanged fails when the config file's POSIX permission
// bits are not want or changed from before. It applies the same Unix-only rule
// as requireConfigMode.
func (h *testHarness) requireConfigModeUnchanged(before, want os.FileMode) {
	h.t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if got := h.configMode(); got != before || got != want {
		h.t.Errorf("config mode = %o, want %04o unchanged (was %04o)", got, want, before)
	}
}

// loadConfig reads the harness config through a store backed by the fake
// keyring, so assertions never touch the real OS keyring.
func (h *testHarness) loadConfig() *config.Config {
	h.t.Helper()
	store, err := config.OpenWithKeyring(h.configPath, h.keyring)
	if err != nil {
		h.t.Fatalf("open test config: %v", err)
	}
	cfg, err := store.Load()
	if err != nil {
		h.t.Fatalf("load test config: %v", err)
	}
	return cfg
}

// resolveServerFor reads one server's plaintext credentials through the fake
// keyring.
func (h *testHarness) resolveServerFor(alias string) config.Server {
	h.t.Helper()
	store, err := config.OpenWithKeyring(h.configPath, h.keyring)
	if err != nil {
		h.t.Fatalf("open test config: %v", err)
	}
	server, err := store.Resolve(alias)
	if err != nil {
		h.t.Fatalf("resolve test server %q: %v", alias, err)
	}
	return server
}

// requireExit fails the test with the captured streams when got != want.
func (h *testHarness) requireExit(got, want int) {
	h.t.Helper()
	if got != want {
		h.t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", got, want, h.out(), h.errOut())
	}
}

// requireContains fails when sub is absent from got.
func requireContains(t *testing.T, label, got, sub string) {
	t.Helper()
	if !strings.Contains(got, sub) {
		t.Errorf("%s missing %q:\n%s", label, sub, got)
	}
}

// requireNotContains fails when sub is present in got.
func requireNotContains(t *testing.T, label, got, sub string) {
	t.Helper()
	if strings.Contains(got, sub) {
		t.Errorf("%s unexpectedly contains %q:\n%s", label, sub, got)
	}
}

// errFake is a sentinel used for injected failures.
var errFake = errors.New("injected fake failure")
