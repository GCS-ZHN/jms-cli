// Package ws implements the terminal backend that runs commands and an
// interactive shell on a JumpServer asset through KoKo's WebSocket terminal
// endpoint (/koko/ws/terminal/).
//
// The protocol mirrors the Python reference implementation:
//
//   - Connection setup creates a fresh one-use connection token (protocol
//     "ssh", connect_method "web_cli") and dials /koko/ws/terminal/ with the
//     jms_sessionid cookie, the JumpServer Origin and the JMS-KOKO
//     subprotocol. A failed setup is retried once with a fresh token, and
//     only before any command has been sent.
//   - Control messages and command input are JSON text frames; terminal
//     output arrives as binary frames.
//   - The first server frame is the CONNECT message carrying the WebSocket
//     session id. The client then sends TERMINAL_INIT and waits, bounded, for
//     the shell prompt (or a quiet period after the banner) before Open
//     returns.
//   - Keepalive is an application-level JSON PING every 30s (never a
//     WebSocket protocol ping): the Nginx WebSocket reverse proxy is a
//     transparent TCP tunnel, so protocol-level pings never reach KoKo.
//
// WebSocket merges stdout and stderr into a single terminal stream; exec
// results therefore carry output in Stdout and leave Stderr empty. The bytes
// are clean terminal output (ANSI stripped, line endings normalized and
// decoded as UTF-8 text), not a byte-exact stdout pipe.
package ws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gorilla/websocket"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

const (
	// DefaultConnectTimeout bounds token creation, the WebSocket handshake
	// and the CONNECT/TERMINAL_INIT exchange of one setup attempt.
	DefaultConnectTimeout = 15 * time.Second
	// DefaultShellReadyTimeout bounds waiting for the shell prompt (or a
	// quiet period after the banner) after TERMINAL_INIT.
	DefaultShellReadyTimeout = 15 * time.Second
	// DefaultCommandTimeout bounds an Execute call when ExecOptions.Timeout
	// is zero.
	DefaultCommandTimeout = 30 * time.Second
	// DefaultHeartbeatInterval is the application-level PING period. It must
	// stay well below KoKo's read timeout and Nginx's 60s proxy timeout.
	DefaultHeartbeatInterval = 30 * time.Second

	// defaultQuietInterval is one readiness "recv timeout". The shell counts
	// as ready after readyIdleTicks consecutive quiet intervals that follow
	// some output (custom prompts without a trailing $ or #).
	defaultQuietInterval = 2 * time.Second
	// readyIdleTicks is the number of quiet intervals after banner output
	// that mark the shell as ready (matching the Python reference's
	// three 2s timeouts).
	readyIdleTicks = 3
	// defaultWriteTimeout bounds one WebSocket write. After a write times out
	// the WebSocket state is corrupt, so the connection is abandoned.
	defaultWriteTimeout = 10 * time.Second
	// defaultCloseWriteTimeout bounds the best-effort application-level CLOSE
	// frame (and waiting for an in-flight writer) during teardown so Close
	// can never hang on a dead peer.
	defaultCloseWriteTimeout = 500 * time.Millisecond

	// backendName is the stable transport backend identifier.
	backendName = "ws"
	// tokenProtocol and tokenConnectMethod are the values KoKo expects for a
	// web_cli terminal connection token.
	tokenProtocol      = "ssh"
	tokenConnectMethod = "web_cli"
	// terminalPath is the only WebSocket endpoint used: /koko/ws/token/ is
	// 404 on some JumpServer versions.
	terminalPath = "/koko/ws/terminal/"
	// subprotocol is the WebSocket subprotocol KoKo expects.
	subprotocol = "JMS-KOKO"
	// sessionCookiePrefix mirrors the prefix KoKo's form login uses.
	sessionCookiePrefix = "jms_"

	// initialCols and initialRows are the TERMINAL_INIT dimensions.
	initialCols = 200
	initialRows = 50
)

// Sentinel errors. Errors returned by Open and Execute wrap one of these so
// callers can classify failures without matching message text. Timeouts and
// cancellations also wrap the relevant context error and/or ErrTimeout.
var (
	// ErrToken reports failure to create a KoKo connection token.
	ErrToken = errors.New("ws: connection token failed")
	// ErrConnect reports a WebSocket dial, handshake or terminal setup
	// failure (including losing the connection before the shell is ready).
	ErrConnect = errors.New("ws: connect failed")
	// ErrExec reports failure to send a command or to observe its completion.
	ErrExec = errors.New("ws: command execution failed")
	// ErrClosed reports use of a terminal that was closed locally (Close or
	// the end of an interactive session) or is already unusable.
	ErrClosed = errors.New("ws: terminal closed")
	// ErrTimeout reports that an Execute call exceeded its overall timeout.
	ErrTimeout = errors.New("ws: command timed out")
	// ErrConnectionLost reports that the WebSocket ended unexpectedly: a read
	// or write failed, a WebSocket close frame was received, or the peer
	// dropped the connection.
	ErrConnectionLost = errors.New("ws: connection lost")
	// ErrServerClosed reports that the server ended the terminal stream with
	// an application-level CLOSE message or a WebSocket close frame. It
	// matches ErrConnectionLost as well.
	ErrServerClosed = fmt.Errorf("%w: server closed the session", ErrConnectionLost)
	// ErrProtocol reports that the server answered with an unusable protocol
	// message, for example an invalid exit-code marker.
	ErrProtocol = errors.New("ws: protocol error")
)

