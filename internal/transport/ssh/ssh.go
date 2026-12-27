// Package ssh implements the terminal backend that runs commands and
// interactive shells on a JumpServer asset through KoKo's SSH service (port
// 2222) using one-use connection tokens. Dial exposes the raw authenticated
// connection for SFTP and ssh-pipe users that share the same token, keepalive
// and close lifecycle.
package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

const (
	// KokoSSHPort is the TCP port of KoKo's SSH service. It is independent of
	// the JumpServer HTTP(S) port.
	KokoSSHPort = 2222

	// DefaultCommandTimeout bounds an Execute call when ExecOptions.Timeout is
	// zero.
	DefaultCommandTimeout = 30 * time.Second
	// DefaultConnectTimeout bounds one TCP dial plus SSH handshake attempt.
	DefaultConnectTimeout = 15 * time.Second
	// DefaultKeepaliveInterval is the transport keepalive period.
	DefaultKeepaliveInterval = 30 * time.Second

	// backendName is the stable transport backend identifier.
	backendName = "ssh"
	// defaultProtocol and defaultConnectMethod are the connection-token values
	// for an exec/interactive terminal. SFTP callers override ConnectMethod
	// while keeping Protocol "ssh".
	defaultProtocol      = "ssh"
	defaultConnectMethod = "web_cli"
	// keepaliveRequest is the OpenSSH keepalive global request name.
	keepaliveRequest = "keepalive@openssh.com"
	// defaultAbortGrace is how long Execute waits for a graceful channel close
	// acknowledgment before dropping the whole transport.
	defaultAbortGrace = 1 * time.Second
	// hardAbortGrace bounds how long Execute waits for Session.Wait to return
	// after the transport has been told to close.
	hardAbortGrace = 2 * time.Second
)

// Sentinel errors. Errors returned by Dial, Open and Execute wrap one of these
// so callers can classify failures without matching message text. Timeouts
// and cancellations also wrap the relevant context error and/or ErrTimeout.
var (
	// ErrToken reports failure to create a KoKo connection token.
	ErrToken = errors.New("ssh: connection token failed")
	// ErrConnect reports a TCP dial, SSH handshake or authentication failure.
	ErrConnect = errors.New("ssh: connect failed")
	// ErrExec reports failure to open a session channel, start the command or
	// interactive shell, wait for it, or loss of the connection while it was
	// running.
	ErrExec = errors.New("ssh: command execution failed")
	// ErrClosed reports use of a terminal after Close was called.
	ErrClosed = errors.New("ssh: terminal closed")
	// ErrTimeout reports that an Execute call exceeded its overall timeout.
	ErrTimeout = errors.New("ssh: command timed out")
)

func init() {
	// Register once at package initialization. Registration can only fail on a
	// duplicate "ssh" entry (or an impossible internal programming error), so
	// panicking is the right response to a corrupted process-wide registry.
	if err := transport.RegisterBackend(
		backendName,
		Open,
		transport.CapabilityExec,
		transport.CapabilityInteractive,
	); err != nil {
		panic(fmt.Sprintf("ssh: register backend %q: %v", backendName, err))
	}
}

// DialOptions controls how Dial establishes a KoKo SSH connection.
type DialOptions struct {
	// Protocol is the JumpServer protocol for the connection token. Empty
	// defaults to "ssh".
	Protocol string
	// ConnectMethod is the token connect_method. Empty defaults to "web_cli"
	// for exec/interactive terminals; SFTP callers pass Protocol "ssh" and
	// ConnectMethod "web_sftp".
	ConnectMethod string
	// ConnectTimeout bounds one token-create + dial + handshake attempt. Zero
	// defaults to DefaultConnectTimeout (15s).
	ConnectTimeout time.Duration
	// KeepaliveInterval is the transport keepalive period. Zero defaults to
	// DefaultKeepaliveInterval (30s).
	KeepaliveInterval time.Duration
}

