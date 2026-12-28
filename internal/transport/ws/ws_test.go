package ws

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

func TestParseBaseURLAndBuildWSURL(t *testing.T) {
	valid := []struct {
		name      string
		base      string
		wsScheme  string
		authority string
		host      string
		origin    string
	}{
		{
			name: "https default port", base: "https://jump.example.com",
			wsScheme: "wss", authority: "jump.example.com", host: "jump.example.com",
			origin: "https://jump.example.com",
		},
		{
			name: "https explicit port", base: "https://jump.example.com:8443",
			wsScheme: "wss", authority: "jump.example.com:8443", host: "jump.example.com",
			origin: "https://jump.example.com:8443",
		},
		{
			name: "http explicit port", base: "http://jump.internal:8080",
			wsScheme: "ws", authority: "jump.internal:8080", host: "jump.internal",
			origin: "http://jump.internal:8080",
		},
		{
			name: "http default port", base: "http://jump.internal",
			wsScheme: "ws", authority: "jump.internal", host: "jump.internal",
			origin: "http://jump.internal",
		},
		{
			name: "missing scheme defaults to https", base: "jump.example.com",
			wsScheme: "wss", authority: "jump.example.com", host: "jump.example.com",
			origin: "https://jump.example.com",
		},
		{
			name: "ipv6 with explicit port", base: "https://[2001:db8::1]:8443",
			wsScheme: "wss", authority: "[2001:db8::1]:8443", host: "2001:db8::1",
			origin: "https://[2001:db8::1]:8443",
		},
		{
			name: "ipv6 without port", base: "http://[::1]",
			wsScheme: "ws", authority: "[::1]", host: "::1",
			origin: "http://[::1]",
		},
		{
			name: "whitespace trimmed", base: "  https://jump.example.com  ",
			wsScheme: "wss", authority: "jump.example.com", host: "jump.example.com",
			origin: "https://jump.example.com",
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			ep, err := parseBaseURL(tc.base)
			if err != nil {
				t.Fatalf("parseBaseURL(%q): %v", tc.base, err)
			}
			if ep.wsScheme != tc.wsScheme || ep.authority != tc.authority || ep.host != tc.host || ep.origin != tc.origin {
				t.Fatalf("parseBaseURL(%q) = %+v, want scheme=%q authority=%q host=%q origin=%q",
					tc.base, ep, tc.wsScheme, tc.authority, tc.host, tc.origin)
			}
		})
	}

	invalid := []string{
		"",
		"   ",
		"ftp://user:supersecret@jump.example.com",
		"https://",
		"not a url",
		"ws://jump.example.com",
	}
	for _, base := range invalid {
		ep, err := parseBaseURL(base)
		if err == nil {
			t.Errorf("parseBaseURL(%q) succeeded with %+v", base, ep)
			continue
		}
		if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "jump.example.com") {
			t.Errorf("parseBaseURL(%q) error echoes the URL: %v", base, err)
		}
	}

	ts := time.UnixMilli(1700000000123)
	ep, err := parseBaseURL("https://jump.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := buildWSURL(ep, "tok-id-1", ts),
		"wss://jump.example.com/koko/ws/terminal/?disableautohash=false&token=tok-id-1&_=1700000000123"; got != want {
		t.Fatalf("buildWSURL = %q, want %q", got, want)
	}

	ep, err = parseBaseURL("http://jump.internal:8080")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := buildWSURL(ep, "a b/c+d", ts),
		"ws://jump.internal:8080/koko/ws/terminal/?disableautohash=false&token=a+b%2Fc%2Bd&_=1700000000123"; got != want {
		t.Fatalf("buildWSURL escaped = %q, want %q", got, want)
	}
	if got, want := displayURL(ep), "ws://jump.internal:8080/koko/ws/terminal/"; got != want {
		t.Fatalf("displayURL = %q, want %q", got, want)
	}
}