// errWriterBusy is returned when the single writer slot could not be
// acquired within its timeout. The connection is treated as unusable.
var errWriterBusy = errors.New("timed out waiting for the WebSocket writer")

// wireMessage is a JSON text frame sent to KoKo. Field order matches the
// Python reference (id, type, data); empty fields are omitted. ID is absent
// only on the application-level CLOSE message, exactly like Python.
type wireMessage struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
}

// screenSize is the JSON object carried as a string in TERMINAL_INIT and
// TERMINAL_RESIZE data fields.
type screenSize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// openOptions carries the tunables of Open. Production code uses
// defaultOpenOptions; tests call the unexported open entry point to inject
// shorter timeouts, a short heartbeat interval and a trusted test TLS root
// against an in-process server.
type openOptions struct {
	connectTimeout    time.Duration
	shellReadyTimeout time.Duration
	commandTimeout    time.Duration
	heartbeatInterval time.Duration
	quietInterval     time.Duration
	writeTimeout      time.Duration
	closeWriteTimeout time.Duration
	// tlsConfig, when non-nil, is used for wss connections. Production keeps
	// it nil so the system root pool and normal certificate verification
	// apply; tests use it to trust an httptest TLS certificate without
	// weakening production TLS handling.
	tlsConfig *tls.Config
}

func defaultOpenOptions() openOptions {
	return openOptions{
		connectTimeout:    DefaultConnectTimeout,
		shellReadyTimeout: DefaultShellReadyTimeout,
		commandTimeout:    DefaultCommandTimeout,
		heartbeatInterval: DefaultHeartbeatInterval,
		quietInterval:     defaultQuietInterval,
		writeTimeout:      defaultWriteTimeout,
		closeWriteTimeout: defaultCloseWriteTimeout,
	}
}

// withDefaults fills zero-valued fields so callers that construct openOptions
// directly still get the production behavior for anything they did not set.
func (o openOptions) withDefaults() openOptions {
	d := defaultOpenOptions()
	if o.connectTimeout <= 0 {
		o.connectTimeout = d.connectTimeout
	}
	if o.shellReadyTimeout <= 0 {
		o.shellReadyTimeout = d.shellReadyTimeout
	}
	if o.commandTimeout <= 0 {
		o.commandTimeout = d.commandTimeout
	}
	if o.heartbeatInterval <= 0 {
		o.heartbeatInterval = d.heartbeatInterval
	}
	if o.quietInterval <= 0 {
		o.quietInterval = d.quietInterval
	}
	if o.writeTimeout <= 0 {
		o.writeTimeout = d.writeTimeout
	}
	if o.closeWriteTimeout <= 0 {
		o.closeWriteTimeout = d.closeWriteTimeout
	}
	return o
}

// endpoint is the parsed JumpServer base URL, in the pieces the WebSocket
// client needs.
type endpoint struct {
	// wsScheme is "ws" for http and "wss" for https.
	wsScheme string
	// authority is the URL host: a bare hostname, or host:port when the base
	// URL names an explicit port. It is also the Host header value.
	authority string
	// host is the bare hostname, used only for safe diagnostics.
	host string
	// origin is the Origin header value: the JumpServer base URL as given
	// (trimmed), matching the Python reference's origin=session.base_url.
	origin string
}

// parseBaseURL extracts the WebSocket scheme, authority and Origin from a
// JumpServer base URL. An explicit port is preserved; http maps to ws and
// https maps to wss. The raw URL is never echoed in errors.
func parseBaseURL(baseURL string) (endpoint, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return endpoint{}, errors.New("empty JumpServer base URL")
	}
	parseInput := raw
	origin := raw
	if !strings.Contains(parseInput, "://") {
		// Defensive: Session.BaseURL normally carries a scheme already.
		parseInput = "https://" + parseInput
		origin = "https://" + raw
	}
	parsed, err := url.Parse(parseInput)
	if err != nil {
		// Never echo the URL: it could contain userinfo.
		return endpoint{}, errors.New("invalid JumpServer base URL")
	}
	var wsScheme string
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		wsScheme = "ws"
	case "https":
		wsScheme = "wss"
	default:
		return endpoint{}, errors.New("JumpServer base URL must use http or https")
	}
	hostname := parsed.Hostname()
	if hostname == "" {
		return endpoint{}, errors.New("JumpServer base URL has no host")
	}
	authority := hostname
	if port := parsed.Port(); port != "" {
		authority = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		authority = "[" + hostname + "]"
	}
	return endpoint{wsScheme: wsScheme, authority: authority, host: hostname, origin: origin}, nil
}

// buildWSURL constructs the terminal WebSocket URL:
//
//	{ws|wss}://{host[:port]}/koko/ws/terminal/?disableautohash=false&token=<id>&_=<ms>
//
// The query parameter order matches the Python reference. The token id is
// query-escaped even though KoKo tokens are normally UUIDs.
func buildWSURL(ep endpoint, tokenID string, now time.Time) string {
	u := url.URL{
		Scheme: ep.wsScheme,
		Host:   ep.authority,
		Path:   terminalPath,
		RawQuery: "disableautohash=false&token=" + url.QueryEscape(tokenID) +
			"&_=" + strconv.FormatInt(now.UnixMilli(), 10),
	}
	return u.String()
}

