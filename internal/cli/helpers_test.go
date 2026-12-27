package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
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
		asset.Account = "@USER"
	}
	if asset.Protocol == "" {
		asset.Protocol = "ssh"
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
	loginErr       error
	openBackendErr error
	requireMFA     bool
	// openResult is what the injected OpenBackend returns. Nil means the
	// exec-only fakeTerminal; set it to h.interactive (or another fake) to
	// model an interactive or otherwise custom backend.
	openResult transport.Terminal
	// signalCh is delivered by the injected NotifySignals. Nil models a
	// signal source that never fires; a buffered channel lets tests trigger
	// graceful cancellation deterministically.
	signalCh chan os.Signal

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
			if _, statErr := os.Stat(h.configPath); statErr == nil {
				h.configExistedAtLogin = true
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
			if h.loginErr != nil {
				return nil, h.loginErr
			}
			return h.session, nil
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
