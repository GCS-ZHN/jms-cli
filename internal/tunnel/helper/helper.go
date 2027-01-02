package helper

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// Defaults applied by NewServer when the corresponding Config field is zero.
const (
	// DefaultListen binds an ephemeral port on the IPv4 loopback address.
	DefaultListen = "127.0.0.1:0"
	// DefaultMaxConnections is the default concurrent RPC connection limit.
	DefaultMaxConnections = 8
	// DefaultTerminateGrace is the default SIGTERM-to-SIGKILL grace for
	// process-group cleanup.
	DefaultTerminateGrace = 3 * time.Second
	// DefaultHandshakeTimeout is the default HELLO read limit per connection.
	DefaultHandshakeTimeout = 10 * time.Second
)

var (
	errStopped      = errors.New("helper: stopped")
	errNoToken      = errors.New("helper: received no authentication token")
	errTokenTooLong = errors.New("helper: authentication token is too long")
)

// Config configures the asset-side helper. Zero values select the documented
// defaults; Build is mandatory and must be verifiable.
type Config struct {
	// Listen is the loopback host:port to bind, default "127.0.0.1:0".
	// Non-loopback hosts are rejected by NewServer, and the bound address is
	// checked again after net.Listen. Port 0 asks the kernel for an ephemeral
	// port, reported in the ready line.
	Listen string
	// Protocol is the RPC protocol version to announce and accept. Zero
	// selects rpc.ProtocolVersion; any other unsupported value is rejected.
	Protocol int
	// Build is the tool version and revision to announce before the token
	// prompt and echo in every RPC ACK. It must satisfy buildinfo.Info.Validate.
	Build buildinfo.Info
	// SFTPPath optionally overrides the trusted sftp-server executable with an
	// absolute path. Empty probes rpc.DefaultSFTPCandidates. It is never taken
	// from the RPC client and never resolved through PATH or a shell.
	SFTPPath string
	// StdinWindow is the helper stdin byte-credit window in bytes. Zero
	// selects rpc.DefaultStdinWindow (1 MiB); valid explicit values are
	// rpc.MinStdinWindow..rpc.MaxStdinWindow.
	StdinWindow int
	// MaxConnections is the maximum number of concurrent data-operation RPC
	// connections. Zero selects DefaultMaxConnections. One authenticated
	// short-lived PING may additionally use its reserved slot outside this
	// limit; extra data connections are closed without starting an operation.
	MaxConnections int
	// Shell optionally overrides the user shell used by exec, pty and stdio.
	// Empty uses $SHELL and then /bin/bash. RPC clients cannot choose it.
	Shell string
	// TerminateGrace bounds SIGTERM-to-SIGKILL escalation when a session's
	// process group is cleaned up. Zero selects DefaultTerminateGrace.
	TerminateGrace time.Duration
	// HandshakeTimeout bounds how long a new RPC connection may take to send
	// its HELLO frame. Zero selects DefaultHandshakeTimeout.
	HandshakeTimeout time.Duration
	// Stdin supplies the one-line RPC token after the prompt and is then
	// watched for EOF; EOF triggers graceful shutdown. Zero selects os.Stdin.
	Stdin io.Reader
	// Stdout carries only the startup protocol lines (announcement, token
	// prompt, ready). Zero selects os.Stdout.
	Stdout io.Writer
	// Stderr receives startup diagnostics only. Zero selects os.Stderr.
	Stderr io.Writer
}

// Server is the asset-side helper endpoint: startup handshake, loopback
// listener, token authentication, bounded concurrent sessions and graceful
// shutdown. Create it with NewServer and run it with Run, or use Serve.
type Server struct {
	cfg Config

	stdin *bufio.Reader

	stopOnce sync.Once
	stopCh   chan struct{}
	stopMu   sync.Mutex
	stopErr  error

	closeStdinOnce sync.Once

	mu         sync.Mutex
	started    bool
	runDone    chan struct{}
	listener   net.Listener
	sessCancel context.CancelFunc
	conns      map[net.Conn]struct{}
	dataConns  int
	probeConns int
	ready      Ready
	isReady    bool

	wg sync.WaitGroup
}

// ParseListen splits an explicit host:port and rejects everything except a
// loopback host ("127.0.0.1", another 127/8 address, "::1" or "localhost").
// An empty host, a non-loopback host/name and an invalid port are errors
// matching ErrListen. A port of 0 is allowed and asks the kernel for an
// ephemeral port.
func ParseListen(value string) (host string, port int, err error) {
	host, portText, err := net.SplitHostPort(value)
	if err != nil {
		return "", 0, fmt.Errorf("%w: expected host:port", ErrListen)
	}
	if host == "" {
		return "", 0, fmt.Errorf("%w: an explicit loopback host is required", ErrListen)
	}
	if strings.EqualFold(host, "localhost") {
		host = "localhost"
	} else if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", 0, fmt.Errorf("%w: %s is not a loopback address", ErrListen, host)
	}
	port, err = strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("%w: invalid port", ErrListen)
	}
	return host, port, nil
}