// displayURL is the only URL form that may appear in logs: the endpoint
// without the token-bearing query string.
func displayURL(ep endpoint) string {
	return ep.wsScheme + "://" + ep.authority + terminalPath
}

// Open connects to asset through KoKo's WebSocket terminal endpoint and
// returns a ready terminal that owns the WebSocket until Close.
//
// Open creates a fresh one-use connection token through session with protocol
// "ssh" and connect_method "web_cli", dials /koko/ws/terminal/ (ws for http,
// wss for https) with the jms_sessionid cookie, the JumpServer Origin and the
// JMS-KOKO subprotocol, reads the CONNECT message, sends TERMINAL_INIT and
// waits for the shell prompt (or a quiet period after banner output) with a
// bounded timeout. If the prompt is not detected in time, Open returns a
// usable terminal after logging a warning rather than hanging.
//
// If token creation or the handshake through shell initialization fails, the
// complete setup is retried once with a fresh token. Once a command has been
// sent the terminal never reconnects or retries. Context cancellation and
// deadlines are honored throughout setup; after Open returns, the terminal's
// lifetime is controlled by Close and per-operation contexts.
//
// WebSocket transports rely on normal TLS certificate verification for wss;
// this backend adds no insecure TLS override. The returned terminal must be
// closed by the caller.
func Open(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error) {
	return open(ctx, session, asset, defaultOpenOptions())
}

// open is Open with test-injectable options.
func open(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts openOptions) (*terminal, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts = opts.withDefaults()
	if session == nil {
		return nil, fmt.Errorf("%w: nil session", ErrConnect)
	}
	ep, err := parseBaseURL(session.BaseURL())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnect, err)
	}

	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("%w: %w", lastErr, ctxErr)
			}
			return nil, fmt.Errorf("%w: %w", ErrConnect, ctxErr)
		}

		rejectedCookie := session.SessionID()
		term, err := establish(ctx, session, asset, ep, opts)
		if err == nil {
			return term, nil
		}
		lastErr = err

		// A retry cannot help once the caller's context has ended, and
		// consuming another token after cancellation would violate the
		// deadline. Setup failures before any command was sent may retry once.
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", err, ctxErr)
		}
		if attempt == 1 {
			var cookieErr *cookieRejectedError
			if errors.As(err, &cookieErr) && rejectedCookie != "" {
				if refresher, ok := session.(jumpserver.CookieRefresher); ok {
					if refreshErr := refresher.RefreshSessionCookie(ctx, rejectedCookie); refreshErr != nil {
						if !errors.Is(refreshErr, jumpserver.ErrSessionCookieRefresh) {
							return nil, fmt.Errorf("%w: refresh rejected session cookie: %w", ErrConnect, refreshErr)
						}
					}
				}
			}
			// Only safe diagnostics: endpoint and phase-tagged error. Token
			// ids, token values, cookies and the URL query are never logged.
			slog.Debug("ws: connection attempt failed; retrying once with a fresh token",
				"endpoint", displayURL(ep), "error", err)
		}
	}
	return nil, lastErr
}

