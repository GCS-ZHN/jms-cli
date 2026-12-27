package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// TestMain isolates the platform default config path for the whole test
// binary. Without this, a tool call with config_path="" could resolve the
// user's real config under ~/Library/Application Support/jms or
// ~/.config/jms. Tests that need a platform default install one explicitly.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "jms-mcp-test-platform-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mcp tests: create isolated config dir: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("XDG_CONFIG_HOME", dir)
	os.Setenv("HOME", dir)
	// Fail fast if the isolation did not take effect: no test may resolve the
	// user's real config.
	if resolved, err := config.DefaultPath(); err != nil || !strings.HasPrefix(resolved, dir) {
		fmt.Fprintf(os.Stderr, "mcp tests: platform config %q escaped isolation dir %q: %v\n", resolved, dir, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// Test configuration. Passwords and OTP secrets are distinctive so tests can
// prove they never appear in tool output or error text.
const (
	prodPassword = "prod-PASSWORD-marker-111"
	prodOTP      = "prod-OTP-marker-222"
	devPassword  = "dev-PASSWORD-marker-333"

	twoServerConfig = `version: 1.0
default: prod
servers:
  prod:
    host: jms.example.com
    username: alice
    password: prod-PASSWORD-marker-111
    otp_secret: prod-OTP-marker-222
  dev:
    host: dev.example.com
    username: bob
    password: dev-PASSWORD-marker-333
`

	// twoServerConfigOutput is the exact Python `jms_config_list` output for
	// twoServerConfig, with aliases sorted (Go maps have no YAML order).
	twoServerConfigOutput = "dev              dev.example.com                  bob\n" +
		"prod             jms.example.com                  alice            *"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// setPlatformConfig installs content as the platform default config for this
// test by pointing XDG_CONFIG_HOME and HOME at temporary directories. It
// returns the resulting config path.
func setPlatformConfig(t *testing.T, content string) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(base, "jms", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir platform config dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write platform config: %v", err)
	}
	return path
}

// loginCall records one fake login.
type loginCall struct {
	server  config.Server
	opts    jumpserver.LoginOptions
	session *fakeSession
}

type listCall struct {
	session *fakeSession
	server  string
	keyword string
	limit   int
}

type resolveCall struct {
	session  *fakeSession
	server   string
	asset    string
	account  string
	protocol string
}

type openCall struct {
	backend string
	session *fakeSession
	asset   jumpserver.Asset
}

type directCall struct {
	session jumpserver.Session
	asset   jumpserver.Asset
	spec    transfer.TransferSpec
	opts    transfer.Options
}

type relayCall struct {
	srcSession jumpserver.Session
	srcAsset   jumpserver.Asset
	dstSession jumpserver.Session
	dstAsset   jumpserver.Asset
	spec       transfer.RelaySpec
	opts       transfer.Options
}

// fakeEnv is the injectable test environment. Every recorded slice and
// behavior field is guarded by mu so concurrent tool calls are race-clean.
type fakeEnv struct {
	mu sync.Mutex

	// Config store.
	openConfig      func(path string) (*config.Store, error)
	openConfigCalls []string

	// Login and sessions.
	loginErr   error
	nilSession bool
	logins     []loginCall
	assets     []jumpserver.Asset
	listErr    error
	resolveErr error
	resolveFn  func(session *fakeSession, asset, account, protocol string) (jumpserver.Asset, error)
	sessionID  string // prefix for generated session IDs
	listCalls  []listCall
	resolveLog []resolveCall

	// Backend and terminal.
	openErr      error
	nilTerminal  bool
	openCalls    []openCall
	terminals    []*fakeTerminal
	execResult   transport.ExecResult
	execErr      error
	terminalName string
	execHold     time.Duration

	// Transfers.
	directErr   error
	directCalls []directCall
	relayErr    error
	relayCalls  []relayCall
	directHook  func(call directCall) (transfer.Summary, error)
	relayHook   func(call relayCall) (transfer.Summary, error)
}

func newFakeEnv() *fakeEnv {
	return &fakeEnv{
		execResult: transport.ExecResult{Stdout: []byte("ok\n")},
	}
}

func (f *fakeEnv) deps() Deps {
	return Deps{
		OpenConfig:  f.openStore,
		Login:       f.login,
		OpenBackend: f.openBackend,
		Direct:      f.direct,
		Relay:       f.relay,
	}
}

func (f *fakeEnv) openStore(path string) (*config.Store, error) {
	f.mu.Lock()
	f.openConfigCalls = append(f.openConfigCalls, path)
	open := f.openConfig
	f.mu.Unlock()
	if open != nil {
		return open(path)
	}
	return config.Open(path)
}

func (f *fakeEnv) login(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins = append(f.logins, loginCall{server: server, opts: opts})
	if f.loginErr != nil {
		return nil, f.loginErr
	}
	if f.nilSession {
		return nil, nil
	}
	id := fmt.Sprintf("session-%d", len(f.logins))
	if f.sessionID != "" {
		id = fmt.Sprintf("%s-%d", f.sessionID, len(f.logins))
	}
	session := &fakeSession{env: f, server: server, id: id}
	f.logins[len(f.logins)-1].session = session
	return session, nil
}

// fakeSession implements jumpserver.Session with recorded behavior.
type fakeSession struct {
	env    *fakeEnv
	server config.Server
	id     string
}

func (s *fakeSession) BaseURL() string   { return s.server.BaseURL() }
func (s *fakeSession) SessionID() string { return s.id }

func (s *fakeSession) ListAssets(ctx context.Context, keyword string, limit int) ([]jumpserver.Asset, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.env.mu.Lock()
	defer s.env.mu.Unlock()
	s.env.listCalls = append(s.env.listCalls, listCall{
		session: s, server: s.server.Name, keyword: keyword, limit: limit,
	})
	if s.env.listErr != nil {
		return nil, s.env.listErr
	}
	out := make([]jumpserver.Asset, len(s.env.assets))
	copy(out, s.env.assets)
	return out, nil
}

func (s *fakeSession) ResolveAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	if err := ctx.Err(); err != nil {
		return jumpserver.Asset{}, err
	}
	s.env.mu.Lock()
	s.env.resolveLog = append(s.env.resolveLog, resolveCall{
		session: s, server: s.server.Name, asset: name, account: account, protocol: protocol,
	})
	resolveErr := s.env.resolveErr
	resolveFn := s.env.resolveFn
	s.env.mu.Unlock()
	if resolveErr != nil {
		return jumpserver.Asset{}, resolveErr
	}
	if resolveFn != nil {
		return resolveFn(s, name, account, protocol)
	}
	return jumpserver.Asset{
		ID: "id-" + name, Name: name, Address: "10.0.0.10",
		Account: "@USER", Protocol: "ssh",
	}, nil
}

func (s *fakeSession) CreateConnectionToken(context.Context, jumpserver.Asset, string, string) (jumpserver.Token, error) {
	return jumpserver.Token{}, errors.New("fake session: CreateConnectionToken is not used")
}

// fakeTerminal implements transport.Terminal and records every call.
type fakeTerminal struct {
	env     *fakeEnv
	backend string

	mu          sync.Mutex
	execCalls   int
	commands    []string
	timeouts    []time.Duration
	deadlines   []time.Time
	hasDeadline []bool
	closed      bool
	closeCalls  int
	result      transport.ExecResult
	err         error
	hold        time.Duration
}

func (f *fakeEnv) openBackend(ctx context.Context, backend string, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fakeSession, _ := session.(*fakeSession)
	f.openCalls = append(f.openCalls, openCall{backend: backend, session: fakeSession, asset: asset})
	if f.openErr != nil {
		return nil, f.openErr
	}
	if f.nilTerminal {
		return nil, nil
	}
	name := f.terminalName
	if name == "" {
		name = "ssh"
	}
	term := &fakeTerminal{
		env: f, backend: name, result: f.execResult, err: f.execErr, hold: f.execHold,
	}
	f.terminals = append(f.terminals, term)
	return term, nil
}

func (t *fakeTerminal) Execute(ctx context.Context, command string, opts transport.ExecOptions) (transport.ExecResult, error) {
	deadline, hasDeadline := ctx.Deadline()

	t.mu.Lock()
	t.execCalls++
	t.commands = append(t.commands, command)
	t.timeouts = append(t.timeouts, opts.Timeout)
	t.deadlines = append(t.deadlines, deadline)
	t.hasDeadline = append(t.hasDeadline, hasDeadline)
	result, err, hold := t.result, t.err, t.hold
	t.mu.Unlock()

	if hold > 0 {
		timer := time.NewTimer(hold)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	if err != nil {
		return result, err
	}
	return result, nil
}

func (t *fakeTerminal) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.closeCalls++
	return nil
}

func (t *fakeTerminal) BackendName() string { return t.backend }

func (f *fakeEnv) direct(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error) {
	if err := ctx.Err(); err != nil {
		return transfer.Summary{}, err
	}
	call := directCall{session: session, asset: asset, spec: spec, opts: opts}
	f.mu.Lock()
	f.directCalls = append(f.directCalls, call)
	hook := f.directHook
	err := f.directErr
	f.mu.Unlock()
	if hook != nil {
		return hook(call)
	}
	if err != nil {
		return transfer.Summary{}, err
	}
	direction := "download"
	if spec.IsUpload {
		direction = "upload"
	}
	return transfer.Summary{Direction: direction, Files: 1, Tasks: 1, Workers: 4, TotalBytes: 42}, nil
}

func (f *fakeEnv) relay(ctx context.Context, srcSession jumpserver.Session, srcAsset jumpserver.Asset, dstSession jumpserver.Session, dstAsset jumpserver.Asset, spec transfer.RelaySpec, opts transfer.Options) (transfer.Summary, error) {
	if err := ctx.Err(); err != nil {
		return transfer.Summary{}, err
	}
	call := relayCall{
		srcSession: srcSession, srcAsset: srcAsset,
		dstSession: dstSession, dstAsset: dstAsset,
		spec: spec, opts: opts,
	}
	f.mu.Lock()
	f.relayCalls = append(f.relayCalls, call)
	hook := f.relayHook
	err := f.relayErr
	f.mu.Unlock()
	if hook != nil {
		return hook(call)
	}
	if err != nil {
		return transfer.Summary{}, err
	}
	return transfer.Summary{Direction: "relay", Files: 1, Tasks: 1, Workers: 4, TotalBytes: 42}, nil
}

// startTestServer starts a server with the fake environment over the SDK's
// in-memory transports and returns a connected, initialized client session.
func startTestServer(t *testing.T, env *fakeEnv, configure func(*Options)) *sdk.ClientSession {
	t.Helper()
	return startTestServerVersion(t, env, configure, "")
}

func startTestServerVersion(t *testing.T, env *fakeEnv, configure func(*Options), protocolVersion string) *sdk.ClientSession {
	t.Helper()
	if env == nil {
		env = newFakeEnv()
	}
	opts := Options{Logger: slog.New(slog.DiscardHandler)}
	if configure != nil {
		configure(&opts)
	}
	// All protocol tests inject the fake environment; production-dependency
	// defaults are covered separately.
	opts.Deps = env.deps()

	ctx, cancel := context.WithCancel(context.Background())
	server := NewServer(opts)
	clientTransport, serverTransport := sdk.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		cancel()
		t.Fatalf("server connect: %v", err)
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "jms-test-client", Version: "test"}, nil)
	var clientOpts *sdk.ClientSessionOptions
	if protocolVersion != "" {
		clientOpts = &sdk.ClientSessionOptions{ProtocolVersion: protocolVersion}
	}
	clientSession, err := client.Connect(ctx, clientTransport, clientOpts)
	if err != nil {
		_ = serverSession.Close()
		cancel()
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		_ = clientSession.Close()
		_ = serverSession.Close()
		cancel()
	})
	return clientSession
}

