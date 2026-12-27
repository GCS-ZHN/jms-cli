package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

var testAsset = jumpserver.Asset{
	ID:       "asset-1",
	Name:     "demo-asset",
	Address:  "10.0.0.1",
	Platform: "Linux",
	Type:     "server",
	OrgID:    "org-1",
	Account:  "@USER",
	Protocol: "ssh",
}

// fakeSession implements jumpserver.Session with deterministic, single-use
// tokens: call N issues ID "token-N" and value "secret-N".
type fakeSession struct {
	baseURL string

	mu             sync.Mutex
	tokenCalls     int
	tokens         []jumpserver.Token
	protocols      []string
	connectMethods []string
	assets         []jumpserver.Asset
	failTokenCalls map[int]error
}

func newFakeSession(baseURL string) *fakeSession {
	return &fakeSession{baseURL: baseURL}
}

func (f *fakeSession) BaseURL() string { return f.baseURL }

func (f *fakeSession) SessionID() string { return "test-session-id" }

func (f *fakeSession) ListAssets(context.Context, string, int) ([]jumpserver.Asset, error) {
	return nil, errors.New("fakeSession.ListAssets is not used by these tests")
}

func (f *fakeSession) ResolveAsset(context.Context, string, string, string) (jumpserver.Asset, error) {
	return jumpserver.Asset{}, errors.New("fakeSession.ResolveAsset is not used by these tests")
}

func (f *fakeSession) CreateConnectionToken(
	ctx context.Context,
	asset jumpserver.Asset,
	protocol, connectMethod string,
) (jumpserver.Token, error) {
	if err := ctx.Err(); err != nil {
		return jumpserver.Token{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.tokenCalls++
	call := f.tokenCalls
	f.protocols = append(f.protocols, protocol)
	f.connectMethods = append(f.connectMethods, connectMethod)
	f.assets = append(f.assets, asset)
	if err := f.failTokenCalls[call]; err != nil {
		return jumpserver.Token{}, err
	}

	token := jumpserver.Token{
		ID:    fmt.Sprintf("token-%d", call),
		Value: fmt.Sprintf("secret-%d", call),
	}
	f.tokens = append(f.tokens, token)
	return token, nil
}

func (f *fakeSession) tokenCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenCalls
}

type tokenSnapshot struct {
	calls          int
	tokens         []jumpserver.Token
	protocols      []string
	connectMethods []string
	assets         []jumpserver.Asset
}

func (f *fakeSession) snapshot() tokenSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return tokenSnapshot{
		calls:          f.tokenCalls,
		tokens:         append([]jumpserver.Token(nil), f.tokens...),
		protocols:      append([]string(nil), f.protocols...),
		connectMethods: append([]string(nil), f.connectMethods...),
		assets:         append([]jumpserver.Asset(nil), f.assets...),
	}
}

// acceptTokenCall returns a password check that accepts "JMS-token-N" /
// "secret-N" for calls allowed by allow. A nil allow accepts every call.
func acceptTokenCall(allow func(call int) bool) func(user, password string) bool {
	return func(user, password string) bool {
		suffix, ok := strings.CutPrefix(user, "JMS-token-")
		if !ok {
			return false
		}
		call, err := strconv.Atoi(suffix)
		if err != nil || call <= 0 {
			return false
		}
		if allow != nil && !allow(call) {
			return false
		}
		return password == fmt.Sprintf("secret-%d", call)
	}
}

// testExec is the server-side view of one exec command. A handler writes
// output and may set exitCode, suppressExit or dropConn; the harness sends the
// exit status and closes the channel afterwards.
type testExec struct {
	server       *testServer
	conn         *xssh.ServerConn
	ch           xssh.Channel
	connID       int
	command      string
	exitCode     int
	suppressExit bool
	dropConn     bool
}

func (ex *testExec) write(s string) {
	_, _ = io.WriteString(ex.ch, s)
}

func (ex *testExec) writeErr(s string) {
	_, _ = io.WriteString(ex.ch.Stderr(), s)
}

// testShell is the server-side view of one interactive shell session.
type testShell struct {
	server *testServer
	conn   *xssh.ServerConn
	ch     xssh.Channel
	connID int
	term   string
	cols   int
	rows   int
}

func (sh *testShell) write(s string) {
	_, _ = io.WriteString(sh.ch, s)
}

func (sh *testShell) recordInput(p []byte) {
	sh.server.appendShellInput(p)
}

type ptyRecord struct {
	connID int
	term   string
	cols   int
	rows   int
}

type windowChangeRecord struct {
	connID int
	cols   int
	rows   int
}

type authAttempt struct {
	user     string
	password string
	connID   int
}

// testServer is an in-process KoKo stand-in that authenticates with
// JMS-{token} / password, rotates its host key per connection (ephemeral keys
// like KoKo), answers exec channels and counts keepalive global requests.
type testServer struct {
	t            *testing.T
	ln           net.Listener
	hostKeys     []xssh.Signer
	acceptAuth   func(user, password string) bool
	handler      func(*testExec)
	shellHandler func(*testShell)

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu             sync.Mutex
	failConns      int
	connSeq        int
	conns          map[*xssh.ServerConn]struct{}
	authAttempts   []authAttempt
	keepalives     int
	execCount      int
	activeExecs    int
	maxActiveExecs int
	rejectPTY      bool
	rejectShell    bool
	ptyRequests    []ptyRecord
	windowChanges  []windowChangeRecord
	shellInput     []byte
	shellCount     int
	sessionCount   int
}

func newTestHostKey(t *testing.T) xssh.Signer {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 host key: %v", err)
	}
	signer, err := xssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("signer from host key: %v", err)
	}
	return signer
}

func newTestServer(
	t *testing.T,
	acceptAuth func(user, password string) bool,
	handler func(*testExec),
) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return startTestServer(t, ln, acceptAuth, handler)
}