// establish performs one complete setup attempt: token creation, WebSocket
// dial, CONNECT/TERMINAL_INIT and shell readiness. The caller retries once on
// error.
func establish(
	ctx context.Context,
	session jumpserver.Session,
	asset jumpserver.Asset,
	ep endpoint,
	opts openOptions,
) (*terminal, error) {
	// Bound token creation and the WebSocket handshake as one attempt while
	// letting a shorter caller deadline win.
	setupCtx, cancelSetup := context.WithTimeout(ctx, opts.connectTimeout)
	defer cancelSetup()

	token, err := session.CreateConnectionToken(setupCtx, asset, tokenProtocol, tokenConnectMethod)
	if err != nil {
		return nil, wrapContextErr(ErrToken, ctx, fmt.Errorf("create connection token: %w", err))
	}
	if token.ID == "" || token.Value == "" {
		// Never include token fields in the error.
		return nil, fmt.Errorf("%w: server returned an incomplete connection token", ErrToken)
	}

	// Redacts every known credential from any external (network/peer) error
	// text before it is wrapped or logged.
	red := newRedactor(
		session.SessionID(),
		token.ID,
		token.Value,
		url.QueryEscape(token.ID),
		url.PathEscape(token.ID),
	)

	wsURL := buildWSURL(ep, token.ID, time.Now())
	headers := http.Header{}
	// Set Cookie and Host directly: gorilla treats both specially, and the
	// prefix cookie is part of KoKo's session-cookie contract.
	headers["Cookie"] = []string{
		"jms_sessionid=" + session.SessionID() + "; SESSION_COOKIE_NAME_PREFIX=" + sessionCookiePrefix,
	}
	headers["Origin"] = []string{ep.origin}
	headers["Host"] = []string{ep.authority}

	dialer := &websocket.Dialer{
		HandshakeTimeout: opts.connectTimeout,
		Subprotocols:     []string{subprotocol},
		// Keep the normal TLS trust model: nil TLSClientConfig means system
		// roots and certificate verification. Tests may supply a trusted root.
		TLSClientConfig: opts.tlsConfig,
	}
	conn, resp, err := dialer.DialContext(setupCtx, wsURL, headers)
	var responseBody []byte
	if resp != nil && resp.Body != nil {
		responseBody, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}
	if err != nil {
		detail := dialFailure(setupCtx, ctx, resp, err, ep, red)
		wrapped := wrapConnectErr(ctx, detail)
		if cookieAuthFailure(resp, responseBody) {
			return nil, &cookieRejectedError{cause: wrapped}
		}
		return nil, wrapped
	}

	// From here on the connection must be closed on every error path. The
	// watcher interrupts a blocked CONNECT read/INIT write promptly when the
	// caller cancels; the setup deadline is enforced by read/write deadlines.
	connected := false
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	var stopWatchOnce sync.Once
	stopWatcher := func() {
		stopWatchOnce.Do(func() {
			close(stopWatch)
			<-watchDone
		})
	}
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()
	defer func() {
		stopWatcher()
		if !connected {
			_ = conn.Close()
		}
	}()

	setupDeadline := time.Now().Add(opts.connectTimeout)
	if deadline, ok := setupCtx.Deadline(); ok {
		setupDeadline = deadline
	}

	wsID, err := readConnect(conn, setupDeadline, red)
	if err != nil {
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			return nil, wrapConnectErr(ctx, fmt.Errorf("read CONNECT message: %w", ctxErr))
		}
		if errors.Is(setupCtx.Err(), context.DeadlineExceeded) {
			return nil, wrapConnectErr(ctx, fmt.Errorf("timed out waiting for CONNECT message from %s", ep.host))
		}
		return nil, wrapConnectErr(ctx, fmt.Errorf("read CONNECT message: %w", err))
	}

	// TERMINAL_INIT carries the initial PTY size as a JSON *string*.
	initSize, err := json.Marshal(screenSize{Cols: initialCols, Rows: initialRows})
	if err != nil {
		return nil, wrapConnectErr(ctx, fmt.Errorf("encode TERMINAL_INIT size: %w", err))
	}
	initPayload, err := json.Marshal(wireMessage{
		ID:   wsID,
		Type: "TERMINAL_INIT",
		Data: string(initSize),
	})
	if err != nil {
		return nil, wrapConnectErr(ctx, fmt.Errorf("encode TERMINAL_INIT: %w", err))
	}
	if err := writeTextWithDeadline(conn, initPayload, setupDeadline); err != nil {
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			return nil, wrapConnectErr(ctx, fmt.Errorf("send TERMINAL_INIT: %w", ctxErr))
		}
		if errors.Is(setupCtx.Err(), context.DeadlineExceeded) || isTimeout(err) {
			return nil, wrapConnectErr(ctx, fmt.Errorf("timed out sending TERMINAL_INIT to %s", ep.host))
		}
		return nil, wrapConnectErr(ctx, fmt.Errorf("send TERMINAL_INIT: %s", red.text(err.Error())))
	}

	// The setup watcher is no longer needed: waitReady selects on ctx itself,
	// and the terminal owns the connection from here on.
	stopWatcher()
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, wrapConnectErr(ctx, fmt.Errorf("clear WebSocket read deadline: %s", red.text(err.Error())))
	}
	if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		return nil, wrapConnectErr(ctx, fmt.Errorf("clear WebSocket write deadline: %s", red.text(err.Error())))
	}

	term := newTerminal(conn, wsID, opts, red)
	connected = true

	if err := term.waitReady(ctx); err != nil {
		// The connection was established but the shell never became usable.
		// Tear the half-initialized terminal down and let the caller retry.
		term.shutdown(err, false)
		<-term.readerDone
		<-term.heartbeatDone
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			return nil, wrapConnectErr(ctx, fmt.Errorf("shell initialization: %w", ctxErr))
		}
		return nil, wrapConnectErr(ctx, fmt.Errorf("shell initialization: %w", err))
	}
	return term, nil
}

// cookieRejectedError marks a handshake rejected specifically because the
// Django session cookie was not accepted. The caller may refresh that cookie
// once before any terminal command is sent.
type cookieRejectedError struct {
	cause error
}

func (e *cookieRejectedError) Error() string { return e.cause.Error() }
func (e *cookieRejectedError) Unwrap() error { return e.cause }

// cookieAuthFailure recognizes the response forms that identify a rejected
// session cookie. A generic 403 and CSRF failures are deliberately excluded.
func cookieAuthFailure(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if tokenAuthFailure(resp.StatusCode, body) {
		return false
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return true
	}
	if loc, err := url.Parse(resp.Header.Get("Location")); err == nil &&
		resp.StatusCode >= 300 && resp.StatusCode < 400 &&
		strings.TrimRight(loc.Path, "/") == "/core/auth/login" {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	for _, key := range []string{"code", "error"} {
		switch payload[key] {
		case "not_authenticated", "session_expired", "authentication_required":
			return true
		}
	}
	return false
}

// tokenAuthFailure recognizes an explicitly rejected one-use connection token
// so a token error is not misreported as an expired Web session cookie.
func tokenAuthFailure(status int, body []byte) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
	default:
		return false
	}
	if strings.Contains(strings.ToLower(string(body)), "csrf") {
		return false
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) == nil {
		for _, key := range []string{"code", "error"} {
			switch payload[key] {
			case "invalid_token", "token_expired", "token_revoked",
				"invalid_connection_token", "connection_token_expired", "connection_token_revoked":
				return true
			}
		}
		detail, _ := payload["detail"].(string)
		return isTokenFailureDetail(detail)
	}
	return isTokenFailureDetail(string(body))
}