// GenerateToken returns a fresh 256-bit random RPC token encoded as 64
// lowercase hex characters, suitable for one helper process. It uses
// crypto/rand; errors are returned without a token value.
func GenerateToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("helper: generate token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// NewServer validates cfg and returns a helper Server. It performs no I/O and
// writes nothing: the startup announcement is emitted by Run.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	host, port, err := ParseListen(cfg.Listen)
	if err != nil {
		return nil, err
	}
	cfg.Listen = net.JoinHostPort(host, strconv.Itoa(port))
	if cfg.Protocol == 0 {
		cfg.Protocol = rpc.ProtocolVersion
	}
	if err := rpc.CheckProtocol(cfg.Protocol); err != nil {
		return nil, err
	}
	if err := cfg.Build.Validate(); err != nil {
		return nil, fmt.Errorf("helper: invalid build identity: %w", err)
	}
	if cfg.SFTPPath != "" && !filepath.IsAbs(cfg.SFTPPath) {
		return nil, errors.New("helper: sftp-server override must be an absolute path")
	}
	if cfg.StdinWindow == 0 {
		cfg.StdinWindow = rpc.DefaultStdinWindow
	}
	if err := rpc.ValidateStdinWindow(cfg.StdinWindow); err != nil {
		return nil, fmt.Errorf("helper: %w", err)
	}
	if cfg.MaxConnections == 0 {
		cfg.MaxConnections = DefaultMaxConnections
	}
	if cfg.MaxConnections < 0 {
		return nil, errors.New("helper: max connections must be positive")
	}
	if cfg.TerminateGrace < 0 || cfg.HandshakeTimeout < 0 {
		return nil, errors.New("helper: timeouts must not be negative")
	}
	if cfg.TerminateGrace == 0 {
		cfg.TerminateGrace = DefaultTerminateGrace
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if cfg.Stdin == nil {
		cfg.Stdin = os.Stdin
	}
	if cfg.Stdout == nil {
		cfg.Stdout = os.Stdout
	}
	if cfg.Stderr == nil {
		cfg.Stderr = os.Stderr
	}
	return &Server{
		cfg:     cfg,
		stopCh:  make(chan struct{}),
		runDone: make(chan struct{}),
		conns:   make(map[net.Conn]struct{}),
	}, nil
}

// Serve runs a helper server built from cfg until stdin EOF, an RPC shutdown
// request, Shutdown or context cancellation. It returns nil for a graceful
// stop and ctx.Err() when ctx caused the stop.
func Serve(ctx context.Context, cfg Config) error {
	s, err := NewServer(cfg)
	if err != nil {
		return err
	}
	return s.Run(ctx)
}

// diag writes one startup diagnostic to stderr. It must never receive a token,
// command input or command output.
func (s *Server) diag(format string, args ...any) {
	if s.cfg.Stderr == nil {
		return
	}
	_, _ = fmt.Fprintf(s.cfg.Stderr, "jms serve: "+format+"\n", args...)
}

// writeAll writes every byte of p to w.
func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// writeLine writes one newline-terminated line to stdout and flushes it when
// the writer supports flushing.
func (s *Server) writeLine(line []byte) error {
	buf := make([]byte, 0, len(line)+1)
	buf = append(buf, line...)
	buf = append(buf, '\n')
	if err := writeAll(s.cfg.Stdout, buf); err != nil {
		return err
	}
	if f, ok := s.cfg.Stdout.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// writeJSONLine writes one compact JSON metadata line to stdout.
func (s *Server) writeJSONLine(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeLine(data)
}

// closeStdin closes the configured stdin, if it is closable, to unblock the
// token reader and the stdin watchdog during shutdown.
func (s *Server) closeStdin() {
	s.closeStdinOnce.Do(func() {
		if c, ok := s.cfg.Stdin.(io.Closer); ok {
			_ = c.Close()
		}
	})
}

// stopReason returns the recorded stop reason (nil for a graceful stop).
func (s *Server) stopReason() error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	return s.stopErr
}

// requestStop records the first stop reason and unblocks everything that may
// be waiting: the listener, active connections, the token reader and the stdin
// watchdog. It is idempotent and safe to call from any goroutine. The first
// caller's err wins; nil means a graceful stop.
func (s *Server) requestStop(err error) {
	s.stopOnce.Do(func() {
		s.stopMu.Lock()
		s.stopErr = err
		s.stopMu.Unlock()
		close(s.stopCh)

		s.mu.Lock()
		ln := s.listener
		cancel := s.sessCancel
		conns := make([]net.Conn, 0, len(s.conns))
		for c := range s.conns {
			conns = append(conns, c)
		}
		s.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if ln != nil {
			_ = ln.Close()
		}
		for _, c := range conns {
			_ = c.Close()
		}
		s.closeStdin()
	})
}

// watchContext turns context cancellation into a stop request.
func (s *Server) watchContext(ctx context.Context) {
	select {
	case <-ctx.Done():
		s.requestStop(ctx.Err())
	case <-s.stopCh:
	}
}

// waitHandlers waits for every connection handler to clean up its process
// group. The wait is bounded by the terminate grace plus a margin so a stuck
// handler cannot make shutdown unbounded; the timeout is reported to stderr.
func (s *Server) waitHandlers() {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	timeout := s.cfg.TerminateGrace + 10*time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.diag("active sessions did not stop within %s", timeout)
	}
}

