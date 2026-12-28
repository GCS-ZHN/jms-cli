package ws

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

const testSessionID = "session-secret-abc123"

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

// testMarkerPattern finds a generated command marker in a TERMINAL_DATA
// payload. Markers contain only letters, digits and underscores.
var testMarkerPattern = regexp.MustCompile(`__JMSDONE_[0-9a-zA-Z_]+__`)

// fakeSession implements jumpserver.Session with deterministic single-use
// tokens: call N issues ID "tok-id-N" and value "tok-value-N".
type fakeSession struct {
	baseURL   string
	sessionID string

	mu             sync.Mutex
	tokenCalls     int
	tokens         []jumpserver.Token
	protocols      []string
	connectMethods []string
	assets         []jumpserver.Asset
	failCalls      map[int]error
	refreshCalls   int
	refreshReject  string
	refreshErr     error
	refreshedID    string
}

func newFakeSession(baseURL string) *fakeSession {
	return &fakeSession{baseURL: baseURL, sessionID: testSessionID}
}

func (f *fakeSession) BaseURL() string { return f.baseURL }
func (f *fakeSession) SessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionID
}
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
	if err := f.failCalls[call]; err != nil {
		return jumpserver.Token{}, err
	}
	token := jumpserver.Token{
		ID:    fmt.Sprintf("tok-id-%d", call),
		Value: fmt.Sprintf("tok-value-%d", call),
	}
	f.tokens = append(f.tokens, token)
	return token, nil
}

func (f *fakeSession) tokenCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenCalls
}

func (f *fakeSession) snapshotTokens() []jumpserver.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]jumpserver.Token(nil), f.tokens...)
}

func (f *fakeSession) RefreshSessionCookie(_ context.Context, rejected string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
	f.refreshReject = rejected
	if f.refreshErr != nil {
		return f.refreshErr
	}
	if f.refreshedID != "" {
		f.sessionID = f.refreshedID
	}
	return nil
}

func (f *fakeSession) snapshotProtocols() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.protocols...), append([]string(nil), f.connectMethods...)
}

// handshakeRecord captures one HTTP upgrade request (accepted or rejected).
type handshakeRecord struct {
	Index                 int
	Path                  string
	RawQuery              string
	Token                 string
	DisableAutoHash       string
	Underscore            string
	Cookie                string
	Origin                string
	Host                  string
	RequestedSubprotocols []string
	SelectedSubprotocol   string
	Rejected              bool
	Status                int
}

// wireRecord captures one JSON text frame received from the client.
type wireRecord struct {
	ID   string
	Type string
	Data string
}

// kokoConfig configures a kokoServer before it starts listening.
type kokoConfig struct {
	// tls serves the test endpoint over httptest's TLS listener (for wss
	// tests). The server certificate is self-signed; tests trust it through
	// openOptions.tlsConfig.
	tls bool
	// sessionID is the session cookie value the server expects to observe.
	sessionID string
	// connectID is the WebSocket session id sent in the CONNECT frame.
	connectID string
	// rejectHandshakes makes the first N upgrade requests return HTTP 403
	// before any WebSocket is established.
	rejectHandshakes int
	// rejectHandshakeStatus and rejectHandshakeBody override the rejection
	// response for cookie-auth recovery tests. Status 0 keeps 403.
	rejectHandshakeStatus int
	rejectHandshakeBody   string
	// invalidConnect makes the first N accepted connections receive a
	// malformed CONNECT frame instead of a valid one.
	invalidConnect int
	// badConnectFrames are sent, one per accepted connection, instead of the
	// valid CONNECT message (for malformed first-frame coverage).
	badConnectFrames []badConnectFrame
	// hangConnectFirst makes the first N accepted connections never send any
	// frame, exercising the client's bounded CONNECT wait.
	hangConnectFirst int
	// onInit runs after a valid TERMINAL_INIT is received. The default sends
	// a binary shell prompt.
	onInit func(sc *serverConn)
	// onData runs for every TERMINAL_DATA frame. The default emulates a
	// shell that succeeds with empty output.
	onData func(sc *serverConn, data string)
}

// badConnectFrame is a non-CONNECT first frame sent by the test server.
type badConnectFrame struct {
	messageType int
	data        string
}