func callTool(t *testing.T, session *sdk.ClientSession, name string, arguments map[string]any) *sdk.CallToolResult {
	t.Helper()
	if arguments == nil {
		arguments = map[string]any{}
	}
	result, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	if result == nil {
		t.Fatalf("CallTool(%s) returned nil result", name)
	}
	return result
}

// contentText joins all text content items of a result.
func contentText(result *sdk.CallToolResult) string {
	var parts []string
	for _, item := range result.Content {
		if text, ok := item.(*sdk.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "")
}

// onlyText asserts the result is a successful call with exactly one text
// content block and returns its text.
func onlyText(t *testing.T, result *sdk.CallToolResult) string {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected tool error result: %s", contentText(result))
	}
	if result.StructuredContent != nil {
		t.Fatalf("unexpected structured content %#v; results must be text only", result.StructuredContent)
	}
	if len(result.Content) != 1 {
		t.Fatalf("content count = %d, want 1", len(result.Content))
	}
	text, ok := result.Content[0].(*sdk.TextContent)
	if !ok {
		t.Fatalf("content[0] type = %T, want *mcp.TextContent", result.Content[0])
	}
	return text.Text
}

func requireContains(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to contain %q", what, got, want)
	}
}

func requireNotContains(t *testing.T, what, got, unwanted string) {
	t.Helper()
	if strings.Contains(got, unwanted) {
		t.Errorf("%s = %q, must not contain %q", what, got, unwanted)
	}
}

// captureStdout captures writes to os.Stdout while fn runs. Tests using it
// must not run in parallel and must not log concurrently.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	original := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = original }()

	fn()
	if err := writer.Close(); err != nil {
		t.Fatalf("close stdout pipe: %v", err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stdout pipe: %v", err)
	}
	_ = reader.Close()
	return string(data)
}

// noKeyring fails the test if any of its methods are called.
type noKeyring struct {
	mu    sync.Mutex
	calls []string
}

func (k *noKeyring) record(op string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, op)
}

func (k *noKeyring) callCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.calls)
}

func (k *noKeyring) Set(account, secret string) error {
	k.record("set:" + account)
	return errors.New("keyring must not be used")
}

func (k *noKeyring) Get(account string) (string, error) {
	k.record("get:" + account)
	return "", errors.New("keyring must not be used")
}

func (k *noKeyring) Delete(account string) error {
	k.record("delete:" + account)
	return errors.New("keyring must not be used")
}