func isTokenFailureDetail(detail string) bool {
	switch strings.TrimRight(strings.ToLower(strings.TrimSpace(detail)), ".") {
	case "invalid token", "token is invalid", "token has expired", "token expired",
		"token has been revoked", "token revoked", "token not found",
		"invalid connection token", "connection token has expired",
		"connection token has been revoked", "connection token not found":
		return true
	default:
		return false
	}
}

// dialFailure turns a gorilla DialContext error into a secret-free error.
// Response bodies are never included (they could echo credentials); network
// errors are redacted of token and session values.
func dialFailure(setupCtx, callerCtx context.Context, resp *http.Response, err error, ep endpoint, red *redactor) error {
	if callerErr := ctxEndedErr(callerCtx); callerErr != nil {
		return fmt.Errorf("websocket connect to %s: %w", ep.host, callerErr)
	}
	if resp != nil {
		if errors.Is(err, websocket.ErrBadHandshake) {
			return fmt.Errorf("websocket handshake to %s rejected: HTTP %d", ep.host, resp.StatusCode)
		}
		return fmt.Errorf("websocket handshake to %s failed: HTTP %d: %s", ep.host, resp.StatusCode, red.text(err.Error()))
	}
	if errors.Is(setupCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		return fmt.Errorf("websocket connect to %s timed out", ep.host)
	}
	return fmt.Errorf("websocket connect to %s: %s", ep.host, red.text(err.Error()))
}

// isTimeout reports whether err is a network timeout.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// readConnect waits for the first server frame and extracts the WebSocket
// session id from the CONNECT text message.
func readConnect(conn *websocket.Conn, deadline time.Time, red *redactor) (string, error) {
	if err := conn.SetReadDeadline(deadline); err != nil {
		return "", fmt.Errorf("set read deadline: %s", red.text(err.Error()))
	}
	messageType, data, err := conn.ReadMessage()
	if err != nil {
		if isTimeout(err) {
			return "", errors.New("timed out waiting for CONNECT message")
		}
		return "", fmt.Errorf("read failed: %s", red.text(err.Error()))
	}
	if messageType != websocket.TextMessage {
		return "", fmt.Errorf("expected a text CONNECT message, got opcode %d", messageType)
	}
	var connect struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &connect); err != nil {
		// Never echo the frame: it is untrusted server data.
		return "", errors.New("invalid CONNECT message")
	}
	if connect.ID == "" {
		return "", errors.New("CONNECT message is missing id")
	}
	return connect.ID, nil
}

// writeTextWithDeadline writes one text frame using an absolute deadline.
// It is used only during setup, before the terminal starts its writers.
func writeTextWithDeadline(conn *websocket.Conn, payload []byte, deadline time.Time) error {
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, payload)
}

// redactor replaces known credentials in external error text. It is built per
// connection attempt and is immutable afterwards, so it is safe for
// concurrent use.
type redactor struct {
	replacer *strings.Replacer
}

func newRedactor(secrets ...string) *redactor {
	seen := make(map[string]struct{}, len(secrets))
	list := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if _, ok := seen[secret]; ok {
			continue
		}
		seen[secret] = struct{}{}
		list = append(list, secret)
	}
	// Longest first so a secret that contains another is replaced whole.
	sort.SliceStable(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	pairs := make([]string, 0, len(list)*2)
	for _, secret := range list {
		pairs = append(pairs, secret, "[REDACTED]")
	}
	return &redactor{replacer: strings.NewReplacer(pairs...)}
}

// text returns s with every known credential replaced.
func (r *redactor) text(s string) string {
	if r == nil || r.replacer == nil {
		return s
	}
	return r.replacer.Replace(s)
}

// err returns an error carrying the redacted text of err.
func (r *redactor) err(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(r.text(err.Error()))
}

// ctxEndedErr reports why ctx has ended, or nil while it is still live. A
// passed deadline counts as ended even if the context timer has not recorded
// DeadlineExceeded yet, so Open never retries after its deadline.
func ctxEndedErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// wrapContextErr wraps err with sentinel and appends the caller's context
// error when the context ended concurrently, without duplicating it.
func wrapContextErr(sentinel error, ctx context.Context, err error) error {
	if ctxErr := ctxEndedErr(ctx); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = fmt.Errorf("%w: %w", err, ctxErr)
	}
	return fmt.Errorf("%w: %w", sentinel, err)
}

// wrapConnectErr classifies setup failures as ErrConnect and keeps the
// caller's context error discoverable with errors.Is.
func wrapConnectErr(ctx context.Context, err error) error {
	return wrapContextErr(ErrConnect, ctx, err)
}

// Compile-time check that the backend satisfies the interactive contract.
var _ transport.InteractiveTerminal = (*terminal)(nil)