func TestOpenHandshakeProtocol(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term, err := Open(context.Background(), sess, testAsset)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })

	if _, ok := term.(transport.InteractiveTerminal); !ok {
		t.Fatalf("Open returned %T, which does not implement transport.InteractiveTerminal", term)
	}
	if term.BackendName() != "ws" {
		t.Fatalf("BackendName() = %q, want %q", term.BackendName(), "ws")
	}

	records := srv.handshakeSnapshot()
	if len(records) != 1 {
		t.Fatalf("handshake count = %d, want 1", len(records))
	}
	rec := records[0]
	if rec.Path != "/koko/ws/terminal/" {
		t.Errorf("path = %q", rec.Path)
	}
	if rec.DisableAutoHash != "false" {
		t.Errorf("disableautohash = %q, want false", rec.DisableAutoHash)
	}
	if rec.Token != "tok-id-1" {
		t.Errorf("token query = %q, want tok-id-1", rec.Token)
	}
	if rec.Underscore == "" {
		t.Errorf("_ timestamp query is empty")
	}
	if _, err := time.ParseDuration(rec.Underscore + "ms"); err != nil {
		t.Errorf("_ timestamp query %q is not a millisecond value: %v", rec.Underscore, err)
	}
	if want := "disableautohash=false&token=tok-id-1&_=" + rec.Underscore; rec.RawQuery != want {
		t.Errorf("raw query = %q, want %q", rec.RawQuery, want)
	}
	parsedQuery, err := url.ParseQuery(rec.RawQuery)
	if err != nil || parsedQuery.Get("token") != "tok-id-1" {
		t.Errorf("query does not parse to token=tok-id-1: %q (%v)", rec.RawQuery, err)
	}
	if want := "jms_sessionid=" + testSessionID + "; SESSION_COOKIE_NAME_PREFIX=jms_"; rec.Cookie != want {
		t.Errorf("Cookie = %q, want %q", rec.Cookie, want)
	}
	if rec.Origin != srv.URL() {
		t.Errorf("Origin = %q, want %q", rec.Origin, srv.URL())
	}
	if want := strings.TrimPrefix(srv.URL(), "http://"); rec.Host != want {
		t.Errorf("Host = %q, want %q", rec.Host, want)
	}
	if !slices.Contains(rec.RequestedSubprotocols, "JMS-KOKO") {
		t.Errorf("requested subprotocols = %v, want JMS-KOKO", rec.RequestedSubprotocols)
	}
	if rec.SelectedSubprotocol != "JMS-KOKO" {
		t.Errorf("selected subprotocol = %q, want JMS-KOKO", rec.SelectedSubprotocol)
	}

	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	protocols, methods := sess.snapshotProtocols()
	if len(protocols) != 1 || protocols[0] != "ssh" || methods[0] != "web_cli" {
		t.Fatalf("token protocol/connect_method = %v/%v, want ssh/web_cli", protocols, methods)
	}
	tokens := sess.snapshotTokens()
	if len(tokens) != 1 || tokens[0].ID != "tok-id-1" || tokens[0].Value != "tok-value-1" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if got := sess.snapshotAsset(); got != testAsset {
		t.Fatalf("token asset = %+v, want %+v", got, testAsset)
	}

	inits := srv.initSnapshot()
	if len(inits) != 1 {
		t.Fatalf("TERMINAL_INIT count = %d, want 1", len(inits))
	}
	init := inits[0]
	if init.Type != "TERMINAL_INIT" || init.ID != "ws-session-uuid-1" {
		t.Fatalf("TERMINAL_INIT = %+v", init)
	}
	var size screenSize
	if err := json.Unmarshal([]byte(init.Data), &size); err != nil {
		t.Fatalf("TERMINAL_INIT data is not a JSON string: %q (%v)", init.Data, err)
	}
	if size.Cols != 200 || size.Rows != 50 {
		t.Fatalf("TERMINAL_INIT size = %+v, want 200x50", size)
	}

	// The client never sends binary frames and never uses WS protocol pings by
	// itself (its default handler only answers server pings with pongs).
	if got := srv.clientBinaryCount(); got != 0 {
		t.Errorf("client sent %d binary frames, want 0", got)
	}
	if got := srv.protocolPingCount(); got != 0 {
		t.Errorf("client sent %d WebSocket protocol pings, want 0", got)
	}

	// The terminal is ready: Execute must work immediately and preserve the
	// session id on command frames.
	res, err := term.Execute(context.Background(), "whoami", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q, want empty", got)
	}
	commands := srv.commandSnapshot()
	if len(commands) != 1 || commands[0].ID != "ws-session-uuid-1" || commands[0].Type != "TERMINAL_DATA" {
		t.Fatalf("TERMINAL_DATA records = %+v", commands)
	}
}

// snapshotAsset returns the asset passed to the most recent token call.
func (f *fakeSession) snapshotAsset() jumpserver.Asset {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.assets) == 0 {
		return jumpserver.Asset{}
	}
	return f.assets[len(f.assets)-1]
}

func tlsOptionsFor(srv *kokoServer) openOptions {
	pool := x509.NewCertPool()
	pool.AddCert(srv.certificate())
	opts := fastOptions()
	opts.tlsConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return opts
}

func TestOpenWSSWithTrustedTLS(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{tls: true})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, tlsOptionsFor(srv))
	if term.BackendName() != "ws" {
		t.Fatalf("BackendName() = %q", term.BackendName())
	}
	records := srv.handshakeSnapshot()
	if len(records) != 1 || records[0].Rejected {
		t.Fatalf("handshakes = %+v", records)
	}
	// The TLS base URL must have produced Origin https://... and a wss
	// connection (the TLS listener requires a completed handshake to serve
	// the upgrade at all).
	if records[0].Origin != srv.URL() || !strings.HasPrefix(records[0].Origin, "https://") {
		t.Fatalf("Origin = %q, want %q", records[0].Origin, srv.URL())
	}
	if records[0].SelectedSubprotocol != "JMS-KOKO" {
		t.Fatalf("selected subprotocol = %q", records[0].SelectedSubprotocol)
	}
	res, err := term.Execute(context.Background(), "echo tls", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
}