// newTestServerOn tries to bind the in-process KoKo stand-in to a specific
// address (used to exercise exported Dial/Open over the real default port).
// It returns the listen error instead of failing so callers can skip when the
// fixed port is unavailable.
func newTestServerOn(
	t *testing.T,
	addr string,
	acceptAuth func(user, password string) bool,
	handler func(*testExec),
) (*testServer, error) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return startTestServer(t, ln, acceptAuth, handler), nil
}

func startTestServer(
	t *testing.T,
	ln net.Listener,
	acceptAuth func(user, password string) bool,
	handler func(*testExec),
) *testServer {
	t.Helper()
	s := &testServer{
		t:          t,
		ln:         ln,
		hostKeys:   []xssh.Signer{newTestHostKey(t), newTestHostKey(t)},
		acceptAuth: acceptAuth,
		handler:    handler,
		conns:      make(map[*xssh.ServerConn]struct{}),
		done:       make(chan struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.acceptLoop()
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *testServer) addr() string { return s.ln.Addr().String() }

func (s *testServer) dialer() func(ctx context.Context, network, address string) (net.Conn, error) {
	addr := s.addr()
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

// dialerExpecting records the address the backend asked for (to verify the
// default KoKo port) but connects to the local test listener.
func (s *testServer) dialerExpecting(t *testing.T, wantNetwork, wantAddr string) func(ctx context.Context, network, address string) (net.Conn, error) {
	t.Helper()
	addr := s.addr()
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != wantNetwork {
			t.Errorf("dial network = %q, want %q", network, wantNetwork)
		}
		if address != wantAddr {
			t.Errorf("dial address = %q, want %q", address, wantAddr)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (s *testServer) failNextConnections(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failConns = n
}

func (s *testServer) authRecords() []authAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]authAttempt(nil), s.authAttempts...)
}

func (s *testServer) keepaliveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepalives
}

func (s *testServer) execCountValue() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execCount
}

func (s *testServer) maxActive() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxActiveExecs
}

func (s *testServer) setShellHandler(handler func(*testShell)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shellHandler = handler
}

func (s *testServer) setRejectPTY(reject bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectPTY = reject
}

func (s *testServer) setRejectShell(reject bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectShell = reject
}

func (s *testServer) appendShellInput(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shellInput = append(s.shellInput, p...)
}

func (s *testServer) shellInputBytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.shellInput...)
}

func (s *testServer) ptyRecordings() []ptyRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ptyRecord(nil), s.ptyRequests...)
}

func (s *testServer) windowChangeRecordings() []windowChangeRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]windowChangeRecord(nil), s.windowChanges...)
}

func (s *testServer) shellCountValue() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shellCount
}

func (s *testServer) sessionCountValue() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionCount
}

// closeConnections drops every authenticated connection from the server side,
// simulating a peer/network failure while the client is idle or executing.
func (s *testServer) closeConnections() {
	s.mu.Lock()
	conns := make([]*xssh.ServerConn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (s *testServer) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.ln.Close()

		s.mu.Lock()
		conns := make([]*xssh.ServerConn, 0, len(s.conns))
		for conn := range s.conns {
			conns = append(conns, conn)
		}
		s.mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		s.wg.Wait()
	})
}

func (s *testServer) acceptLoop() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}

		s.mu.Lock()
		fail := s.failConns > 0
		if fail {
			s.failConns--
		}
		connID := s.connSeq
		s.connSeq++
		s.mu.Unlock()

		if fail {
			// Drop the TCP connection before the SSH handshake completes.
			_ = nc.Close()
			continue
		}

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(nc, connID)
		}()
	}
}