// withDefaults fills zero-valued options with the production defaults.
func (o DialOptions) withDefaults() DialOptions {
	if o.Protocol == "" {
		o.Protocol = defaultProtocol
	}
	if o.ConnectMethod == "" {
		o.ConnectMethod = defaultConnectMethod
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = DefaultConnectTimeout
	}
	if o.KeepaliveInterval <= 0 {
		o.KeepaliveInterval = DefaultKeepaliveInterval
	}
	return o
}

// Conn is one authenticated SSH connection to KoKo opened with a one-use
// connection token. The authenticated x/crypto/ssh client is exposed for
// callers that open their own channels or subsystems (SFTP, ssh-pipe); the
// connection's keepalive and close state stay owned by Conn.
//
// Callers must not close Client directly: call Close so keepalive goroutines
// stop and the transport is released. Close is idempotent and safe for
// concurrent use. Channel operations on Client are safe for concurrent use as
// provided by x/crypto/ssh, but callers must stop using Client once Close
// begins.
type Conn struct {
	// Client is the authenticated SSH client. It is valid until Close and must
	// not be closed directly by callers.
	Client *xssh.Client

	done              chan struct{} // closed by Close; aborts keepalive
	connClosed        chan struct{} // closed when the transport ends for any reason
	closed            atomic.Bool
	closeOnce         sync.Once
	closeErr          error
	keepaliveWG       sync.WaitGroup
	keepaliveInterval time.Duration
}

// Dial connects to asset through KoKo's SSH service and returns a raw,
// keepalive-maintained SSH connection for callers that manage their own
// channels or subsystems (SFTP, ssh-pipe).
//
// Dial creates a fresh short-lived connection token with opts.Protocol and
// opts.ConnectMethod, dials the JumpServer host on port 2222, and
// authenticates as "JMS-{token.ID}" with token.Value as the password. Tokens
// are never cached and every attempt uses a new one.
//
// If token creation, the TCP dial or the SSH handshake fails, Dial repeats the
// complete flow once with a fresh token, matching the legacy Python client's
// single retry. It does not retry when the caller's context has ended. Dial
// never retries a later command, channel or subsystem operation; callers are
// responsible for their own operation semantics. Context cancellation and
// deadlines are honored during token creation, dialing and the handshake.
//
// The returned connection owns a transport keepalive that stops on Close or
// when the peer closes the transport. The caller must Close it.
func Dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts DialOptions) (*Conn, error) {
	o := defaultOpenOptions()
	o.DialOptions = opts
	return dialConn(ctx, session, asset, o)
}

// openOptions carries the exported DialOptions plus internal tuning and test
// seams (port, dialer, host-key callback, abort grace) used by Open and Dial.
type openOptions struct {
	DialOptions
	kokoPort        int
	abortGrace      time.Duration
	dial            func(ctx context.Context, network, address string) (net.Conn, error)
	hostKeyCallback xssh.HostKeyCallback
}

func defaultOpenOptions() openOptions {
	dialer := &net.Dialer{}
	return openOptions{
		DialOptions: DialOptions{
			Protocol:          defaultProtocol,
			ConnectMethod:     defaultConnectMethod,
			ConnectTimeout:    DefaultConnectTimeout,
			KeepaliveInterval: DefaultKeepaliveInterval,
		},
		kokoPort:        KokoSSHPort,
		abortGrace:      defaultAbortGrace,
		dial:            dialer.DialContext,
		hostKeyCallback: trustAnyHostKey,
	}
}

// withDefaults fills zero-valued exported options and internal tunables so
// callers that construct openOptions directly still get production behavior
// for anything they did not set.
func (o openOptions) withDefaults() openOptions {
	d := defaultOpenOptions()
	o.DialOptions = o.DialOptions.withDefaults()
	if o.kokoPort == 0 {
		o.kokoPort = d.kokoPort
	}
	if o.abortGrace <= 0 {
		o.abortGrace = d.abortGrace
	}
	if o.dial == nil {
		o.dial = d.dial
	}
	if o.hostKeyCallback == nil {
		o.hostKeyCallback = d.hostKeyCallback
	}
	return o
}