// kokoServer is an in-process KoKo WebSocket terminal stand-in. It speaks the
// real WebSocket protocol through httptest + gorilla Upgrader and records what
// the client sends so tests can assert on the wire protocol.
type kokoServer struct {
	t          *testing.T
	httpServer *httptest.Server
	upgrader   websocket.Upgrader
	cfg        kokoConfig

	closeOnce sync.Once

	mu                 sync.Mutex
	handshakes         []handshakeRecord
	conns              []*serverConn
	accepted           int
	rejectLeft         int
	rejectStatus       int
	rejectBody         string
	invalidConnectLeft int
	hangConnectLeft    int
	badConnectFrames   []badConnectFrame
	inits              []wireRecord
	commands           []wireRecord
	appPings           []string
	appPongs           []string
	resizes            []wireRecord
	closes             []wireRecord
	clientBinary       int
	protocolPings      int
	protocolPongs      int
}

func newKokoServer(t *testing.T, cfg kokoConfig) *kokoServer {
	t.Helper()
	if cfg.sessionID == "" {
		cfg.sessionID = testSessionID
	}
	if cfg.connectID == "" {
		cfg.connectID = "ws-session-uuid-1"
	}
	s := &kokoServer{
		t:   t,
		cfg: cfg,
		upgrader: websocket.Upgrader{
			HandshakeTimeout: 5 * time.Second,
			Subprotocols:     []string{subprotocol},
			// Origin is validated by the test assertions rather than by the
			// upgrader, so a wrong Origin produces a recorded handshake
			// instead of a generic HTTP 403.
			CheckOrigin: func(*http.Request) bool { return true },
		},
		rejectLeft:         cfg.rejectHandshakes,
		rejectStatus:       cfg.rejectHandshakeStatus,
		rejectBody:         cfg.rejectHandshakeBody,
		invalidConnectLeft: cfg.invalidConnect,
		hangConnectLeft:    cfg.hangConnectFirst,
		badConnectFrames:   append([]badConnectFrame(nil), cfg.badConnectFrames...),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handle)
	if cfg.tls {
		s.httpServer = httptest.NewTLSServer(mux)
		// The client intentionally fails certificate verification in one test;
		// keep the expected TLS handshake errors out of the test log.
		s.httpServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	} else {
		s.httpServer = httptest.NewServer(mux)
	}
	t.Cleanup(s.Close)
	return s
}

func (s *kokoServer) URL() string { return s.httpServer.URL }

// certificate returns the test server's TLS certificate for tests that build
// a trusted root pool for wss.
func (s *kokoServer) certificate() *x509.Certificate {
	if s.httpServer.Certificate() == nil {
		s.t.Fatalf("test server is not serving TLS")
	}
	return s.httpServer.Certificate()
}

// Close closes every accepted WebSocket and the HTTP test server.
func (s *kokoServer) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		conns := append([]*serverConn(nil), s.conns...)
		s.mu.Unlock()
		for _, sc := range conns {
			sc.shutdown()
		}
		s.httpServer.Close()
	})
}