func TestOpenWSSRejectsUntrustedCertificate(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{tls: true})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.connectTimeout = 500 * time.Millisecond
	// No tlsConfig: normal certificate verification must reject the
	// self-signed httptest certificate. No insecure fallback is attempted.
	_, err := open(context.Background(), sess, testAsset, opts)
	if err == nil {
		t.Fatal("Open succeeded against an untrusted TLS certificate")
	}
	if !errors.Is(err, ErrConnect) {
		t.Fatalf("error = %v, want ErrConnect", err)
	}
	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2 (one retry)", got)
	}
	if got := srv.acceptedCount(); got != 0 {
		t.Fatalf("server accepted %d connections, want 0", got)
	}
	assertNoSecrets(t, "error", err.Error(),
		testSessionID, "tok-id-1", "tok-value-1", "tok-id-2", "tok-value-2", "token=", "disableautohash")
}

func TestOpenRetriesRejectedHandshakeWithFreshToken(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{rejectHandshakes: 1})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	records := srv.handshakeSnapshot()
	if len(records) != 2 {
		t.Fatalf("handshake attempts = %d, want 2: %+v", len(records), records)
	}
	if !records[0].Rejected || records[0].Status != http.StatusForbidden {
		t.Fatalf("first handshake = %+v, want rejected 403", records[0])
	}
	if records[0].Token != "tok-id-1" {
		t.Errorf("first handshake token = %q, want tok-id-1", records[0].Token)
	}
	if records[1].Rejected || records[1].Status != http.StatusSwitchingProtocols {
		t.Fatalf("second handshake = %+v, want accepted", records[1])
	}
	if records[1].Token != "tok-id-2" {
		t.Errorf("retry token = %q, want fresh tok-id-2", records[1].Token)
	}
	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	sess.mu.Lock()
	genericRefreshCalls := sess.refreshCalls
	sess.mu.Unlock()
	if genericRefreshCalls != 0 {
		t.Fatalf("generic 403 triggered %d cookie refreshes, want 0", genericRefreshCalls)
	}
	protocols, methods := sess.snapshotProtocols()
	if len(protocols) != 2 || protocols[0] != "ssh" || protocols[1] != "ssh" ||
		methods[0] != "web_cli" || methods[1] != "web_cli" {
		t.Fatalf("token params = %v/%v", protocols, methods)
	}
	if len(srv.initSnapshot()) != 1 {
		t.Fatalf("TERMINAL_INIT count = %d, want 1", len(srv.initSnapshot()))
	}

	res, err := term.Execute(context.Background(), "echo retried", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute after retry: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
}