func (s *testServer) serveConn(nc net.Conn, connID int) {
	hostKey := s.hostKeys[connID%len(s.hostKeys)]
	acceptAuth := s.acceptAuth

	config := &xssh.ServerConfig{
		PasswordCallback: func(c xssh.ConnMetadata, password []byte) (*xssh.Permissions, error) {
			user := c.User()
			pass := string(password)
			s.mu.Lock()
			s.authAttempts = append(s.authAttempts, authAttempt{user: user, password: pass, connID: connID})
			s.mu.Unlock()
			if acceptAuth != nil && acceptAuth(user, pass) {
				return nil, nil
			}
			return nil, errors.New("invalid credentials")
		},
	}
	config.AddHostKey(hostKey)

	conn, chans, reqs, err := xssh.NewServerConn(nc, config)
	if err != nil {
		_ = nc.Close()
		return
	}
	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	reqsDone := make(chan struct{})
	go func() {
		defer close(reqsDone)
		for req := range reqs {
			if req.Type == keepaliveRequest {
				s.mu.Lock()
				s.keepalives++
				s.mu.Unlock()
			}
			// Reply failure like OpenSSH does for unknown global requests.
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(xssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func(ch xssh.Channel, chReqs <-chan *xssh.Request) {
			defer s.wg.Done()
			s.serveSession(conn, ch, chReqs, connID)
		}(ch, chReqs)
	}
	<-reqsDone
}

func (s *testServer) serveSession(
	conn *xssh.ServerConn,
	ch xssh.Channel,
	reqs <-chan *xssh.Request,
	connID int,
) {
	defer func() { _ = ch.Close() }()

	s.mu.Lock()
	s.sessionCount++
	s.mu.Unlock()

	var (
		ptyTerm          string
		ptyCols, ptyRows int
	)

	for req := range reqs {
		switch req.Type {
		case "pty-req":
			var payload struct {
				Term    string
				Columns uint32
				Rows    uint32
				Width   uint32
				Height  uint32
				Modes   string
			}
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			ptyTerm = payload.Term
			ptyCols = int(payload.Columns)
			ptyRows = int(payload.Rows)
			s.mu.Lock()
			reject := s.rejectPTY
			if !reject {
				s.ptyRequests = append(s.ptyRequests, ptyRecord{
					connID: connID,
					term:   payload.Term,
					cols:   ptyCols,
					rows:   ptyRows,
				})
			}
			s.mu.Unlock()
			if reject {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		case "window-change":
			var payload struct {
				Columns uint32
				Rows    uint32
				Width   uint32
				Height  uint32
			}
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			ptyCols = int(payload.Columns)
			ptyRows = int(payload.Rows)
			s.mu.Lock()
			s.windowChanges = append(s.windowChanges, windowChangeRecord{
				connID: connID,
				cols:   ptyCols,
				rows:   ptyRows,
			})
			s.mu.Unlock()
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		case "shell":
			s.mu.Lock()
			reject := s.rejectShell
			handler := s.shellHandler
			if !reject {
				s.shellCount++
			}
			s.mu.Unlock()
			if reject {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			if handler != nil {
				sh := &testShell{
					server: s,
					conn:   conn,
					ch:     ch,
					connID: connID,
					term:   ptyTerm,
					cols:   ptyCols,
					rows:   ptyRows,
				}
				s.wg.Add(1)
				go func() {
					defer s.wg.Done()
					handler(sh)
				}()
			}
			// Keep servicing channel requests (window-change) until the
			// channel closes; the shell handler runs concurrently.

		case "exec":
			var payload struct{ Command string }
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			s.runExec(conn, ch, connID, payload.Command)
			return

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

// runExec runs one exec command synchronously on its session channel and sends
// the exit status afterwards.
func (s *testServer) runExec(
	conn *xssh.ServerConn,
	ch xssh.Channel,
	connID int,
	command string,
) {
	ex := &testExec{
		server:  s,
		conn:    conn,
		ch:      ch,
		connID:  connID,
		command: command,
	}

	s.mu.Lock()
	s.execCount++
	s.activeExecs++
	if s.activeExecs > s.maxActiveExecs {
		s.maxActiveExecs = s.activeExecs
	}
	handler := s.handler
	s.mu.Unlock()

	if handler != nil {
		handler(ex)
	}

	s.mu.Lock()
	s.activeExecs--
	s.mu.Unlock()

	if ex.dropConn {
		_ = conn.Close()
		return
	}
	if !ex.suppressExit {
		exit := struct{ Status uint32 }{Status: uint32(ex.exitCode)}
		_, _ = ch.SendRequest("exit-status", false, xssh.Marshal(&exit))
	}
}

// stallServer accepts TCP connections and never speaks SSH, simulating a
// server or middlebox that hangs during the handshake.
type stallServer struct {
	ln        net.Listener
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
	mu        sync.Mutex
	conns     map[net.Conn]struct{}
}

func newStallServer(t *testing.T) *stallServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &stallServer{
		ln:    ln,
		done:  make(chan struct{}),
		conns: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns[nc] = struct{}{}
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				<-s.done
				_ = nc.Close()
			}()
		}
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *stallServer) addr() string { return s.ln.Addr().String() }

func (s *stallServer) dialer() func(ctx context.Context, network, address string) (net.Conn, error) {
	addr := s.addr()
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (s *stallServer) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.ln.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
}

func testOptions(srv *testServer) openOptions {
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()
	return opts
}

func openTestTerminal(t *testing.T, session jumpserver.Session, opts openOptions) *terminal {
	t.Helper()
	term, err := open(context.Background(), session, testAsset, opts)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	t.Cleanup(func() {
		if err := term.Close(); err != nil {
			t.Errorf("terminal Close: %v", err)
		}
	})
	return term
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", timeout)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func assertNoSecretLeak(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error()
	for _, secret := range secrets {
		if strings.Contains(msg, secret) {
			t.Errorf("error leaks secret %q: %s", secret, msg)
		}
	}
}

func TestDefaultOptionsAndHostParsing(t *testing.T) {
	opts := defaultOpenOptions()
	if opts.kokoPort != KokoSSHPort {
		t.Errorf("kokoPort = %d, want KokoSSHPort (%d)", opts.kokoPort, KokoSSHPort)
	}
	if KokoSSHPort != 2222 {
		t.Errorf("KokoSSHPort = %d, want 2222", KokoSSHPort)
	}
	if DefaultConnectTimeout != 15*time.Second {
		t.Errorf("DefaultConnectTimeout = %v, want 15s", DefaultConnectTimeout)
	}
	if DefaultKeepaliveInterval != 30*time.Second {
		t.Errorf("DefaultKeepaliveInterval = %v, want 30s", DefaultKeepaliveInterval)
	}
	if DefaultCommandTimeout != 30*time.Second {
		t.Errorf("DefaultCommandTimeout = %v, want 30s", DefaultCommandTimeout)
	}
	if opts.hostKeyCallback == nil {
		t.Fatal("default host key callback is nil")
	}
	// The explicit trust-any callback must accept KoKo host keys.
	if err := opts.hostKeyCallback("jump.example.com", &net.TCPAddr{}, nil); err != nil {
		t.Errorf("trustAnyHostKey rejected a host key: %v", err)
	}
	// Zero-valued options must fall back to the production defaults.
	filled := openOptions{}.withDefaults()
	if filled.kokoPort != 2222 || filled.ConnectTimeout != DefaultConnectTimeout ||
		filled.KeepaliveInterval != DefaultKeepaliveInterval ||
		filled.abortGrace != defaultAbortGrace || filled.dial == nil || filled.hostKeyCallback == nil {
		t.Errorf("openOptions{}.withDefaults() = %+v, want production defaults", filled)
	}
	if filled.Protocol != "ssh" || filled.ConnectMethod != "web_cli" {
		t.Errorf("default token options = (%q, %q), want (ssh, web_cli)",
			filled.Protocol, filled.ConnectMethod)
	}

	hostCases := []struct {
		baseURL string
		want    string
		wantErr bool
	}{
		{baseURL: "https://jump.example.com", want: "jump.example.com"},
		{baseURL: "http://jump.example.com:8080/base/path", want: "jump.example.com"},
		{baseURL: "https://[2001:db8::1]:8443", want: "2001:db8::1"},
		{baseURL: "jump.example.com", want: "jump.example.com"},
		{baseURL: "  https://jump.example.com/  ", want: "jump.example.com"},
		{baseURL: "", wantErr: true},
		{baseURL: "   ", wantErr: true},
		{baseURL: "https://", wantErr: true},
	}
	for _, tc := range hostCases {
		got, err := jumpServerHost(tc.baseURL)
		if tc.wantErr {
			if err == nil {
				t.Errorf("jumpServerHost(%q) = %q, want error", tc.baseURL, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("jumpServerHost(%q) error: %v", tc.baseURL, err)
			continue
		}
		if got != tc.want {
			t.Errorf("jumpServerHost(%q) = %q, want %q", tc.baseURL, got, tc.want)
		}
	}
}

func TestOpenAndExecuteSuccess(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		if ex.command != "echo hello" {
			ex.writeErr("unexpected command: " + ex.command + "\n")
			ex.exitCode = 2
			return
		}
		ex.write("hello\n")
		ex.writeErr("warning\n")
	})

	sess := newFakeSession("https://jump.example.com:443")
	opts := defaultOpenOptions()
	// Verify the production path asks for port 2222, not the HTTP(S) port.
	opts.dial = srv.dialerExpecting(t, "tcp", "jump.example.com:2222")

	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := term.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	if got := term.BackendName(); got != "ssh" {
		t.Errorf("BackendName() = %q, want ssh", got)
	}

	// Zero ExecOptions.Timeout exercises the 30s default.
	res, err := term.Execute(context.Background(), "echo hello", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if string(res.Stdout) != "hello\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "hello\n")
	}
	if string(res.Stderr) != "warning\n" {
		t.Errorf("Stderr = %q, want %q", res.Stderr, "warning\n")
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}

	snap := sess.snapshot()
	if snap.calls != 1 {
		t.Fatalf("token calls = %d, want 1", snap.calls)
	}
	if snap.tokens[0].ID != "token-1" || snap.tokens[0].Value != "secret-1" {
		t.Errorf("token = %+v, want token-1/secret-1", snap.tokens[0])
	}
	if snap.protocols[0] != "ssh" || snap.connectMethods[0] != "web_cli" {
		t.Errorf("token request = (%q, %q), want (ssh, web_cli)", snap.protocols[0], snap.connectMethods[0])
	}
	if snap.assets[0] != testAsset {
		t.Errorf("token asset = %+v, want %+v", snap.assets[0], testAsset)
	}

	records := srv.authRecords()
	if len(records) != 1 {
		t.Fatalf("auth attempts = %d, want 1", len(records))
	}
	if records[0].user != "JMS-token-1" || records[0].password != "secret-1" {
		t.Errorf("auth = %q/%q, want JMS-token-1/secret-1", records[0].user, records[0].password)
	}
}

func TestExecuteNonZeroExitIsNormalResult(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("partial-out\n")
		ex.writeErr("failure detail\n")
		ex.exitCode = 7
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	res, err := term.Execute(context.Background(), "false", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute returned error for non-zero exit: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("ExitCode = %d, want 7", res.ExitCode)
	}
	if string(res.Stdout) != "partial-out\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "partial-out\n")
	}
	if string(res.Stderr) != "failure detail\n" {
		t.Errorf("Stderr = %q, want %q", res.Stderr, "failure detail\n")
	}
}

func TestExecuteLargeSimultaneousStdoutAndStderr(t *testing.T) {
	const (
		chunkSize = 32 * 1024
		chunks    = 64 // 2 MiB per stream, enough to exhaust the 2 MiB channel window
	)
	stdoutChunk := bytes.Repeat([]byte("O"), chunkSize)
	stderrChunk := bytes.Repeat([]byte("E"), chunkSize)

	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < chunks; i++ {
				if _, err := ex.ch.Write(stdoutChunk); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < chunks; i++ {
				if _, err := ex.ch.Stderr().Write(stderrChunk); err != nil {
					return
				}
			}
		}()
		wg.Wait()
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := term.Execute(ctx, "big", transport.ExecOptions{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	wantLen := chunkSize * chunks
	if len(res.Stdout) != wantLen {
		t.Errorf("len(Stdout) = %d, want %d", len(res.Stdout), wantLen)
	}
	if len(res.Stderr) != wantLen {
		t.Errorf("len(Stderr) = %d, want %d", len(res.Stderr), wantLen)
	}
	if !bytes.Equal(res.Stdout, bytes.Repeat([]byte("O"), wantLen)) {
		t.Error("stdout content corrupted")
	}
	if !bytes.Equal(res.Stderr, bytes.Repeat([]byte("E"), wantLen)) {
		t.Error("stderr content corrupted")
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
}

func TestExecuteTimeoutClosesChannelAndKeepsTerminalUsable(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		switch ex.command {
		case "hang":
			ex.write("partial-out\n")
			ex.writeErr("partial-err\n")
			// Block without sending an exit status, like a hung remote command.
			<-ex.server.done
		case "after":
			ex.write("ok\n")
		default:
			ex.exitCode = 99
		}
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	start := time.Now()
	res, err := term.Execute(context.Background(), "hang", transport.ExecOptions{Timeout: 250 * time.Millisecond})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Execute succeeded, want timeout error")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("errors.Is(err, ErrTimeout) = false; err = %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err = %v", err)
	}
	if !errors.Is(err, ErrExec) {
		t.Errorf("errors.Is(err, ErrExec) = false; err = %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("timeout took %v, want a prompt return", elapsed)
	}
	if string(res.Stdout) != "partial-out\n" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "partial-out\n")
	}
	if string(res.Stderr) != "partial-err\n" {
		t.Errorf("Stderr = %q, want %q", res.Stderr, "partial-err\n")
	}

	// The timed-out channel was closed without dropping the SSH transport.
	res2, err := term.Execute(context.Background(), "after", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute after timeout: %v", err)
	}
	if string(res2.Stdout) != "ok\n" {
		t.Errorf("Stdout after timeout = %q, want %q", res2.Stdout, "ok\n")
	}
}

func TestExecuteCancelReturnsPartialAndKeepsTerminalUsable(t *testing.T) {
	partial := make(chan struct{})
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		switch ex.command {
		case "hang":
			ex.write("partial-out\n")
			ex.writeErr("partial-err\n")
			close(partial)
			<-ex.server.done
		case "after":
			ex.write("ok\n")
		default:
			ex.exitCode = 99
		}
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type execOutcome struct {
		res transport.ExecResult
		err error
	}
	done := make(chan execOutcome, 1)
	go func() {
		res, err := term.Execute(ctx, "hang", transport.ExecOptions{Timeout: 10 * time.Second})
		done <- execOutcome{res: res, err: err}
	}()

	select {
	case <-partial:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not receive the hanging command")
	}

	start := time.Now()
	cancel()

	var got execOutcome
	select {
	case got = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Execute did not return after context cancellation")
	}
	elapsed := time.Since(start)

	if got.err == nil {
		t.Fatal("Execute succeeded after cancellation, want error")
	}
	if !errors.Is(got.err, context.Canceled) {
		t.Errorf("errors.Is(err, context.Canceled) = false; err = %v", got.err)
	}
	if !errors.Is(got.err, ErrExec) {
		t.Errorf("errors.Is(err, ErrExec) = false; err = %v", got.err)
	}
	if errors.Is(got.err, ErrTimeout) {
		t.Errorf("cancellation was misclassified as a timeout: %v", got.err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("cancellation took %v, want a prompt return", elapsed)
	}
	if string(got.res.Stdout) != "partial-out\n" {
		t.Errorf("Stdout = %q, want %q", got.res.Stdout, "partial-out\n")
	}
	if string(got.res.Stderr) != "partial-err\n" {
		t.Errorf("Stderr = %q, want %q", got.res.Stderr, "partial-err\n")
	}

	res2, err := term.Execute(context.Background(), "after", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute after cancellation: %v", err)
	}
	if string(res2.Stdout) != "ok\n" {
		t.Errorf("Stdout after cancellation = %q, want %q", res2.Stdout, "ok\n")
	}
}

func TestExecuteShorterContextDeadlineWins(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		<-ex.server.done
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := term.Execute(ctx, "hang", transport.ExecOptions{Timeout: 10 * time.Second})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Execute succeeded, want deadline error")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("errors.Is(err, ErrTimeout) = false; err = %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err = %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Execute took %v; the shorter context deadline did not win", elapsed)
	}
}

func TestExecuteAlreadyCanceledContext(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("should not run\n")
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := term.Execute(ctx, "echo hi", transport.ExecOptions{Timeout: 5 * time.Second})
	if err == nil {
		t.Fatal("Execute succeeded with an already canceled context")
	}
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrExec) {
		t.Errorf("err = %v, want ErrExec wrapping context.Canceled", err)
	}
	if len(res.Stdout) != 0 || len(res.Stderr) != 0 || res.ExitCode != 0 {
		t.Errorf("result = %+v, want zero result", res)
	}
	if got := srv.execCountValue(); got != 0 {
		t.Errorf("server saw %d exec commands, want 0", got)
	}
}

func TestOpenAlreadyCanceledContextDoesNotCreateToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sess := newFakeSession("https://jump.example.com")
	var dialCalls atomic.Int32
	opts := defaultOpenOptions()
	opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalls.Add(1)
		return nil, errors.New("unexpected dial")
	}

	_, err := open(ctx, sess, testAsset, opts)
	if err == nil {
		t.Fatal("open succeeded with an already canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("errors.Is(err, context.Canceled) = false; err = %v", err)
	}
	if !errors.Is(err, ErrConnect) {
		t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
	}
	if sess.tokenCallCount() != 0 {
		t.Errorf("token calls = %d, want 0", sess.tokenCallCount())
	}
	if dialCalls.Load() != 0 {
		t.Errorf("dial calls = %d, want 0", dialCalls.Load())
	}
}

func TestOpenInvalidBaseURL(t *testing.T) {
	for _, baseURL := range []string{"", "   ", "https://"} {
		sess := newFakeSession(baseURL)
		var dialCalls atomic.Int32
		opts := defaultOpenOptions()
		opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("unexpected dial")
		}

		_, err := open(context.Background(), sess, testAsset, opts)
		if err == nil {
			t.Errorf("open(%q) succeeded, want error", baseURL)
			continue
		}
		if !errors.Is(err, ErrConnect) {
			t.Errorf("open(%q) err = %v, want ErrConnect", baseURL, err)
		}
		if sess.tokenCallCount() != 0 {
			t.Errorf("open(%q) token calls = %d, want 0", baseURL, sess.tokenCallCount())
		}
		if dialCalls.Load() != 0 {
			t.Errorf("open(%q) dial calls = %d, want 0", baseURL, dialCalls.Load())
		}
	}

	// The exported Open entry point must reject an unusable base URL before
	// touching the session or dialing anything.
	exportedSess := newFakeSession("")
	if _, err := Open(context.Background(), exportedSess, testAsset); err == nil {
		t.Error("Open with an empty base URL succeeded, want error")
	} else if !errors.Is(err, ErrConnect) {
		t.Errorf("Open with an empty base URL err = %v, want ErrConnect", err)
	}
	if exportedSess.tokenCallCount() != 0 {
		t.Errorf("Open with an empty base URL token calls = %d, want 0", exportedSess.tokenCallCount())
	}
}

func TestOpenRetriesWithFreshTokenAfterHandshakeFailure(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	srv.failNextConnections(1)

	sess := newFakeSession("https://jump.example.com")
	term := openTestTerminal(t, sess, testOptions(srv))

	snap := sess.snapshot()
	if snap.calls != 2 {
		t.Fatalf("token calls = %d, want 2", snap.calls)
	}
	if snap.tokens[0].ID == snap.tokens[1].ID || snap.tokens[0].Value == snap.tokens[1].Value {
		t.Errorf("tokens were reused across attempts: %+v", snap.tokens)
	}
	for i := range snap.protocols {
		if snap.protocols[i] != "ssh" || snap.connectMethods[i] != "web_cli" {
			t.Errorf("attempt %d token request = (%q, %q), want (ssh, web_cli)", i, snap.protocols[i], snap.connectMethods[i])
		}
	}

	records := srv.authRecords()
	if len(records) != 1 {
		t.Fatalf("auth attempts = %d, want 1 (first TCP connection was dropped pre-handshake)", len(records))
	}
	if records[0].user != "JMS-token-2" || records[0].password != "secret-2" {
		t.Errorf("auth = %q/%q, want JMS-token-2/secret-2", records[0].user, records[0].password)
	}

	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if string(res.Stdout) != "ok\n" {
		t.Errorf("Stdout = %q, want ok\\n", res.Stdout)
	}
}

func TestOpenRetriesWithFreshTokenAfterAuthFailureAndRotatedHostKey(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(func(call int) bool { return call == 2 }), func(ex *testExec) {
		ex.write("ok\n")
	})

	sess := newFakeSession("https://jump.example.com")
	term := openTestTerminal(t, sess, testOptions(srv))

	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	records := srv.authRecords()
	if len(records) != 2 {
		t.Fatalf("auth attempts = %d, want 2", len(records))
	}
	if records[0].user != "JMS-token-1" || records[0].password != "secret-1" || records[0].connID != 0 {
		t.Errorf("first auth = %+v, want JMS-token-1/secret-1 on conn 0", records[0])
	}
	if records[1].user != "JMS-token-2" || records[1].password != "secret-2" || records[1].connID != 1 {
		t.Errorf("second auth = %+v, want JMS-token-2/secret-2 on conn 1", records[1])
	}

	// Connections 0 and 1 present different (ephemeral) host keys; the
	// trust-any callback accepted the rotated key on the successful retry.
	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if string(res.Stdout) != "ok\n" {
		t.Errorf("Stdout = %q, want ok\\n", res.Stdout)
	}
}

func TestOpenRetriesWithFreshTokenAfterDialFailure(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})

	var dialCalls atomic.Int32
	opts := defaultOpenOptions()
	serverAddr := srv.addr()
	opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dialCalls.Add(1) == 1 {
			return nil, errors.New("simulated dial failure")
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", serverAddr)
	}

	sess := newFakeSession("https://jump.example.com")
	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })

	if dialCalls.Load() != 2 {
		t.Errorf("dial calls = %d, want 2", dialCalls.Load())
	}
	snap := sess.snapshot()
	if snap.calls != 2 {
		t.Fatalf("token calls = %d, want 2 (fresh token for each attempt)", snap.calls)
	}
	if snap.tokens[0].ID == snap.tokens[1].ID {
		t.Errorf("same token used for both attempts: %+v", snap.tokens)
	}
	records := srv.authRecords()
	if len(records) != 1 || records[0].user != "JMS-token-2" || records[0].password != "secret-2" {
		t.Errorf("auth records = %+v, want only JMS-token-2/secret-2", records)
	}

	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil || string(res.Stdout) != "ok\n" {
		t.Fatalf("Execute = (%q, %v), want ok\\n and nil", res.Stdout, err)
	}
}