func (s *kokoServer) handle(w http.ResponseWriter, r *http.Request) {
	rec := handshakeRecord{
		Path:                  r.URL.Path,
		RawQuery:              r.URL.RawQuery,
		Token:                 r.URL.Query().Get("token"),
		DisableAutoHash:       r.URL.Query().Get("disableautohash"),
		Underscore:            r.URL.Query().Get("_"),
		Cookie:                r.Header.Get("Cookie"),
		Origin:                r.Header.Get("Origin"),
		Host:                  r.Host,
		RequestedSubprotocols: websocket.Subprotocols(r),
	}
	if r.URL.Path != terminalPath {
		s.mu.Lock()
		rec.Index = len(s.handshakes) + 1
		rec.Status = http.StatusNotFound
		s.handshakes = append(s.handshakes, rec)
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}

	s.mu.Lock()
	rec.Index = len(s.handshakes) + 1
	reject := false
	if s.rejectLeft > 0 {
		s.rejectLeft--
		reject = true
	}
	if reject {
		rec.Rejected = true
		status := s.rejectStatus
		if status == 0 {
			status = http.StatusForbidden
		}
		rec.Status = status
		s.handshakes = append(s.handshakes, rec)
		s.mu.Unlock()
		if s.rejectBody != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, s.rejectBody)
		} else {
			http.Error(w, "handshake rejected by test server", status)
		}
		return
	}
	s.mu.Unlock()

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.mu.Lock()
		rec.Status = http.StatusInternalServerError
		s.handshakes = append(s.handshakes, rec)
		s.mu.Unlock()
		s.t.Errorf("test server upgrade failed: %v", err)
		return
	}
	rec.Status = http.StatusSwitchingProtocols
	rec.SelectedSubprotocol = conn.Subprotocol()

	// Count WebSocket protocol-level pings from the client; the heartbeat must
	// never use them. Gorilla's default handler would pong; emulate that here.
	conn.SetPingHandler(func(appData string) error {
		s.mu.Lock()
		s.protocolPings++
		s.mu.Unlock()
		err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	conn.SetPongHandler(func(string) error {
		s.mu.Lock()
		s.protocolPongs++
		s.mu.Unlock()
		return nil
	})

	sc := &serverConn{conn: conn, server: s}
	s.mu.Lock()
	s.handshakes = append(s.handshakes, rec)
	s.accepted++
	invalidConnect := false
	if s.invalidConnectLeft > 0 {
		s.invalidConnectLeft--
		invalidConnect = true
	}
	s.conns = append(s.conns, sc)
	s.mu.Unlock()
	defer sc.shutdown()

	if invalidConnect {
		// Malformed CONNECT: the client must treat this as a setup failure.
		_ = sc.sendText("this is not json")
		s.drainUntilClosed(sc)
		return
	}
	s.mu.Lock()
	hangConnect := false
	if s.hangConnectLeft > 0 {
		s.hangConnectLeft--
		hangConnect = true
	}
	var badConnect *badConnectFrame
	if !hangConnect && len(s.badConnectFrames) > 0 {
		frame := s.badConnectFrames[0]
		s.badConnectFrames = s.badConnectFrames[1:]
		badConnect = &frame
	}
	s.mu.Unlock()

	if hangConnect {
		// Never send a first frame; the client's bounded setup timeout must
		// fire, close the connection and retry once.
		s.drainUntilClosed(sc)
		return
	}
	if badConnect != nil {
		if badConnect.messageType == websocket.BinaryMessage {
			_ = sc.sendBinary([]byte(badConnect.data))
		} else {
			_ = sc.sendText(badConnect.data)
		}
		s.drainUntilClosed(sc)
		return
	}
	if err := sc.sendJSON(map[string]string{"id": s.cfg.connectID}); err != nil {
		return
	}

	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if messageType != websocket.TextMessage {
			s.mu.Lock()
			s.clientBinary++
			s.mu.Unlock()
			continue
		}
		var msg wireRecord
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "TERMINAL_INIT":
			s.mu.Lock()
			s.inits = append(s.inits, msg)
			s.mu.Unlock()
			if s.cfg.onInit != nil {
				s.cfg.onInit(sc)
			} else {
				_ = sc.sendBinary([]byte("user@host:~$ "))
			}
		case "TERMINAL_DATA":
			s.mu.Lock()
			s.commands = append(s.commands, msg)
			s.mu.Unlock()
			if s.cfg.onData != nil {
				s.cfg.onData(sc, msg.Data)
			} else {
				respondShell(sc, msg.Data, "", 0)
			}
		case "PING":
			s.mu.Lock()
			s.appPings = append(s.appPings, msg.ID)
			s.mu.Unlock()
		case "PONG":
			s.mu.Lock()
			s.appPongs = append(s.appPongs, msg.ID)
			s.mu.Unlock()
		case "TERMINAL_RESIZE":
			s.mu.Lock()
			s.resizes = append(s.resizes, msg)
			s.mu.Unlock()
		case "CLOSE":
			s.mu.Lock()
			s.closes = append(s.closes, msg)
			s.mu.Unlock()
			return
		}
	}
}