// init registers the backend exactly once in the shared transport registry.
func init() {
	err := transport.RegisterBackend(
		backendName,
		Open,
		transport.CapabilityExec,
		transport.CapabilityInteractive,
	)
	if err != nil {
		// Only possible if some other package registered "ws" as well, which
		// is a programming error that must not be silently ignored.
		panic(fmt.Sprintf("ws: register backend: %v", err))
	}
}

// terminal is the WebSocket implementation of transport.InteractiveTerminal.
// It owns one KoKo WebSocket connection and one consumed connection token.
//
// Concurrency model:
//   - a single reader goroutine dispatches binary output into outputQueue
//     and answers server control frames;
//   - a single heartbeat goroutine sends application-level PING text frames;
//   - all writes are serialized through writeSem (one writer at a time);
//   - Execute and Interactive are serialized through opSem;
//   - Close may run concurrently with Execute/Interactive: it closes the
//     socket to unblock them and then joins them.
type terminal struct {
	conn   *websocket.Conn
	wsID   string
	opts   openOptions
	redact *redactor

	output *outputQueue

	// writeSem is a one-slot semaphore serializing every write to conn.
	writeSem chan struct{}

	// Operation serialization: opSem admits one Execute or Interactive at a
	// time. opWG tracks admitted operations so Close can wait for them.
	opSem chan struct{}
	opWG  sync.WaitGroup

	// stateMu guards closed and failure. closed becomes true when shutdown is
	// initiated (locally, by the peer, or on a protocol/transport error).
	stateMu sync.Mutex
	closed  bool
	failure error

	shutdownOnce  sync.Once
	done          chan struct{} // closed when shutdown starts
	readerDone    chan struct{} // closed when the reader goroutine exits
	heartbeatDone chan struct{} // closed when the heartbeat goroutine exits

	closeOnce sync.Once
	closeErr  error
}

// newTerminal starts the reader and heartbeat goroutines for a connected,
// initialized WebSocket.
func newTerminal(conn *websocket.Conn, wsID string, opts openOptions, red *redactor) *terminal {
	t := &terminal{
		conn:          conn,
		wsID:          wsID,
		opts:          opts,
		redact:        red,
		output:        newOutputQueue(),
		writeSem:      make(chan struct{}, 1),
		opSem:         make(chan struct{}, 1),
		done:          make(chan struct{}),
		readerDone:    make(chan struct{}),
		heartbeatDone: make(chan struct{}),
	}
	go t.readLoop()
	go t.heartbeatLoop()
	return t
}

// BackendName returns "ws".
func (t *terminal) BackendName() string {
	return backendName
}

// Close stops the heartbeat, ends the WebSocket stream (sending an
// application-level CLOSE best-effort first), joins the reader/heartbeat
// goroutines and waits for any in-flight Execute or Interactive to return.
// It is safe to call more than once and from multiple goroutines; repeated
// calls return the same result.
func (t *terminal) Close() error {
	t.closeOnce.Do(func() {
		t.shutdown(ErrClosed, true)
		<-t.readerDone
		<-t.heartbeatDone
		// shutdown closed the socket/queue, which unblocks every operation;
		// waiting here guarantees no operation still touches the terminal
		// when Close returns. Add() for a new operation cannot race with this
		// Wait because it happens under stateMu only while closed is false.
		t.opWG.Wait()
	})
	return t.closeErr
}

// isClosed reports whether shutdown has been initiated.
func (t *terminal) isClosed() bool {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.closed
}

// failureReason returns why the stream ended, or nil while it is open.
func (t *terminal) failureReason() error {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	return t.failure
}

// shutdown transitions the terminal to unusable exactly once: it marks the
// state closed, wakes waiters, stops output delivery, optionally sends the
// application-level CLOSE message best-effort and closes the socket. The
// reader and heartbeat goroutines observe done/conn.Close and exit.
func (t *terminal) shutdown(reason error, notifyServer bool) {
	t.shutdownOnce.Do(func() {
		t.stateMu.Lock()
		t.closed = true
		t.failure = reason
		t.stateMu.Unlock()

		close(t.done)
		t.output.close()
		if notifyServer {
			t.sendAppClose()
		}
		_ = t.conn.Close()
	})
}

// sendAppClose sends {"type":"CLOSE"} best-effort. It never blocks longer
// than the close write timeout and ignores every error: shutdown is already
// tearing the connection down.
func (t *terminal) sendAppClose() {
	payload, err := json.Marshal(wireMessage{Type: "CLOSE"})
	if err != nil {
		return
	}
	_ = t.writeText(payload, t.opts.closeWriteTimeout, t.opts.closeWriteTimeout)
}

// writeText writes one text frame while holding the single writer slot.
// waitTimeout bounds waiting for an in-flight writer; writeTimeout bounds the
// socket write itself. Gorilla WebSocket requires at most one concurrent
// writer, which writeSem guarantees.
func (t *terminal) writeText(payload []byte, waitTimeout, writeTimeout time.Duration) error {
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()
	select {
	case t.writeSem <- struct{}{}:
	case <-timer.C:
		return errWriterBusy
	}
	defer func() { <-t.writeSem }()

	if err := t.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return t.conn.WriteMessage(websocket.TextMessage, payload)
}