func TestOpenRefreshesRejectedSessionCookieBeforeRetry(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		rejectHandshakes:      1,
		rejectHandshakeStatus: http.StatusUnauthorized,
		rejectHandshakeBody:   `{"detail":"authentication credentials were not provided"}`,
	})
	sess := newFakeSession(srv.URL())
	sess.refreshedID = "session-refreshed"
	term := openFast(t, srv, sess, fastOptions())

	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	sess.mu.Lock()
	refreshCalls, rejected := sess.refreshCalls, sess.refreshReject
	sess.mu.Unlock()
	if refreshCalls != 1 || rejected != testSessionID {
		t.Fatalf("cookie refresh calls=%d rejected=%q, want one for the old cookie", refreshCalls, rejected)
	}
	records := srv.handshakeSnapshot()
	if len(records) != 2 {
		t.Fatalf("handshake attempts = %d, want 2", len(records))
	}
	if records[0].Status != http.StatusUnauthorized {
		t.Fatalf("first handshake status = %d, want 401", records[0].Status)
	}
	if !strings.Contains(records[0].Cookie, testSessionID) ||
		!strings.Contains(records[1].Cookie, "session-refreshed") {
		t.Fatalf("handshake cookies = %q then %q", records[0].Cookie, records[1].Cookie)
	}
	if records[1].Token != "tok-id-2" {
		t.Fatalf("retry token = %q, want a fresh token", records[1].Token)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCookieAuthFailureClassification(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		location string
		body     string
		want     bool
	}{
		{name: "plain 401", status: 401, want: true},
		{name: "invalid token 401", status: 401, body: `{"detail":"Invalid token."}`, want: false},
		{name: "expired token 401", status: 401, body: `{"code":"token_expired"}`, want: false},
		{name: "expired session 403", status: 403, body: `{"code":"session_expired"}`, want: true},
		{name: "generic 403", status: 403, body: `{"detail":"permission denied"}`, want: false},
		{name: "csrf 403", status: 403, body: `{"detail":"CSRF verification failed"}`, want: false},
		{name: "login redirect", status: 302, location: "/core/auth/login/?next=/", want: true},
		{name: "other redirect", status: 302, location: "/koko/", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: make(http.Header)}
			if tc.location != "" {
				resp.Header.Set("Location", tc.location)
			}
			if got := cookieAuthFailure(resp, []byte(tc.body)); got != tc.want {
				t.Fatalf("cookieAuthFailure = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenRetriesInvalidConnectWithFreshToken(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{invalidConnect: 1})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	if got := srv.acceptedCount(); got != 2 {
		t.Fatalf("accepted connections = %d, want 2", got)
	}
	if got := len(srv.initSnapshot()); got != 1 {
		t.Fatalf("TERMINAL_INIT count = %d, want 1", got)
	}
	res, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
}

func TestOpenRetriesMalformedConnectFirstFrame(t *testing.T) {
	cases := []struct {
		name  string
		frame badConnectFrame
	}{
		{
			name:  "binary frame instead of CONNECT",
			frame: badConnectFrame{messageType: websocket.BinaryMessage, data: "user@host:~$ "},
		},
		{
			name:  "CONNECT without id",
			frame: badConnectFrame{messageType: websocket.TextMessage, data: `{"type":"CONNECT"}`},
		},
		{
			name:  "CONNECT with non-string id",
			frame: badConnectFrame{messageType: websocket.TextMessage, data: `{"id":123}`},
		},
		{
			name:  "JSON array instead of object",
			frame: badConnectFrame{messageType: websocket.TextMessage, data: `[1,2,3]`},
		},
		{
			name:  "empty text frame",
			frame: badConnectFrame{messageType: websocket.TextMessage, data: ``},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newKokoServer(t, kokoConfig{badConnectFrames: []badConnectFrame{tc.frame}})
			sess := newFakeSession(srv.URL())
			term := openFast(t, srv, sess, fastOptions())

			if got := sess.tokenCallCount(); got != 2 {
				t.Fatalf("token calls = %d, want 2 (retry with a fresh token)", got)
			}
			if got := srv.acceptedCount(); got != 2 {
				t.Fatalf("accepted connections = %d, want 2", got)
			}
			records := srv.handshakeSnapshot()
			if len(records) != 2 || records[0].Token != "tok-id-1" || records[1].Token != "tok-id-2" {
				t.Fatalf("handshakes = %+v, want two attempts with fresh tokens", records)
			}
			if got := len(srv.initSnapshot()); got != 1 {
				t.Fatalf("TERMINAL_INIT count = %d, want 1 (only the valid connection)", got)
			}
			res, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got := string(res.Stdout); got != "" {
				t.Fatalf("Execute output = %q", got)
			}
		})
	}
}

func TestOpenConnectReadTimesOutThenRetries(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{hangConnectFirst: 1})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.connectTimeout = 120 * time.Millisecond
	opts.shellReadyTimeout = 2 * time.Second

	start := time.Now()
	term, err := open(context.Background(), sess, testAsset, opts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	if elapsed < 90*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("Open took %s; expected a bounded ~120ms CONNECT wait followed by one retry", elapsed)
	}
	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	if got := srv.acceptedCount(); got != 2 {
		t.Fatalf("accepted connections = %d, want 2", got)
	}
	if got := len(srv.initSnapshot()); got != 1 {
		t.Fatalf("TERMINAL_INIT count = %d, want 1", got)
	}
	if _, err := term.Execute(context.Background(), "echo after-timeout", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestOpenRetriesServerCloseDuringReadinessWithFreshToken(t *testing.T) {
	var initCount atomic.Int32
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			if initCount.Add(1) == 1 {
				_ = sc.sendAppClose("ws-session-uuid-1")
				return
			}
			_ = sc.sendBinary([]byte("user@host:~$ "))
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	if got := srv.acceptedCount(); got != 2 {
		t.Fatalf("accepted connections = %d, want 2", got)
	}
	records := srv.handshakeSnapshot()
	if len(records) != 2 || records[0].Token == records[1].Token {
		t.Fatalf("handshakes = %+v, want two attempts with different tokens", records)
	}
	res, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
}

func TestOpenRetriesTokenFailureWithFreshToken(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	sess.failCalls = map[int]error{1: errors.New("token service unavailable")}
	term := openFast(t, srv, sess, fastOptions())
	if got := sess.tokenCallCount(); got != 2 {
		t.Fatalf("token calls = %d, want 2", got)
	}
	records := srv.handshakeSnapshot()
	if len(records) != 1 || records[0].Token != "tok-id-2" {
		t.Fatalf("handshake = %+v, want single attempt with tok-id-2", records)
	}
	if _, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestOpenReportsErrorAfterSecondSetupFailure(t *testing.T) {
	t.Run("handshake rejected twice", func(t *testing.T) {
		srv := newKokoServer(t, kokoConfig{rejectHandshakes: 5})
		sess := newFakeSession(srv.URL())
		_, err := open(context.Background(), sess, testAsset, fastOptions())
		if err == nil {
			t.Fatal("Open succeeded, want error")
		}
		if !errors.Is(err, ErrConnect) {
			t.Fatalf("error = %v, want ErrConnect", err)
		}
		if !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("error = %v, want HTTP status detail", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Fatalf("token calls = %d, want 2 (no retries beyond the single retry)", got)
		}
		if got := srv.acceptedCount(); got != 0 {
			t.Fatalf("accepted connections = %d, want 0", got)
		}
		assertNoSecrets(t, "error", err.Error(),
			testSessionID, "tok-id-1", "tok-value-1", "tok-id-2", "tok-value-2", "token=", "disableautohash")
	})

	t.Run("token creation fails twice", func(t *testing.T) {
		srv := newKokoServer(t, kokoConfig{})
		sess := newFakeSession(srv.URL())
		sess.failCalls = map[int]error{
			1: errors.New("token backend first boom"),
			2: errors.New("token backend second boom"),
		}
		_, err := open(context.Background(), sess, testAsset, fastOptions())
		if err == nil || !errors.Is(err, ErrToken) {
			t.Fatalf("error = %v, want ErrToken", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Fatalf("token calls = %d, want 2", got)
		}
		if got := srv.acceptedCount(); got != 0 {
			t.Fatalf("accepted connections = %d, want 0", got)
		}
		if !strings.Contains(err.Error(), "second boom") {
			t.Fatalf("error = %v, want last token failure detail", err)
		}
	})

	t.Run("connection refused twice", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		sess := newFakeSession("http://" + addr)
		opts := fastOptions()
		opts.connectTimeout = 500 * time.Millisecond
		start := time.Now()
		_, err = open(context.Background(), sess, testAsset, opts)
		if err == nil || !errors.Is(err, ErrConnect) {
			t.Fatalf("error = %v, want ErrConnect", err)
		}
		if got := sess.tokenCallCount(); got != 2 {
			t.Fatalf("token calls = %d, want 2", got)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("connection-refused failure took %s", elapsed)
		}
		assertNoSecrets(t, "error", err.Error(),
			testSessionID, "tok-id-1", "tok-value-1", "tok-id-2", "tok-value-2", "token=", "disableautohash")
	})
}

func TestOpenAlreadyCanceledContextDoesNotCreateToken(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := open(ctx, sess, testAsset, fastOptions())
	if err == nil {
		t.Fatal("Open with canceled context succeeded")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if !errors.Is(err, ErrConnect) {
		t.Fatalf("error = %v, want ErrConnect", err)
	}
	if got := sess.tokenCallCount(); got != 0 {
		t.Fatalf("token calls = %d, want 0", got)
	}
	if got := srv.acceptedCount(); got != 0 {
		t.Fatalf("accepted connections = %d, want 0", got)
	}
}

func TestOpenContextDeadlineDuringWebSocketHandshake(t *testing.T) {
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	sess := newFakeSession(srv.URL)
	opts := fastOptions()
	// The per-attempt setup timeout is long; only the caller's context expires.
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := open(ctx, sess, testAsset, opts)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Open succeeded against a stalled handshake")
	}
	if !errors.Is(err, ErrConnect) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want ErrConnect and context.DeadlineExceeded", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1 (no retry after the caller's deadline)", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Open took %s after an 80ms context deadline", elapsed)
	}
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled test handler did not observe the client disconnect")
	}
	assertNoSecrets(t, "error", err.Error(),
		testSessionID, "tok-id-1", "tok-value-1", "token=", "disableautohash")
}

func TestOpenInvalidBaseURLAndNilSession(t *testing.T) {
	bases := []string{
		"",
		"ftp://user:supersecret@jump.example.com",
		"https://",
		"not a url",
	}
	for _, base := range bases {
		sess := newFakeSession(base)
		_, err := open(context.Background(), sess, testAsset, fastOptions())
		if err == nil || !errors.Is(err, ErrConnect) {
			t.Errorf("base %q: error = %v, want ErrConnect", base, err)
			continue
		}
		if got := sess.tokenCallCount(); got != 0 {
			t.Errorf("base %q: token calls = %d, want 0", base, got)
		}
		if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "jump.example.com") {
			t.Errorf("base %q: error echoes the URL: %v", base, err)
		}
	}

	if _, err := Open(context.Background(), nil, testAsset); err == nil || !errors.Is(err, ErrConnect) {
		t.Fatalf("Open(nil session) error = %v, want ErrConnect", err)
	}
}