// trustAnyHostKey accepts any host key presented by KoKo.
//
// KoKo may present an ephemeral or per-node host key, and the legacy Python
// client opens a Paramiko Transport without pinning or verifying a host key.
// P0/P1 preserve that trust model deliberately through this explicit callback
// (x/crypto/ssh rejects a nil HostKeyCallback rather than defaulting to trust).
// Known-hosts pinning or TOFU is intentionally out of scope; this backend is
// not a general-purpose SSH client.
func trustAnyHostKey(_ string, _ net.Addr, _ xssh.PublicKey) error {
	return nil
}

// Open connects to asset through KoKo's SSH service and returns a terminal
// that owns the resulting SSH connection until Close.
//
// Open uses Dial's default SSH terminal token (protocol "ssh", connect_method
// "web_cli", KoKo port 2222, 15s connect timeout, 30s keepalive) and the same
// single fresh-token retry. The returned terminal implements
// transport.InteractiveTerminal: Execute runs commands over exec channels and
// Interactive relays an interactive shell on the local terminal.
//
// The returned terminal must be closed by the caller.
func Open(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error) {
	return open(ctx, session, asset, defaultOpenOptions())
}

// open is Open with test-injectable options.
func open(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts openOptions) (*terminal, error) {
	conn, err := dialConn(ctx, session, asset, opts)
	if err != nil {
		return nil, err
	}
	return newTerminal(conn, opts.withDefaults().abortGrace), nil
}

// dialConn implements Dial/Open's shared token-create + dial + handshake flow.
func dialConn(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts openOptions) (*Conn, error) {
	opts = opts.withDefaults()

	host, err := jumpServerHost(session.BaseURL())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnect, err)
	}
	address := net.JoinHostPort(host, strconv.Itoa(opts.kokoPort))

	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctxEndedErr(ctx); err != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("%w: %w", lastErr, err)
			}
			return nil, fmt.Errorf("%w: %w", ErrConnect, err)
		}

		client, err := connectOnce(ctx, session, asset, address, opts)
		if err == nil {
			return newConn(client, opts.KeepaliveInterval), nil
		}
		lastErr = err

		// A retry cannot succeed once the caller's context has ended, and
		// hammering the server after cancellation would violate the deadline.
		if ctxErr := ctxEndedErr(ctx); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", err, ctxErr)
		}
		if attempt == 1 {
			// Only safe diagnostics: host, port and the phase-tagged error.
			// Token IDs and values are never logged.
			slog.Debug("ssh: connection attempt failed; retrying once with a fresh token",
				"host", host, "port", opts.kokoPort, "error", err)
		}
	}
	return nil, lastErr
}