// drainUntilClosed reads (discarding) until the client closes the connection.
func (s *kokoServer) drainUntilClosed(sc *serverConn) {
	for {
		if _, _, err := sc.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// serverConn is the server side of one accepted WebSocket.
type serverConn struct {
	conn   *websocket.Conn
	server *kokoServer

	writeMu sync.Mutex
	closed  atomic.Bool
}

func (c *serverConn) sendText(text string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return netClosedError
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return c.conn.WriteMessage(websocket.TextMessage, []byte(text))
}

func (c *serverConn) sendBinary(data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return netClosedError
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return c.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (c *serverConn) sendJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.sendText(string(payload))
}

// sendAppPing sends an application-level {"type":"PING","id":id} text frame.
func (c *serverConn) sendAppPing(id string) error {
	return c.sendJSON(map[string]string{"id": id, "type": "PING"})
}

// sendAppClose sends {"id":id,"type":"CLOSE"} like the Python test harness's
// server-side control message.
func (c *serverConn) sendAppClose(id string) error {
	return c.sendJSON(map[string]string{"id": id, "type": "CLOSE"})
}

// sendProtocolPing sends a WebSocket protocol-level ping frame.
func (c *serverConn) sendProtocolPing(data string) error {
	return c.conn.WriteControl(websocket.PingMessage, []byte(data), time.Now().Add(2*time.Second))
}

// sendCloseFrame sends a WebSocket protocol-level close frame.
func (c *serverConn) sendCloseFrame(code int) error {
	return c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(2*time.Second))
}

// shutdown closes the underlying connection; safe to call multiple times.
func (c *serverConn) shutdown() {
	c.closed.Store(true)
	_ = c.conn.Close()
}

var netClosedError = errors.New("test server connection closed")

// sendEcho emulates the terminal echoing the typed command line.
func sendEcho(sc *serverConn, data string) {
	_ = sc.sendBinary([]byte(strings.TrimSuffix(data, "\r") + "\r\n"))
}

// sendShellBody emulates the command's output, the echoed marker, the
// captured __JMSRC:N__ and the next prompt, without the command-line echo.
func sendShellBody(sc *serverConn, marker, output string, rc int) {
	var body strings.Builder
	if output != "" {
		body.WriteString(output)
		body.WriteString("\r\n")
	}
	body.WriteString(marker)
	body.WriteString("\r\n")
	fmt.Fprintf(&body, "__JMSRC:%d__\r\n", rc)
	body.WriteString("user@host:~$ ")
	_ = sc.sendBinary([]byte(body.String()))
}

// respondShell emulates a POSIX shell behind a terminal: it echoes the
// command line, writes output, echoes the unique marker, writes __JMSRC:N__
// and leaves a prompt. It is the server-side protocol oracle for Execute.
func respondShell(sc *serverConn, data, output string, rc int) {
	marker := extractTestMarker(data)
	if marker == "" {
		return
	}
	sendEcho(sc, data)
	sendShellBody(sc, marker, output, rc)
}

func extractTestMarker(data string) string {
	return testMarkerPattern.FindString(data)
}

// Accessors below copy state under the server mutex.

func (s *kokoServer) handshakeSnapshot() []handshakeRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]handshakeRecord(nil), s.handshakes...)
}

func (s *kokoServer) initSnapshot() []wireRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wireRecord(nil), s.inits...)
}

func (s *kokoServer) commandSnapshot() []wireRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wireRecord(nil), s.commands...)
}

func (s *kokoServer) appPingSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.appPings...)
}

func (s *kokoServer) appPongSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.appPongs...)
}

func (s *kokoServer) resizeSnapshot() []wireRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wireRecord(nil), s.resizes...)
}

func (s *kokoServer) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.closes)
}

func (s *kokoServer) closeSnapshot() []wireRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wireRecord(nil), s.closes...)
}

func (s *kokoServer) clientBinaryCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientBinary
}

func (s *kokoServer) protocolPingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.protocolPings
}

func (s *kokoServer) protocolPongCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.protocolPongs
}

func (s *kokoServer) acceptedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

func (s *kokoServer) connSnapshot() []*serverConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*serverConn(nil), s.conns...)
}

// fastOptions returns short timeouts so tests never wait on production-scale
// timers. Individual tests override heartbeatInterval, quietInterval or
// shellReadyTimeout where the timing matters. Heartbeat stays slow by default
// so protocol assertions are not disturbed.
func fastOptions() openOptions {
	return openOptions{
		connectTimeout:    2 * time.Second,
		shellReadyTimeout: 2 * time.Second,
		commandTimeout:    2 * time.Second,
		heartbeatInterval: 750 * time.Millisecond,
		quietInterval:     10 * time.Millisecond,
		writeTimeout:      500 * time.Millisecond,
		closeWriteTimeout: 100 * time.Millisecond,
	}
}

// openFast opens a terminal against srv with shortened timeouts and registers
// a cleanup Close.
func openFast(t *testing.T, srv *kokoServer, sess *fakeSession, opts openOptions) *terminal {
	t.Helper()
	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	return term
}

// waitFor polls cond until it is true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// eventually is waitFor with a shorter default timeout for event assertions.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitFor(t, 3*time.Second, what, cond)
}

// assertNoSecrets fails when any secret appears in text.
func assertNoSecrets(t *testing.T, where, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Errorf("%s leaks secret %q", where, secret)
		}
	}
}

// safeBuffer is a concurrency-safe bytes.Buffer for capturing logs from
// multiple goroutines.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs redirects the default slog logger to a buffer at debug level
// for the duration of the test and returns the buffer.
func captureLogs(t *testing.T) *safeBuffer {
	t.Helper()
	old := slog.Default()
	buf := &safeBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

var _ transport.Terminal = (*terminal)(nil)