func TestOpenReadinessPromptAcrossFrames(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			_ = sc.sendBinary([]byte("Welcome to demo-asset\r\n"))
			_ = sc.sendBinary([]byte("Last login: today\r\n"))
			_ = sc.sendBinary([]byte("user@host:~$ "))
		},
	})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.shellReadyTimeout = 3 * time.Second
	start := time.Now()
	term := openFast(t, srv, sess, opts)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Open waited %s despite an immediate prompt", elapsed)
	}
	_ = term
}

func TestOpenReadinessCustomPromptUsesQuietPeriod(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			_ = sc.sendBinary([]byte("banner text\r\nmy-custom-prompt> "))
		},
	})
	sess := newFakeSession(srv.URL())
	logs := captureLogs(t)
	opts := fastOptions()
	opts.shellReadyTimeout = 3 * time.Second
	opts.quietInterval = 20 * time.Millisecond
	start := time.Now()
	term := openFast(t, srv, sess, opts)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("Open took %s; quiet period should have detected the custom prompt", elapsed)
	}
	if strings.Contains(logs.String(), "prompt not detected") {
		t.Fatalf("unexpected prompt-timeout warning: %s", logs.String())
	}
	if _, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestOpenReadinessTimeoutReturnsUsableTerminalWithWarning(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			// Banner only: no prompt suffix, then silence shorter than the
			// quiet period so only the readiness deadline can end the wait.
			_ = sc.sendBinary([]byte("banner without a prompt\r\n"))
		},
	})
	sess := newFakeSession(srv.URL())
	logs := captureLogs(t)
	opts := fastOptions()
	opts.shellReadyTimeout = 100 * time.Millisecond
	opts.quietInterval = 2 * time.Second
	start := time.Now()
	term, err := open(context.Background(), sess, testAsset, opts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	if elapsed < 80*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("Open took %s, want roughly the 100ms readiness timeout", elapsed)
	}
	logged := logs.String()
	if !strings.Contains(logged, "prompt not detected") {
		t.Fatalf("expected a prompt-timeout warning, logs: %s", logged)
	}
	// The terminal must still be usable: the connection is alive.
	res, err := term.Execute(context.Background(), "echo after-timeout", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute after readiness timeout: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1 (readiness timeout must not retry)", got)
	}
}