// connectOnce performs a single token-create + dial + handshake attempt.
func connectOnce(
	ctx context.Context,
	session jumpserver.Session,
	asset jumpserver.Asset,
	address string,
	opts openOptions,
) (*xssh.Client, error) {
	// KoKo connection tokens are single-use, so every attempt creates its own.
	token, err := session.CreateConnectionToken(ctx, asset, opts.Protocol, opts.ConnectMethod)
	if err != nil {
		return nil, wrapContextErr(ErrToken, ctx, err)
	}
	if token.ID == "" || token.Value == "" {
		// Never include token fields in the error.
		return nil, fmt.Errorf("%w: server returned an incomplete connection token", ErrToken)
	}

	// Bound the complete dial + handshake attempt, while letting a shorter
	// caller deadline win.
	attemptDeadline := time.Now().Add(opts.ConnectTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(attemptDeadline) {
		attemptDeadline = deadline
	}
	dialCtx, cancelDial := context.WithDeadline(ctx, attemptDeadline)
	defer cancelDial()

	conn, err := opts.dial(dialCtx, "tcp", address)
	if err != nil {
		return nil, wrapConnectErr(ctx, fmt.Errorf("dial %s: %w", address, err))
	}

	if err := conn.SetDeadline(attemptDeadline); err != nil {
		_ = conn.Close()
		return nil, wrapConnectErr(ctx, fmt.Errorf("set handshake deadline for %s: %w", address, err))
	}

	// A socket deadline covers the attempt timeout; this watcher also aborts a
	// handshake promptly when the caller cancels ctx before that deadline.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	config := &xssh.ClientConfig{
		User:            "JMS-" + token.ID,
		Auth:            []xssh.AuthMethod{xssh.Password(token.Value)},
		HostKeyCallback: opts.hostKeyCallback,
	}
	sshConn, chans, reqs, handshakeErr := xssh.NewClientConn(conn, address, config)
	close(stopWatch)
	<-watchDone

	if handshakeErr != nil {
		_ = conn.Close()
		return nil, wrapConnectErr(ctx, fmt.Errorf("handshake with %s: %w", address, handshakeErr))
	}
	if err := ctxEndedErr(ctx); err != nil {
		// The watcher may have closed the socket concurrently with a
		// successful handshake; never return a dead connection as success.
		_ = sshConn.Close()
		return nil, wrapConnectErr(ctx, err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = sshConn.Close()
		return nil, wrapConnectErr(ctx, fmt.Errorf("clear handshake deadline for %s: %w", address, err))
	}

	return xssh.NewClient(sshConn, chans, reqs), nil
}

// newConn wraps an authenticated client and starts its transport keepalive and
// connection watcher.
func newConn(client *xssh.Client, keepaliveInterval time.Duration) *Conn {
	c := &Conn{
		Client:            client,
		done:              make(chan struct{}),
		connClosed:        make(chan struct{}),
		keepaliveInterval: keepaliveInterval,
	}
	c.keepaliveWG.Add(2)
	go c.watchConnection()
	go c.keepaliveLoop()
	return c
}

// watchConnection observes transport shutdown (local Close or remote drop) so
// keepalive stops even when the caller has not called Close yet.
func (c *Conn) watchConnection() {
	defer c.keepaliveWG.Done()
	_ = c.Client.Wait()
	close(c.connClosed)
}

// keepaliveLoop sends transport-level keepalives until the connection or its
// owner closes.
func (c *Conn) keepaliveLoop() {
	defer c.keepaliveWG.Done()
	ticker := time.NewTicker(c.keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.done:
			return
		case <-c.connClosed:
			return
		case <-ticker.C:
			// wantReply=false: KoKo may not answer an unknown global request,
			// and a missing reply must not stall this goroutine. The connection
			// watcher detects actual transport closure independently.
			if _, _, err := c.Client.SendRequest(keepaliveRequest, false, nil); err != nil {
				// Never close the connection from here: a keepalive error can
				// race with a normal Close, and callers report real transport
				// failures through their channel operations.
				select {
				case <-c.done:
					return
				case <-c.connClosed:
					return
				default:
				}
				slog.Debug("ssh: keepalive request failed", "error", err)
			}
		}
	}
}

// Close closes the SSH connection and stops the keepalive goroutines. It is
// safe to call more than once and from multiple goroutines; repeated calls
// return the same result. Callers must not use Client after Close begins.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.done)

		err := c.Client.Close()
		// The transport may already have been closed by the peer or by an
		// Execute abort; closing an already closed transport is not an error.
		if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
			err = nil
		}
		c.closeErr = err

		// Wait for the connection watcher and keepalive goroutine to exit so
		// Close does not leak goroutines.
		c.keepaliveWG.Wait()
	})
	return c.closeErr
}

// ctxEndedErr reports why ctx has ended, or nil while it is still live.
//
// A socket deadline derived from the context can fire just before the context
// timer goroutine records DeadlineExceeded. Treating a passed deadline as
// ended here closes that window so Dial never starts a retry (and never
// consumes a fresh token) for an attempt that already hit the caller's
// deadline.
func ctxEndedErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// wrapContextErr wraps err with sentinel and appends the caller's context error
// when the context ended concurrently, without duplicating it.
func wrapContextErr(sentinel error, ctx context.Context, err error) error {
	if ctxErr := ctxEndedErr(ctx); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = fmt.Errorf("%w: %w", err, ctxErr)
	}
	return fmt.Errorf("%w: %w", sentinel, err)
}