// sendControl marshals and sends a JSON control/input text frame.
func (t *terminal) sendControl(msg wireMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return t.writeText(payload, t.opts.writeTimeout, t.opts.writeTimeout)
}

// sendTerminalData sends raw terminal input (command text or interactive
// keystrokes) as a TERMINAL_DATA text frame.
func (t *terminal) sendTerminalData(data string) error {
	return t.sendControl(wireMessage{ID: t.wsID, Type: "TERMINAL_DATA", Data: data})
}

// writeFailure classifies a failed write. If the terminal is already closed
// it returns the existing reason; otherwise it records a connection-loss
// failure and shuts the terminal down so reads unblock.
func (t *terminal) writeFailure(operation string, err error) error {
	if t.isClosed() {
		if reason := t.failureReason(); reason != nil {
			return reason
		}
		return ErrClosed
	}
	reason := fmt.Errorf("%w: %s: %s", ErrConnectionLost, operation, t.redact.text(err.Error()))
	t.shutdown(reason, false)
	return reason
}

// acquireOp admits one Execute or Interactive call, respecting ctx while
// waiting for another operation to finish. It returns ErrClosed if the
// terminal is closed (or closes while waiting), or ctx.Err() if the caller's
// context ends first.
func (t *terminal) acquireOp(ctx context.Context) error {
	if t.isClosed() {
		return ErrClosed
	}
	select {
	case t.opSem <- struct{}{}:
	case <-ctx.Done():
		if t.isClosed() {
			return ErrClosed
		}
		return ctx.Err()
	case <-t.done:
		return ErrClosed
	}
	// Re-check under stateMu and register with opWG atomically with respect
	// to shutdown's closed=true transition, so Close's Wait cannot race Add.
	t.stateMu.Lock()
	if t.closed {
		t.stateMu.Unlock()
		<-t.opSem
		return ErrClosed
	}
	t.opWG.Add(1)
	t.stateMu.Unlock()
	return nil
}

// releaseOp ends an operation admitted by acquireOp.
func (t *terminal) releaseOp() {
	t.opWG.Done()
	<-t.opSem
}

// readLoop is the single reader of the WebSocket. It delivers binary terminal
// output to outputQueue and handles server text control frames (PING -> PONG,
// CLOSE -> end of stream). It exits when the connection ends and records why.
func (t *terminal) readLoop() {
	defer close(t.readerDone)
	for {
		messageType, data, err := t.conn.ReadMessage()
		if err != nil {
			t.readFailed(err)
			return
		}
		switch messageType {
		case websocket.BinaryMessage:
			t.output.push(data)
		case websocket.TextMessage:
			if stop := t.handleControl(data); stop != nil {
				t.shutdown(stop, false)
				return
			}
		default:
			// Gorilla delivers only binary and text messages from ReadMessage;
			// ignore anything else defensively.
		}
	}
}

// readFailed records why the read loop stopped. A local Close is silent; a
// genuine close frame from the server is reported as ErrServerClosed; any
// other failure is ErrConnectionLost.
func (t *terminal) readFailed(err error) {
	if t.isClosed() {
		// Local Close/shutdown closed the socket; nothing went wrong.
		return
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code != websocket.CloseAbnormalClosure {
		slog.Debug("ws: server closed the WebSocket", "code", closeErr.Code)
		t.shutdown(fmt.Errorf("%w: websocket close %d", ErrServerClosed, closeErr.Code), false)
		return
	}
	reason := fmt.Errorf("%w: read failed: %s", ErrConnectionLost, t.redact.text(err.Error()))
	slog.Debug("ws: connection read failed", "error", t.redact.err(err))
	t.shutdown(reason, false)
}

// handleControl processes one server text frame. It returns nil when reading
// should continue, or a terminal failure reason when the reader must stop.
func (t *terminal) handleControl(data []byte) error {
	var msg struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		// Ignore malformed text frames, matching the Python reference.
		return nil
	}
	switch msg.Type {
	case "PING":
		// Reply with an application-level PONG carrying our session id. A
		// failed PONG write means the connection is unusable.
		if err := t.sendControl(wireMessage{ID: t.wsID, Type: "PONG"}); err != nil {
			return t.writeFailure("send PONG", err)
		}
	case "CLOSE":
		slog.Debug("ws: server sent CLOSE message")
		return ErrServerClosed
	case "PONG":
		// Heartbeat acknowledgement or unsolicited PONG: nothing to do.
	default:
		// Unsolicited/unknown control messages are ignored and never echoed.
		slog.Debug("ws: ignoring unsolicited control message")
	}
	return nil
}

// heartbeatLoop sends an application-level JSON PING text frame every
// heartbeatInterval for the whole terminal lifetime, so long Execute calls
// also survive KoKo/Nginx idle timeouts. It never uses WebSocket protocol
// ping frames, which the reverse proxy would not forward to KoKo.
func (t *terminal) heartbeatLoop() {
	defer close(t.heartbeatDone)
	ticker := time.NewTicker(t.opts.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ticker.C:
			if err := t.sendControl(wireMessage{ID: t.wsID, Type: "PING"}); err != nil {
				if t.isClosed() {
					return
				}
				// A failed write leaves the WebSocket state corrupt; surface
				// it as a connection loss instead of waiting for TCP timeout.
				reason := t.writeFailure("heartbeat", err)
				slog.Debug("ws: heartbeat failed; closing terminal", "error", reason)
				return
			}
		}
	}
}