// validToken reports whether token has an acceptable length and contains only
// printable non-space characters. It never echoes the token.
func validToken(token string) bool {
	if len(token) < rpc.MinTokenLength || len(token) > rpc.MaxTokenLength {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

// readTokenLine reads one line of at most limit bytes from r, without consuming
// anything past the newline. A final line without a newline is accepted; EOF
// before any byte is errNoToken.
func readTokenLine(r *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf) == 0 {
					return "", errNoToken
				}
				return string(buf), nil
			}
			return "", fmt.Errorf("helper: read token: %w", err)
		}
		if b == '\n' {
			return strings.TrimRight(string(buf), "\r"), nil
		}
		if len(buf) >= limit {
			return "", errTokenTooLong
		}
		buf = append(buf, b)
	}
}

// readToken reads and validates the one-line token from stdin. It aborts on
// context cancellation or an explicit stop request, closing stdin to unblock
// the reader goroutine.
func (s *Server) readToken(ctx context.Context) (string, error) {
	if s.stdin == nil {
		s.stdin = bufio.NewReader(s.cfg.Stdin)
	}
	type result struct {
		token string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		token, err := readTokenLine(s.stdin, rpc.MaxTokenLength+2)
		ch <- result{token: token, err: err}
	}()
	select {
	case <-ctx.Done():
		s.requestStop(ctx.Err())
		return "", ctx.Err()
	case <-s.stopCh:
		s.closeStdin()
		return "", errStopped
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		token := strings.TrimSpace(res.token)
		if !validToken(token) {
			return "", errors.New("helper: invalid authentication token")
		}
		return token, nil
	}
}

// watchStdin consumes any remaining stdin and triggers a graceful stop on EOF
// or read error. This is how the helper notices that its tunnel shell closed.
func (s *Server) watchStdin() {
	buf := make([]byte, 4096)
	for {
		if _, err := s.stdin.Read(buf); err != nil {
			s.requestStop(nil)
			return
		}
	}
}