// wrapConnectErr classifies dial/handshake failures as ErrConnect and keeps
// the caller's context error discoverable with errors.Is.
func wrapConnectErr(ctx context.Context, err error) error {
	return wrapContextErr(ErrConnect, ctx, err)
}

// jumpServerHost extracts the JumpServer host name from the session base URL.
func jumpServerHost(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", errors.New("empty JumpServer base URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		// Do not echo the URL, which could contain userinfo.
		return "", errors.New("invalid JumpServer base URL")
	}
	host := parsed.Hostname()
	if host == "" {
		return "", errors.New("JumpServer base URL has no host")
	}
	return host, nil
}

// terminal is the SSH implementation of transport.InteractiveTerminal. It owns
// one Conn (and therefore one consumed KoKo token) and serializes Execute and
// Interactive calls through a single operation mutex.
type terminal struct {
	conn       *Conn
	closed     atomic.Bool
	closeOnce  sync.Once
	closeErr   error
	opMu       sync.Mutex // serializes Execute/Interactive; Close waits for it after closing conn
	abortGrace time.Duration
}

var (
	_ transport.Terminal            = (*terminal)(nil)
	_ transport.InteractiveTerminal = (*terminal)(nil)
	_ transport.OpenFunc            = Open
)

func newTerminal(conn *Conn, abortGrace time.Duration) *terminal {
	return &terminal{conn: conn, abortGrace: abortGrace}
}

// BackendName returns "ssh".
func (t *terminal) BackendName() string {
	return backendName
}

// Close closes the SSH connection, stops keepalive, and waits for any
// in-flight Execute or Interactive call to return. It is safe to call more
// than once and from multiple goroutines; repeated calls return the same
// result. Closing the terminal unblocks an active Interactive relay or Execute.
func (t *terminal) Close() error {
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		// Closing the connection first unblocks any active Execute/Interactive
		// operation, so waiting for the operation mutex below cannot deadlock.
		t.closeErr = t.conn.Close()
		t.opMu.Lock()
		t.opMu.Unlock()
	})
	return t.closeErr
}

// commandOutcome is the result of the goroutine that starts and waits for one
// remote command. Buffered channel delivery guarantees that goroutine exits
// even when Execute has already returned after an abort.
type commandOutcome struct {
	startErr error
	waitErr  error
}

// Execute runs command on a fresh SSH exec channel. Execute and Interactive
// are serialized per terminal.
//
// The overall timeout is ExecOptions.Timeout, defaulting to
// DefaultCommandTimeout; a shorter context deadline wins. A non-zero remote
// exit status is a normal result: ExitCode carries it and the error is nil.
// Cancellation, timeouts, transport loss and lifecycle failures are returned
// as errors, together with whatever stdout/stderr bytes were captured.
//
// stdout and stderr are returned as raw bytes; trimming or decoding is the
// caller's responsibility.
func (t *terminal) Execute(
	ctx context.Context,
	command string,
	opts transport.ExecOptions,
) (transport.ExecResult, error) {
	t.opMu.Lock()
	defer t.opMu.Unlock()

	if t.closed.Load() {
		return transport.ExecResult{}, ErrClosed
	}
	if err := ctxEndedErr(ctx); err != nil {
		return transport.ExecResult{}, execContextErr(err)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCommandTimeout
	}
	// context.WithTimeout keeps the earlier of ctx's deadline and this one.
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	session, err := t.conn.Client.NewSession()
	if err != nil {
		if t.closed.Load() {
			return transport.ExecResult{}, fmt.Errorf("%w: %w", ErrClosed, err)
		}
		return transport.ExecResult{}, fmt.Errorf("%w: open session: %w", ErrExec, err)
	}
	// Best-effort cleanup; closing an already finished session is harmless.
	defer func() { _ = session.Close() }()

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	session.Stdout = stdout
	session.Stderr = stderr

	if err := execCtx.Err(); err != nil {
		return transport.ExecResult{}, t.abortError(execCtx)
	}

	// Start and Wait run in their own goroutine so a hung exec request or a
	// hung command cannot block Execute past its deadline. Session.Close and
	// (as a last resort) closing the connection unblock both.
	runCh := make(chan commandOutcome, 1)
	go func() {
		if err := session.Start(command); err != nil {
			runCh <- commandOutcome{startErr: err}
			return
		}
		runCh <- commandOutcome{waitErr: session.Wait()}
	}()

	var outcome commandOutcome
	var abortErr error
	select {
	case outcome = <-runCh:
		// Command finished naturally, possibly with a non-zero exit status.
	case <-execCtx.Done():
		abortErr = t.abortError(execCtx)
		outcome = t.abortRun(session, runCh)
	case <-t.conn.done:
		abortErr = fmt.Errorf("%w: terminal closed while command was running", ErrClosed)
		outcome = t.abortRun(session, runCh)
	}

	res := resultFrom(stdout, stderr, 0)
	if abortErr != nil {
		return res, abortErr
	}

	if outcome.startErr != nil {
		if t.closed.Load() {
			return res, fmt.Errorf("%w: %w", ErrClosed, outcome.startErr)
		}
		return res, fmt.Errorf("%w: start command: %w", ErrExec, outcome.startErr)
	}
	if outcome.waitErr == nil {
		return res, nil
	}

	// A non-zero remote exit status is a normal ExecResult, not an error.
	// Signals are reported by x/crypto/ssh as 128+signal in ExitCode.
	var exitErr *xssh.ExitError
	if errors.As(outcome.waitErr, &exitErr) {
		if status := exitErr.ExitStatus(); status >= 0 {
			res.ExitCode = status
			return res, nil
		}
	}
	if t.closed.Load() {
		return res, fmt.Errorf("%w: %w", ErrClosed, outcome.waitErr)
	}
	return res, fmt.Errorf("%w: %w", ErrExec, outcome.waitErr)
}