func TestOpenReadinessTimeoutLatePromptDoesNotPoisonLaterCommands(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			// The prompt arrives after Open's readiness deadline; it then sits
			// in the output queue as pre-marker residual for the next command.
			go func() {
				time.Sleep(60 * time.Millisecond)
				_ = sc.sendBinary([]byte("user@host:~$ "))
			}()
		},
		onData: func(sc *serverConn, data string) {
			respondShell(sc, data, "after-late-prompt", 0)
		},
	})
	sess := newFakeSession(srv.URL())
	logs := captureLogs(t)
	opts := fastOptions()
	opts.shellReadyTimeout = 25 * time.Millisecond
	opts.quietInterval = 2 * time.Second
	term, err := open(context.Background(), sess, testAsset, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	if !strings.Contains(logs.String(), "prompt not detected") {
		t.Fatalf("expected a readiness-timeout warning, logs: %s", logs.String())
	}
	// Let the late prompt reach the client queue before the first command.
	time.Sleep(90 * time.Millisecond)

	for i, command := range []string{"echo first", "echo second"} {
		res, err := term.Execute(context.Background(), command, transport.ExecOptions{Timeout: 2 * time.Second})
		if err != nil {
			t.Fatalf("Execute %d (%q): %v", i, command, err)
		}
		if got := string(res.Stdout); got != "after-late-prompt" {
			t.Fatalf("Execute %d output = %q, want after-late-prompt (late prompt must be ignored as pre-marker residual)", i, got)
		}
	}
	if got := len(srv.commandSnapshot()); got != 2 {
		t.Fatalf("server received %d commands, want 2", got)
	}
}