// Run performs the startup handshake, binds the loopback listener and serves
// RPC connections until stdin EOF, an RPC shutdown request, Shutdown or
// context cancellation. It returns nil for a graceful stop (including all
// sessions cleaned up), ctx.Err() when ctx caused the stop, or a startup or
// listener error. Run may be called at most once per Server.
//
// stdout carries exactly three startup lines in order: the announcement JSON,
// the token prompt and the ready JSON. Nothing else is written to stdout by
// the helper itself.
func (s *Server) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("helper: server already started")
	}
	s.started = true
	s.mu.Unlock()
	defer close(s.runDone)
	go s.watchContext(ctx)
	defer s.requestStop(nil)

	// A Shutdown (or a cancelled context) before Run begins stops immediately
	// without emitting a partial startup handshake.
	select {
	case <-s.stopCh:
		return s.stopReason()
	default:
	}
	if err := ctx.Err(); err != nil {
		s.requestStop(err)
		return err
	}

	// The announcement must reach the launcher before the token is requested
	// or read, so the launcher can verify build identity and capabilities
	// before it sends the token anywhere.
	announcement := Announcement{
		Announce:        true,
		StartupProtocol: StartupProtocolVersion,
		RPCProtocol:     s.cfg.Protocol,
		Build:           s.cfg.Build,
		Capabilities:    rpc.Capabilities(),
		PID:             os.Getpid(),
	}
	if err := s.writeJSONLine(announcement); err != nil {
		s.diag("cannot write startup announcement: %v", err)
		return fmt.Errorf("helper: write announcement: %w", err)
	}
	if err := s.writeLine([]byte(TokenPrompt)); err != nil {
		s.diag("cannot write token prompt: %v", err)
		return fmt.Errorf("helper: write token prompt: %w", err)
	}

	s.stdin = bufio.NewReader(s.cfg.Stdin)
	token, err := s.readToken(ctx)
	if err != nil {
		if errors.Is(err, errStopped) {
			return s.stopReason()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if reason := s.stopReason(); reason != nil {
				return reason
			}
			return ctx.Err()
		}
		s.diag("cannot read authentication token: %v", err)
		return err
	}
	select {
	case <-s.stopCh:
		return s.stopReason()
	default:
	}

	handler, err := rpc.NewHandler(rpc.ServerConfig{
		Token:             token,
		Build:             s.cfg.Build,
		Protocol:          s.cfg.Protocol,
		Shell:             s.cfg.Shell,
		SFTPPath:          s.cfg.SFTPPath,
		StdinWindow:       s.cfg.StdinWindow,
		TerminateGrace:    s.cfg.TerminateGrace,
		HandshakeTimeout:  s.cfg.HandshakeTimeout,
		ShutdownRequested: func() { s.requestStop(nil) },
		Admission:         s.admitConnection,
	})
	if err != nil {
		s.diag("invalid serve configuration: %v", err)
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		s.diag("cannot listen on %s: %v", s.cfg.Listen, err)
		return fmt.Errorf("helper: listen on %s: %w", s.cfg.Listen, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		s.diag("refusing to serve on a non-loopback address")
		return fmt.Errorf("%w: bound listener is not loopback", ErrListen)
	}
	ready := Ready{
		Ready:           true,
		StartupProtocol: StartupProtocolVersion,
		RPCProtocol:     s.cfg.Protocol,
		Build:           s.cfg.Build,
		Capabilities:    rpc.Capabilities(),
		Host:            tcpAddr.IP.String(),
		Port:            tcpAddr.Port,
		PID:             os.Getpid(),
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.listener = ln
	s.sessCancel = sessCancel
	s.mu.Unlock()

	// cleanup must also close a listener or session context that was
	// registered after requestStop already ran (for example a shutdown or
	// context cancellation racing the token-to-ready transition), because
	// requestStop's once body would not see them.
	cleanup := func() {
		s.requestStop(nil)
		s.mu.Lock()
		ln := s.listener
		s.listener = nil
		cancel := s.sessCancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if ln != nil {
			_ = ln.Close()
		}
		s.waitHandlers()
		s.closeStdin()
	}
	defer cleanup()

	select {
	case <-s.stopCh:
		return s.stopReason()
	default:
	}
	// Publish the in-process ready state before the ready line becomes
	// observable to the launcher. A launcher may call Ready immediately after
	// reading the line, so updating only after the write is a race.
	s.mu.Lock()
	s.ready = ready
	s.isReady = true
	s.mu.Unlock()
	if err := s.writeJSONLine(ready); err != nil {
		s.mu.Lock()
		s.isReady = false
		s.ready = Ready{}
		s.mu.Unlock()
		s.diag("cannot publish readiness: %v", err)
		return fmt.Errorf("helper: write ready line: %w", err)
	}

	go s.watchStdin()

acceptLoop:
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.stopCh:
				break acceptLoop
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				break acceptLoop
			}
			acceptErr := fmt.Errorf("helper: accept connection: %w", err)
			s.requestStop(acceptErr)
			break acceptLoop
		}
		s.mu.Lock()
		stopping := false
		select {
		case <-s.stopCh:
			stopping = true
		default:
		}
		// One additional socket is allowed so an authenticated PING can use
		// its reserved slot when every data-operation slot is occupied.
		if stopping || len(s.conns) >= s.cfg.MaxConnections+1 {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			_ = handler.Serve(sessCtx, c)
		}(conn)
	}
	return s.stopReason()
}

// admitConnection enforces the data-operation limit after the RPC handler has
// authenticated the HELLO, while reserving one probe slot outside that limit.
func (s *Server) admitConnection(op string) (func(), bool) {
	if op == rpc.OpShutdown {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op == rpc.OpPing {
		if s.probeConns >= 1 {
			return nil, false
		}
		s.probeConns++
		return func() {
			s.mu.Lock()
			if s.probeConns > 0 {
				s.probeConns--
			}
			s.mu.Unlock()
		}, true
	}
	if s.dataConns >= s.cfg.MaxConnections {
		return nil, false
	}
	s.dataConns++
	return func() {
		s.mu.Lock()
		if s.dataConns > 0 {
			s.dataConns--
		}
		s.mu.Unlock()
	}, true
}

// Shutdown requests a graceful stop and waits until Run has finished cleaning
// up all sessions and closed the listener, or until ctx is done. It is safe to
// call before Run or concurrently with it, and may be called more than once.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.requestStop(nil)
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return nil
	}
	select {
	case <-s.runDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ready returns the ready metadata emitted by Run, and whether the helper has
// reached the ready state. The returned Capabilities slice is a copy.
func (s *Server) Ready() (Ready, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isReady {
		return Ready{}, false
	}
	ready := s.ready
	ready.Capabilities = append([]string(nil), ready.Capabilities...)
	return ready, true
}