// abortError classifies why an in-flight Execute was aborted.
func (t *terminal) abortError(execCtx context.Context) error {
	if t.closed.Load() {
		return fmt.Errorf("%w: terminal closed while command was running", ErrClosed)
	}
	return execContextErr(execCtx.Err())
}

// execContextErr classifies an Execute context failure. A deadline is reported
// as both a timeout and the underlying context error; cancellation wraps
// context.Canceled.
func execContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w: %w", ErrExec, ErrTimeout, context.DeadlineExceeded)
	}
	return fmt.Errorf("%w: %w", ErrExec, err)
}

// abortRun closes the session channel so that blocked reads and Session.Wait
// unblock, then waits a bounded time for the command goroutine to finish. If
// the peer does not acknowledge the channel close promptly (for example a dead
// network path), the whole transport is closed as a last resort so Execute can
// never hang past its deadline.
func (t *terminal) abortRun(session *xssh.Session, runCh <-chan commandOutcome) commandOutcome {
	_ = session.Close()

	grace := time.NewTimer(t.abortGrace)
	defer grace.Stop()
	select {
	case outcome := <-runCh:
		return outcome
	case <-t.conn.done:
		// Close is tearing down the transport; Wait should return promptly.
		return waitOutcome(runCh, hardAbortGrace)
	case <-t.conn.connClosed:
		return waitOutcome(runCh, hardAbortGrace)
	case <-grace.C:
		// The channel close was not acknowledged in time. Dropping the
		// transport guarantees blocked channel reads and Wait unblock; the
		// terminal is unusable afterwards and Execute reports the timeout.
		_ = t.conn.Close()
		return waitOutcome(runCh, hardAbortGrace)
	}
}

func waitOutcome(runCh <-chan commandOutcome, limit time.Duration) commandOutcome {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case outcome := <-runCh:
		return outcome
	case <-timer.C:
		return commandOutcome{waitErr: errors.New("ssh: session did not stop after close")}
	}
}

func resultFrom(stdout, stderr *syncBuffer, exitCode int) transport.ExecResult {
	return transport.ExecResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: exitCode,
	}
}

// syncBuffer collects one output stream written by x/crypto/ssh's copy
// goroutines. Access is synchronized because writes may still be in flight
// when Execute returns after an abort, and result snapshots must be safe.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}