// waitReady mirrors the Python readiness protocol: drain initial binary
// output until the shell prompt is detected (a trailing "$" or "#" after ANSI
// stripping and whitespace trimming), or until the remote has been silent
// for readyIdleTicks quiet intervals after sending data (custom prompts), or
// until shellReadyTimeout expires. A timeout logs a warning and returns nil so
// Open returns a usable terminal instead of hanging. A lost connection or
// server CLOSE returns the failure reason so Open can retry the setup.
//
// Output consumed here is banner/prompt material only: no command has been
// sent yet, and output produced after the prompt stays queued for Execute,
// where pre-marker residual data is ignored.
func (t *terminal) waitReady(ctx context.Context) error {
	deadline := time.NewTimer(t.opts.shellReadyTimeout)
	defer deadline.Stop()

	var idleTimer *time.Timer
	var idleC <-chan time.Time
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()
	resetIdle := func() {
		if idleTimer == nil {
			idleTimer = time.NewTimer(t.opts.quietInterval)
		} else {
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(t.opts.quietInterval)
		}
		idleC = idleTimer.C
	}

	var buf []byte
	idleTicks := 0
	failure := func() error {
		if reason := t.failureReason(); reason != nil {
			return reason
		}
		return fmt.Errorf("%w: connection closed during initialization", ErrConnectionLost)
	}

	for {
		if chunk, ok := t.output.take(); ok {
			buf = append(buf, chunk...)
			idleTicks = 0
			resetIdle()
			if promptDetected(buf) {
				if t.isClosed() {
					return failure()
				}
				return nil
			}
			continue
		}
		if t.output.isClosed() {
			return failure()
		}
		select {
		case <-t.output.wake:
		case <-idleC:
			idleTicks++
			if idleTicks >= readyIdleTicks {
				if t.isClosed() {
					return failure()
				}
				slog.Debug("ws: shell quiet after banner (custom prompt); continuing")
				return nil
			}
			resetIdle()
		case <-deadline.C:
			if t.isClosed() {
				return failure()
			}
			slog.Warn("ws: shell prompt not detected before timeout; returning a usable terminal",
				"timeout", t.opts.shellReadyTimeout)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-t.done:
			return failure()
		}
	}
}

// promptDetected reports whether the buffered startup output ends with a
// common shell prompt suffix ("$" or "#" after stripping ANSI sequences,
// backspace overstrike pairs and trailing whitespace), matching the Python
// reference's clean.rstrip().endswith(("$ ", "# ", "$", "#")).
func promptDetected(raw []byte) bool {
	clean := stripANSI(decodeUTF8Replace(raw))
	trimmed := strings.TrimRightFunc(clean, unicode.IsSpace)
	return strings.HasSuffix(trimmed, "$") || strings.HasSuffix(trimmed, "#")
}

// outputQueue is an unbounded byte queue fed by the reader goroutine and
// consumed by Execute, Interactive's Remote.Read or readiness waiting. It is
// closed by shutdown so blocked consumers wake up and observe EOF.
type outputQueue struct {
	mu     sync.Mutex
	buf    []byte
	closed bool
	wake   chan struct{} // capacity 1; signals "data or closed"
}

func newOutputQueue() *outputQueue {
	return &outputQueue{wake: make(chan struct{}, 1)}
}

// push appends binary output. Data pushed after close is dropped.
func (q *outputQueue) push(p []byte) {
	if len(p) == 0 {
		return
	}
	q.mu.Lock()
	if !q.closed {
		q.buf = append(q.buf, p...)
	}
	q.mu.Unlock()
	q.signal()
}

// close marks the queue closed and wakes consumers. Buffered data remains
// readable until drained.
func (q *outputQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *outputQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// take removes and returns all buffered bytes, if any.
func (q *outputQueue) take() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.buf) == 0 {
		return nil, false
	}
	out := append([]byte(nil), q.buf...)
	q.buf = nil
	return out, true
}

// isClosed reports whether the queue has been closed by shutdown.
func (q *outputQueue) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// readChunk blocks until output is available, the queue closes (io.EOF), or
// ctx ends. Buffered data is always returned before EOF.
func (q *outputQueue) readChunk(ctx context.Context) ([]byte, error) {
	for {
		if chunk, ok := q.take(); ok {
			return chunk, nil
		}
		if q.isClosed() {
			return nil, io.EOF
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			// Prefer data that raced with cancellation.
			if chunk, ok := q.take(); ok {
				return chunk, nil
			}
			return nil, ctx.Err()
		}
	}
}

// read implements io.Reader for the interactive relay. It blocks until output
// is available or the queue closes; Close/shutdown wakes it with io.EOF.
func (q *outputQueue) read(p []byte) (int, error) {
	for {
		q.mu.Lock()
		if len(q.buf) > 0 {
			n := copy(p, q.buf)
			q.buf = q.buf[n:]
			if len(q.buf) == 0 {
				q.buf = nil
			}
			q.mu.Unlock()
			return n, nil
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		<-q.wake
	}
}