func TestOpenReadinessHandlesServerPingAndProtocolPing(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onInit: func(sc *serverConn) {
			_ = sc.sendAppPing("server-app-ping")
			_ = sc.sendProtocolPing("server-ws-ping")
			_ = sc.sendBinary([]byte("user@host:~$ "))
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	eventually(t, "PONG for server PING received during readiness", func() bool {
		pongs := srv.appPongSnapshot()
		return len(pongs) >= 1 && pongs[0] == "ws-session-uuid-1"
	})
	eventually(t, "protocol pong for server protocol ping", func() bool {
		return srv.protocolPongCount() >= 1
	})
	if got := srv.protocolPingCount(); got != 0 {
		t.Fatalf("client sent %d WebSocket protocol pings, want 0", got)
	}
	if _, err := term.Execute(context.Background(), "echo ok", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestCloseIdempotentAndExecuteAfterClose(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	if err := term.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	eventually(t, "server receives the application-level CLOSE", func() bool {
		return srv.closeCount() == 1
	})
	closes := srv.closeSnapshot()
	if len(closes) != 1 || closes[0].Type != "CLOSE" || closes[0].ID != "" || closes[0].Data != "" {
		t.Fatalf("CLOSE frames = %+v, want exactly one {\"type\":\"CLOSE\"} (no id, no data)", closes)
	}

	res, err := term.Execute(context.Background(), "echo after-close", transport.ExecOptions{})
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after Close error = %v, want ErrClosed", err)
	}
	if len(res.Stdout) != 0 || res.ExitCode != 0 {
		t.Fatalf("Execute after Close result = %+v, want zero value", res)
	}
	if got := len(srv.commandSnapshot()); got != 0 {
		t.Fatalf("server received %d commands after Close, want 0", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	if err := term.Interactive(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Interactive after Close = %v, want ErrClosed", err)
	}
	// Give any stray heartbeat a chance to show up, then confirm silence.
	time.Sleep(50 * time.Millisecond)
	if got := srv.closeCount(); got != 1 {
		t.Fatalf("CLOSE messages = %d, want exactly 1", got)
	}
}

func TestWaitingExecuteUnblocksOnClose(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			// Only echo: the running command never completes on its own.
			sendEcho(sc, data)
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	type outcome struct {
		res transport.ExecResult
		err error
	}
	running := make(chan outcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "running", transport.ExecOptions{Timeout: 10 * time.Second})
		running <- outcome{res: res, err: err}
	}()
	eventually(t, "running command received", func() bool {
		return len(srv.commandSnapshot()) == 1
	})

	waiting := make(chan outcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "waiting", transport.ExecOptions{Timeout: 10 * time.Second})
		waiting <- outcome{res: res, err: err}
	}()
	// Let the second Execute block behind the running one.
	time.Sleep(30 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() { closeDone <- term.Close() }()

	for name, ch := range map[string]chan outcome{"running": running, "waiting": waiting} {
		select {
		case out := <-ch:
			if !errors.Is(out.err, ErrClosed) {
				t.Fatalf("%s Execute error = %v, want ErrClosed", name, out.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s Execute did not return after Close", name)
		}
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return")
	}
	// The waiting call must never have sent its command.
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1", got)
	}
}

func TestCloseDuringExecuteUnblocksAndMarksClosed(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			// Echo the command but never complete it.
			_ = sc.sendBinary([]byte(strings.TrimSuffix(data, "\r") + "\r\n"))
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	type execOutcome struct {
		res transport.ExecResult
		err error
	}
	done := make(chan execOutcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "sleep 100", transport.ExecOptions{Timeout: 10 * time.Second})
		done <- execOutcome{res: res, err: err}
	}()
	eventually(t, "command sent to server", func() bool {
		return len(srv.commandSnapshot()) == 1
	})

	closeDone := make(chan error, 1)
	start := time.Now()
	go func() { closeDone <- term.Close() }()

	select {
	case outcome := <-done:
		if !errors.Is(outcome.err, ErrClosed) {
			t.Fatalf("Execute error = %v, want ErrClosed", outcome.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Execute did not return after Close")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return while Execute was in flight")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %s", elapsed)
	}
	if _, err := term.Execute(context.Background(), "echo again", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after Close error = %v, want ErrClosed", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1 (never retried)", got)
	}
}

func TestConcurrentCloseAndExecuteStress(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	// Heartbeat fast enough to race with teardown in this stress test.
	opts.heartbeatInterval = 5 * time.Millisecond

	for i := 0; i < 25; i++ {
		term, err := open(context.Background(), sess, testAsset, opts)
		if err != nil {
			t.Fatalf("iteration %d: open: %v", i, err)
		}

		execDone := make(chan error, 1)
		go func() {
			_, execErr := term.Execute(context.Background(), "echo stress", transport.ExecOptions{})
			execDone <- execErr
		}()

		// Two concurrent Closes while Execute is starting/running.
		var wg sync.WaitGroup
		closeErrs := make([]error, 2)
		for c := 0; c < 2; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				closeErrs[idx] = term.Close()
			}(c)
		}
		wg.Wait()
		if closeErrs[0] != nil || closeErrs[1] != nil {
			t.Fatalf("iteration %d: Close errors = %v, %v", i, closeErrs[0], closeErrs[1])
		}
		select {
		case err := <-execDone:
			if err != nil && !errors.Is(err, ErrClosed) && !errors.Is(err, ErrConnectionLost) && !errors.Is(err, ErrServerClosed) {
				// A command that completed before Close is also acceptable.
				t.Fatalf("iteration %d: Execute error = %v", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d: Execute did not return after Close", i)
		}
		if _, err := term.Execute(context.Background(), "echo post", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("iteration %d: post-Close Execute error = %v, want ErrClosed", i, err)
		}
	}
}

func TestHeartbeatSendsApplicationPingsAndStopsOnClose(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.heartbeatInterval = 15 * time.Millisecond
	term := openFast(t, srv, sess, opts)

	eventually(t, "at least three application-level heartbeat PINGs", func() bool {
		return len(srv.appPingSnapshot()) >= 3
	})
	for _, id := range srv.appPingSnapshot() {
		if id != "ws-session-uuid-1" {
			t.Fatalf("heartbeat PING id = %q, want ws-session-uuid-1", id)
		}
	}
	// The heartbeat must be a JSON text PING, never a WS protocol ping; the
	// client must also never send binary frames.
	if got := srv.protocolPingCount(); got != 0 {
		t.Fatalf("client sent %d WebSocket protocol pings, want 0", got)
	}
	if got := srv.clientBinaryCount(); got != 0 {
		t.Fatalf("client sent %d binary frames, want 0", got)
	}

	// Every heartbeat is a text JSON PING with type PING; the server only
	// records frames whose type is PING. Close must stop the heartbeat.
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	afterClose := len(srv.appPingSnapshot())
	time.Sleep(80 * time.Millisecond)
	if got := len(srv.appPingSnapshot()); got != afterClose {
		t.Fatalf("heartbeat continued after Close: %d -> %d", afterClose, got)
	}
}

func TestHeartbeatContinuesDuringLongExecute(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			// Keep the command pending well past several heartbeat intervals.
			go func() {
				<-release
				respondShell(sc, data, "slow-done", 0)
			}()
		},
	})
	defer releaseFn()
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.heartbeatInterval = 12 * time.Millisecond
	opts.commandTimeout = 5 * time.Second
	term := openFast(t, srv, sess, opts)

	before := len(srv.appPingSnapshot())
	type execOutcome struct {
		res transport.ExecResult
		err error
	}
	done := make(chan execOutcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "slow-command", transport.ExecOptions{})
		done <- execOutcome{res: res, err: err}
	}()
	eventually(t, "heartbeat PINGs while Execute is pending", func() bool {
		return len(srv.appPingSnapshot()) >= before+2
	})
	if len(srv.commandSnapshot()) != 1 {
		t.Fatalf("commands received = %d, want 1", len(srv.commandSnapshot()))
	}
	releaseFn()
	select {
	case outcome := <-done:
		if outcome.err != nil {
			t.Fatalf("Execute: %v", outcome.err)
		}
		if got := string(outcome.res.Stdout); got != "slow-done" {
			t.Fatalf("Execute output = %q, want slow-done", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Execute did not complete")
	}
}

func TestHeartbeatWriteFailureClosesTerminal(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.heartbeatInterval = 10 * time.Millisecond
	opts.writeTimeout = 25 * time.Millisecond
	opts.closeWriteTimeout = 25 * time.Millisecond
	term := openFast(t, srv, sess, opts)

	// Hold the single writer slot so the next heartbeat cannot send and hits
	// its writer-wait timeout; that fatal write failure must close the
	// terminal rather than leaving a half-dead WebSocket.
	term.writeSem <- struct{}{}
	eventually(t, "terminal closed after heartbeat write failure", func() bool {
		return term.isClosed()
	})
	<-term.writeSem

	if _, err := term.Execute(context.Background(), "echo after-heartbeat-failure", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after heartbeat write failure = %v, want ErrClosed", err)
	}
	if got := len(srv.commandSnapshot()); got != 0 {
		t.Fatalf("server received %d commands after heartbeat failure, want 0", got)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestNoSecretsInLogsOrErrors(t *testing.T) {
	logs := captureLogs(t)
	secrets := []string{
		testSessionID,
		"tok-id-1", "tok-value-1", "tok-id-2", "tok-value-2", "tok-id-3", "tok-value-3",
		"token=", "disableautohash", "jms_sessionid",
	}

	// Failed handshake (after the single retry).
	srv := newKokoServer(t, kokoConfig{rejectHandshakes: 10})
	sess := newFakeSession(srv.URL())
	_, err := open(context.Background(), sess, testAsset, fastOptions())
	if err == nil || !errors.Is(err, ErrConnect) {
		t.Fatalf("rejected handshake error = %v, want ErrConnect", err)
	}
	assertNoSecrets(t, "handshake error", err.Error(), secrets...)
	if strings.Contains(err.Error(), "127.0.0.1") == false {
		// Host-only diagnostics are allowed and expected on connect failures;
		// this also confirms the error is not empty/generic debugging text.
		t.Logf("handshake error: %v", err)
	}

	// Connection refused.
	ln, lerr := net.Listen("tcp", "127.0.0.1:0")
	if lerr != nil {
		t.Fatal(lerr)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	refusedSess := newFakeSession("http://" + addr)
	refusedOpts := fastOptions()
	refusedOpts.connectTimeout = 500 * time.Millisecond
	_, err = open(context.Background(), refusedSess, testAsset, refusedOpts)
	if err == nil || !errors.Is(err, ErrConnect) {
		t.Fatalf("refused connection error = %v, want ErrConnect", err)
	}
	assertNoSecrets(t, "connection-refused error", err.Error(), secrets...)

	// Successful setup and Execute.
	okSrv := newKokoServer(t, kokoConfig{})
	okSess := newFakeSession(okSrv.URL())
	term, err := open(context.Background(), okSess, testAsset, fastOptions())
	if err != nil {
		t.Fatalf("open healthy server: %v", err)
	}
	if _, err := term.Execute(context.Background(), "whoami", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	logged := logs.String()
	assertNoSecrets(t, "captured logs", logged, secrets...)
	if !strings.Contains(logged, "retrying once with a fresh token") {
		t.Fatalf("expected retry debug log to be captured; logs: %s", logged)
	}
	if strings.Count(logged, "token=") != 0 {
		t.Fatalf("logs contain URL query material: %s", logged)
	}
}

func TestRegistrationAndRegistryOpen(t *testing.T) {
	gotCaps := transport.BackendCapabilities("ws")
	wantCaps := []transport.Capability{transport.CapabilityExec, transport.CapabilityInteractive}
	if !reflect.DeepEqual(gotCaps, wantCaps) {
		t.Fatalf("BackendCapabilities(ws) = %v, want %v", gotCaps, wantCaps)
	}
	if !slices.Contains(transport.ListBackends(), "ws") {
		t.Fatalf("ListBackends() = %v, want it to contain ws", transport.ListBackends())
	}

	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	term, err := transport.OpenBackend(context.Background(), "ws", sess, testAsset)
	if err != nil {
		t.Fatalf("OpenBackend(ws): %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	if term.BackendName() != "ws" {
		t.Fatalf("BackendName() = %q, want ws", term.BackendName())
	}
	if _, ok := term.(transport.InteractiveTerminal); !ok {
		t.Fatalf("registry terminal %T does not implement InteractiveTerminal", term)
	}
	res, err := term.Execute(context.Background(), "echo via-registry", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute via registry: %v", err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("Execute output = %q", got)
	}
	// The selected backend must be the WS one: the test server was dialed.
	if got := srv.acceptedCount(); got != 1 {
		t.Fatalf("accepted WS connections = %d, want 1", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestOpenWithNilContext(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	sess := newFakeSession(srv.URL())
	// Production Open relies on context.Context; a nil context is treated as
	// Background by the open entry point rather than panicking.
	term, err := open(nil, sess, testAsset, fastOptions()) //nolint:staticcheck // explicit nil-context robustness test
	if err != nil {
		t.Fatalf("open(nil ctx): %v", err)
	}
	t.Cleanup(func() { _ = term.Close() })
	if _, err := term.Execute(context.Background(), "echo nil-ctx", transport.ExecOptions{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}