func TestOpenRetriesWithFreshTokenAfterTokenFailure(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})

	var dialCalls atomic.Int32
	serverAddr := srv.addr()
	opts := defaultOpenOptions()
	opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalls.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", serverAddr)
	}

	sess := newFakeSession("https://jump.example.com")
	sess.failTokenCalls = map[int]error{1: errors.New("token endpoint unavailable")}

	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })

	if got := sess.tokenCallCount(); got != 2 {
		t.Errorf("token calls = %d, want 2", got)
	}
	if dialCalls.Load() != 1 {
		t.Errorf("dial calls = %d, want 1 (no dial after the failed token call)", dialCalls.Load())
	}
	records := srv.authRecords()
	if len(records) != 1 || records[0].user != "JMS-token-2" {
		t.Errorf("auth records = %+v, want only JMS-token-2", records)
	}
}

func TestOpenErrorClassification(t *testing.T) {
	t.Run("token failure", func(t *testing.T) {
		sess := newFakeSession("https://jump.example.com")
		sess.failTokenCalls = map[int]error{
			1: errors.New("token endpoint unavailable"),
			2: errors.New("token endpoint still unavailable"),
		}
		var dialCalls atomic.Int32
		opts := defaultOpenOptions()
		opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("unexpected dial")
		}

		_, err := open(context.Background(), sess, testAsset, opts)
		if err == nil {
			t.Fatal("open succeeded, want token error")
		}
		if !errors.Is(err, ErrToken) {
			t.Errorf("errors.Is(err, ErrToken) = false; err = %v", err)
		}
		if errors.Is(err, ErrConnect) {
			t.Errorf("token failure misclassified as ErrConnect: %v", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Errorf("token calls = %d, want 2", got)
		}
		if dialCalls.Load() != 0 {
			t.Errorf("dial calls = %d, want 0", dialCalls.Load())
		}
		assertNoSecretLeak(t, err, "secret-1", "secret-2", "token-1", "token-2")
	})

	t.Run("dial failure", func(t *testing.T) {
		sess := newFakeSession("https://jump.example.com")
		var dialCalls atomic.Int32
		opts := defaultOpenOptions()
		opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("connection refused")
		}

		_, err := open(context.Background(), sess, testAsset, opts)
		if err == nil {
			t.Fatal("open succeeded, want connect error")
		}
		if !errors.Is(err, ErrConnect) {
			t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
		}
		if errors.Is(err, ErrToken) {
			t.Errorf("dial failure misclassified as ErrToken: %v", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Errorf("token calls = %d, want 2", got)
		}
		if dialCalls.Load() != 2 {
			t.Errorf("dial calls = %d, want 2", dialCalls.Load())
		}
		assertNoSecretLeak(t, err, "secret-1", "secret-2", "token-1", "token-2")
	})

	t.Run("handshake failure", func(t *testing.T) {
		srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
			ex.write("should not run\n")
		})
		srv.failNextConnections(2)

		sess := newFakeSession("https://jump.example.com")
		_, err := open(context.Background(), sess, testAsset, testOptions(srv))
		if err == nil {
			t.Fatal("open succeeded, want connect error")
		}
		if !errors.Is(err, ErrConnect) {
			t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
		}
		if errors.Is(err, ErrToken) {
			t.Errorf("handshake failure misclassified as ErrToken: %v", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Errorf("token calls = %d, want 2", got)
		}
		assertNoSecretLeak(t, err, "secret-1", "secret-2", "token-1", "token-2")
	})
}

func TestOpenDoesNotRetryAfterContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dialCalls atomic.Int32
	opts := defaultOpenOptions()
	opts.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalls.Add(1)
		cancel()
		return nil, errors.New("dial failed")
	}

	sess := newFakeSession("https://jump.example.com")
	_, err := open(ctx, sess, testAsset, opts)
	if err == nil {
		t.Fatal("open succeeded, want canceled error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("errors.Is(err, context.Canceled) = false; err = %v", err)
	}
	if !errors.Is(err, ErrConnect) {
		t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls = %d, want 1 (no retry after cancellation)", got)
	}
	if dialCalls.Load() != 1 {
		t.Errorf("dial calls = %d, want 1", dialCalls.Load())
	}
}

// staleTimerContext simulates the narrow window where a context deadline has
// passed but the context timer goroutine has not yet recorded
// DeadlineExceeded in Err(). A socket deadline can wake the handshake in that
// window; Open must still treat the context as ended and must not retry.
type staleTimerContext struct {
	context.Context
}

func (staleTimerContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

func (staleTimerContext) Err() error { return nil }

func TestCtxEndedErrTreatsPassedDeadlineAsEnded(t *testing.T) {
	if err := ctxEndedErr(staleTimerContext{Context: context.Background()}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ctxEndedErr(past deadline) = %v, want context.DeadlineExceeded", err)
	}
	if err := ctxEndedErr(context.Background()); err != nil {
		t.Errorf("ctxEndedErr(background) = %v, want nil", err)
	}
	live, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ctxEndedErr(live); err != nil {
		t.Errorf("ctxEndedErr(live) = %v, want nil", err)
	}
	cancel()
	if err := ctxEndedErr(live); !errors.Is(err, context.Canceled) {
		t.Errorf("ctxEndedErr(canceled) = %v, want context.Canceled", err)
	}
}

func TestOpenContextDeadlineDuringHandshake(t *testing.T) {
	stall := newStallServer(t)
	sess := newFakeSession("https://jump.example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	opts := defaultOpenOptions()
	opts.dial = stall.dialer()
	opts.ConnectTimeout = 5 * time.Second

	start := time.Now()
	_, err := open(ctx, sess, testAsset, opts)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("open succeeded against a stalled handshake")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err = %v", err)
	}
	if !errors.Is(err, ErrConnect) {
		t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls = %d, want 1 (no retry after the context ended)", got)
	}
	if elapsed > 3*time.Second {
		t.Errorf("open took %v; context deadline did not bound the handshake", elapsed)
	}
}

func TestOpenConnectTimeoutRetriesThenFails(t *testing.T) {
	stall := newStallServer(t)
	sess := newFakeSession("https://jump.example.com")

	opts := defaultOpenOptions()
	opts.dial = stall.dialer()
	opts.ConnectTimeout = 100 * time.Millisecond

	start := time.Now()
	_, err := open(context.Background(), sess, testAsset, opts)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("open succeeded against a stalled handshake")
	}
	if !errors.Is(err, ErrConnect) {
		t.Errorf("errors.Is(err, ErrConnect) = false; err = %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an internal connect timeout must not look like a caller deadline: %v", err)
	}
	if got := sess.tokenCallCount(); got != 2 {
		t.Errorf("token calls = %d, want 2 (one fresh token per attempt)", got)
	}
	if elapsed > 5*time.Second {
		t.Errorf("two bounded attempts took %v", elapsed)
	}
}

func TestNoRetryAfterCommandSent(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		switch ex.command {
		case "drop":
			ex.write("before-drop\n")
			// Drop the whole SSH connection without sending an exit status.
			ex.dropConn = true
		case "after":
			ex.write("after\n")
		default:
			ex.writeErr("unexpected command\n")
			ex.exitCode = 2
		}
	})
	sess := newFakeSession("https://jump.example.com")
	term := openTestTerminal(t, sess, testOptions(srv))

	res, err := term.Execute(context.Background(), "drop", transport.ExecOptions{Timeout: 5 * time.Second})
	if err == nil {
		t.Fatal("Execute succeeded after the connection was dropped")
	}
	if !errors.Is(err, ErrExec) {
		t.Errorf("errors.Is(err, ErrExec) = false; err = %v", err)
	}
	if errors.Is(err, ErrClosed) {
		t.Errorf("remote connection loss misclassified as ErrClosed: %v", err)
	}
	if string(res.Stdout) != "before-drop\n" {
		t.Errorf("Stdout = %q, want captured partial output %q", res.Stdout, "before-drop\n")
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls after command failure = %d, want 1 (no retry after a command was sent)", got)
	}

	// A later Execute on the dead transport fails without creating a token.
	if _, err := term.Execute(context.Background(), "after", transport.ExecOptions{Timeout: 5 * time.Second}); err == nil {
		t.Fatal("Execute succeeded on a dead transport")
	} else if !errors.Is(err, ErrExec) {
		t.Errorf("Execute on dead transport err = %v, want ErrExec", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls after second Execute = %d, want 1", got)
	}

	// Close must stay idempotent after the peer has already closed the socket.
	if err := term.Close(); err != nil {
		t.Errorf("first Close after remote drop: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestCloseIdempotentAndExecuteAfterClose(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	sess := newFakeSession("https://jump.example.com")
	term := openTestTerminal(t, sess, testOptions(srv))

	if err := term.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := term.BackendName(); got != "ssh" {
		t.Errorf("BackendName() after Close = %q, want ssh", got)
	}

	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if !errors.Is(err, ErrClosed) {
		t.Errorf("Execute after Close err = %v, want ErrClosed", err)
	}
	if len(res.Stdout) != 0 || len(res.Stderr) != 0 || res.ExitCode != 0 {
		t.Errorf("result = %+v, want zero result", res)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Errorf("token calls = %d, want 1", got)
	}
}

func TestExecuteSerializesConcurrentCalls(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		time.Sleep(5 * time.Millisecond)
		ex.write("out:" + ex.command + "\n")
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	const workers = 8
	var wg sync.WaitGroup
	results := make([]transport.ExecResult, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := fmt.Sprintf("cmd-%d", i)
			results[i], errs[i] = term.Execute(context.Background(), cmd, transport.ExecOptions{Timeout: 10 * time.Second})
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Errorf("worker %d error: %v", i, errs[i])
			continue
		}
		want := fmt.Sprintf("out:cmd-%d\n", i)
		if string(results[i].Stdout) != want {
			t.Errorf("worker %d stdout = %q, want %q", i, results[i].Stdout, want)
		}
		if results[i].ExitCode != 0 {
			t.Errorf("worker %d exit code = %d, want 0", i, results[i].ExitCode)
		}
	}
	if got := srv.maxActive(); got != 1 {
		t.Errorf("max concurrent remote execs = %d, want 1 (Execute must serialize)", got)
	}
}

func TestConcurrentCloseAndExecute(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		if ex.command == "hang" {
			<-ex.server.done
			return
		}
		ex.write("ok\n")
	})
	term := openTestTerminal(t, newFakeSession("https://jump.example.com"), testOptions(srv))

	execDone := make(chan error, 1)
	go func() {
		_, err := term.Execute(context.Background(), "hang", transport.ExecOptions{Timeout: 10 * time.Second})
		execDone <- err
	}()

	// Wait until the remote command has actually started before closing.
	waitFor(t, 3*time.Second, func() bool { return srv.execCountValue() >= 1 })

	closeErrs := make([]error, 2)
	var closeWG sync.WaitGroup
	for i := range closeErrs {
		closeWG.Add(1)
		go func(i int) {
			defer closeWG.Done()
			closeErrs[i] = term.Close()
		}(i)
	}
	closeWG.Wait()
	for i, err := range closeErrs {
		if err != nil {
			t.Errorf("concurrent Close[%d]: %v", i, err)
		}
	}

	select {
	case err := <-execDone:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("in-flight Execute error = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight Execute did not return after Close")
	}

	if _, err := term.Execute(context.Background(), "after", transport.ExecOptions{Timeout: 5 * time.Second}); !errors.Is(err, ErrClosed) {
		t.Errorf("Execute after concurrent Close err = %v, want ErrClosed", err)
	}
}

func TestConcurrentExecuteAndCloseStress(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("x\n")
	})

	const rounds = 8
	const workers = 4
	for round := 0; round < rounds; round++ {
		sess := newFakeSession("https://jump.example.com")
		term, err := open(context.Background(), sess, testAsset, testOptions(srv))
		if err != nil {
			t.Fatalf("round %d open: %v", round, err)
		}

		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = term.Execute(context.Background(), "cmd", transport.ExecOptions{Timeout: 5 * time.Second})
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := term.Close(); err != nil {
				t.Errorf("round %d Close: %v", round, err)
			}
		}()
		wg.Wait()

		for i, err := range errs {
			if err != nil && !errors.Is(err, ErrClosed) && !errors.Is(err, ErrExec) {
				t.Errorf("round %d worker %d unexpected error: %v", round, i, err)
			}
		}
		if err := term.Close(); err != nil {
			t.Errorf("round %d second Close: %v", round, err)
		}
	}
}

func TestKeepaliveSentAndStopsOnClose(t *testing.T) {
	srv := newTestServer(t, acceptTokenCall(nil), func(ex *testExec) {
		ex.write("ok\n")
	})
	sess := newFakeSession("https://jump.example.com")
	opts := defaultOpenOptions()
	opts.dial = srv.dialer()
	opts.KeepaliveInterval = 10 * time.Millisecond

	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })

	// The test server replies failure to keepalive requests like OpenSSH does
	// for unknown global requests; that must not kill the live connection.
	waitFor(t, 3*time.Second, func() bool { return srv.keepaliveCount() >= 3 })

	res, err := term.Execute(context.Background(), "echo", transport.ExecOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Execute after keepalives: %v", err)
	}
	if string(res.Stdout) != "ok\n" {
		t.Errorf("Stdout = %q, want ok\\n", res.Stdout)
	}

	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Let any already-sent packet reach the server before sampling.
	time.Sleep(50 * time.Millisecond)
	stoppedAt := srv.keepaliveCount()
	time.Sleep(100 * time.Millisecond)
	if got := srv.keepaliveCount(); got != stoppedAt {
		t.Errorf("keepalive continued after Close: count %d -> %d", stoppedAt, got)
	}
}
