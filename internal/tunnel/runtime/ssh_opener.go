package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/helper"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

const (
	// helperLineLimit bounds one line of helper-shell stdout. Shell banners
	// are skipped line by line; startup protocol lines are much smaller.
	helperLineLimit = 1 << 20
	// helperShutdownGrace bounds waiting for the helper shell to exit after
	// its stdin is closed during Close.
	helperShutdownGrace = 3 * time.Second
	// helperForceCloseGrace bounds waiting for the watcher after the SSH
	// transport is forcibly closed.
	helperForceCloseGrace = 2 * time.Second
	// channelDialTimeout bounds opening one direct-tcpip channel to the
	// helper loopback listener.
	channelDialTimeout = 10 * time.Second
	// rpcHandshakeTimeout bounds the RPC HELLO/ACK exchange.
	rpcHandshakeTimeout = 10 * time.Second
	// rpcCancelGrace bounds waiting for the helper's EXIT after a CANCEL.
	rpcCancelGrace = 2 * time.Second
)

// sshOpener is the production Opener. It owns one KoKo SSH transport (one
// one-use connection token) and one helper running in that transport's no-PTY
// shell channel. Operations open one direct-tcpip channel each to the helper's
// loopback listener and speak internal/tunnel/rpc.
type sshOpener struct {
	session jumpserver.Session
	helper  HelperConfig

	// setupMu serializes Ensure and link replacement.
	setupMu sync.Mutex

	mu          sync.Mutex
	closed      bool
	link        *sshLink
	last        LinkInfo
	pendingConn *ssh.Conn
	setupCancel context.CancelFunc
}

// newSSHOpener constructs the production asset-link opener for one daemon.
// No network I/O happens until Ensure.
func newSSHOpener(session jumpserver.Session, _ Target, helperCfg HelperConfig, _ buildinfo.Info) (Opener, error) {
	if session == nil {
		return nil, fmt.Errorf("%w: nil JumpServer session", ErrHelper)
	}
	if err := helperCfg.validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid helper configuration: %v", ErrHelper, err)
	}
	return &sshOpener{
		session: session,
		helper:  helperCfg,
	}, nil
}

// LinkInfo reports the live asset link state without I/O.
func (o *sshOpener) LinkInfo() LinkInfo {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.link != nil && !o.link.closed.Load() {
		return o.link.info()
	}
	last := o.last
	last.Up = false
	last.ServePID = 0
	last.ServePort = 0
	return last
}

// sshLink is one established SSH transport plus helper shell generation.
type sshLink struct {
	conn    *ssh.Conn
	shell   *xssh.Session
	stdin   io.WriteCloser
	scanner *bufio.Scanner

	token     string
	addr      string
	helper    buildinfo.Info
	protocol  int
	caps      []string
	servePID  int
	servePort int

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

// info renders this link's metadata (Up reflects the current liveness).
func (l *sshLink) info() LinkInfo {
	return LinkInfo{
		Up:           !l.closed.Load(),
		Helper:       l.helper,
		Protocol:     l.protocol,
		Capabilities: append([]string(nil), l.caps...),
		ServePID:     l.servePID,
		ServePort:    l.servePort,
	}
}

// watch drains any remaining helper stdout, waits for the helper shell to end
// and closes the transport so active RPC channels fail. It closes done last.
func (l *sshLink) watch() {
	defer close(l.done)
	for l.scanner.Scan() {
		// The helper writes nothing else to stdout after the ready line, but
		// continue draining so it can never block on its stdout pipe.
	}
	_ = l.shell.Wait()
	l.closed.Store(true)
	_ = l.shell.Close()
	_ = l.conn.Close()
}

// shutdown closes helper stdin (EOF triggers the helper's graceful shutdown),
// waits a bounded grace for the shell to exit, then forces the transport
// closed. It is safe to call more than once and concurrently with watch.
func (l *sshLink) shutdown() {
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		if l.stdin != nil {
			_ = l.stdin.Close()
		}
		select {
		case <-l.done:
			return
		case <-time.After(helperShutdownGrace):
		}
		_ = l.shell.Close()
		_ = l.conn.Close()
		select {
		case <-l.done:
		case <-time.After(helperForceCloseGrace):
		}
	})
}

// Close closes the asset link and the helper. Pending setup is cancelled and
// its transport closed. It is safe to call more than once.
func (o *sshOpener) Close() error {
	o.mu.Lock()
	o.closed = true
	cancel := o.setupCancel
	pending := o.pendingConn
	link := o.link
	o.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if pending != nil {
		_ = pending.Close()
	}
	if link != nil {
		link.shutdown()
	}
	return nil
}

// Ensure establishes the SSH/helper link for asset when it is down, or
// verifies and returns the existing link. Setup uses transportssh.Dial, which
// creates one fresh one-use connection token and retries the connect once
// with another fresh token; this method never retries an operation.
func (o *sshOpener) Ensure(ctx context.Context, asset jumpserver.Asset) (LinkInfo, error) {
	o.setupMu.Lock()
	defer o.setupMu.Unlock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return LinkInfo{}, fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	if l := o.link; l != nil && !l.closed.Load() {
		info := l.info()
		o.mu.Unlock()
		return info, nil
	}
	old := o.link
	o.link = nil
	setupCtx, cancel := context.WithCancel(ctx)
	o.setupCancel = cancel
	o.mu.Unlock()

	if old != nil {
		old.shutdown()
	}
	defer func() {
		cancel()
		o.mu.Lock()
		o.setupCancel = nil
		o.mu.Unlock()
	}()

	link, err := o.setup(setupCtx, asset)
	if err != nil {
		return LinkInfo{}, err
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		link.shutdown()
		return LinkInfo{}, fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	o.link = link
	o.last = link.info()
	o.mu.Unlock()
	return link.info(), nil
}

// setup performs one SSH + shell + helper startup handshake. It starts the
// link watcher before returning success.
func (o *sshOpener) setup(ctx context.Context, asset jumpserver.Asset) (*sshLink, error) {
	conn, err := ssh.Dial(ctx, o.session, asset, ssh.DialOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: connect asset SSH transport: %w", ErrHelper, err)
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	o.pendingConn = conn
	o.mu.Unlock()
	clearPending := func() {
		o.mu.Lock()
		if o.pendingConn == conn {
			o.pendingConn = nil
		}
		o.mu.Unlock()
	}

	var (
		shell  *xssh.Session
		stdin  io.WriteCloser
		linkOK bool
	)
	defer func() {
		if linkOK {
			return
		}
		clearPending()
		if stdin != nil {
			_ = stdin.Close()
		}
		if shell != nil {
			_ = shell.Close()
		}
		_ = conn.Close()
	}()

	// Open exactly one no-PTY shell channel on the KoKo transport. The helper
	// runs inside this channel; no exec channel or second asset session is
	// used.
	shell, err = conn.Client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("%w: open helper shell channel: %w", ErrHelper, err)
	}
	shell.Stderr = io.Discard
	stdoutR, err := shell.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: open helper shell stdout: %w", ErrHelper, err)
	}
	stdin, err = shell.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: open helper shell stdin: %w", ErrHelper, err)
	}
	if err := shell.Shell(); err != nil {
		return nil, fmt.Errorf("%w: start no-PTY shell: %w", ErrHelper, err)
	}

	// Abort the shell/transport promptly if ctx ends during startup.
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = shell.Close()
			_ = conn.Close()
		case <-watchStop:
		}
	}()
	watchStopped := false
	stopWatch := func() {
		if watchStopped {
			return
		}
		watchStopped = true
		close(watchStop)
		<-watchDone
	}
	defer stopWatch()

	cmdLine, err := helperCommandLine(o.helper)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHelper, err)
	}
	if _, err := io.WriteString(stdin, cmdLine+"\n"); err != nil {
		return nil, fmt.Errorf("%w: start helper command: %w", ErrHelper, err)
	}

	// Scan line by line: KoKo/shell banners and prompts may surround helper
	// output. Only helper.ParseAnnouncement/ParseReady lines are protocol
	// lines; everything else is skipped.
	scanner := bufio.NewScanner(stdoutR)
	scanner.Buffer(make([]byte, 4096), helperLineLimit)

	var (
		ann       helper.Announcement
		haveAnn   bool
		token     string
		tokenSent bool
		ready     helper.Ready
		haveReady bool
	)
	for scanner.Scan() {
		line := scanner.Bytes()
		// A no-PTY login shell may leave its prompt on the wire without a
		// trailing newline before the helper starts writing, and KoKo may
		// surround helper output with banners. Recognize the token prompt as
		// a whole line or as the tail of a prompt-prefixed line, and extract
		// JSON objects embedded anywhere in a line instead of assuming the
		// helper's output starts the line.
		if helper.IsTokenPrompt(line) || hasTokenPromptSuffix(line) {
			if !haveAnn {
				return nil, fmt.Errorf("%w: helper requested its token before announcing its identity", ErrHelper)
			}
			if tokenSent {
				continue
			}
			token, err = helper.GenerateToken()
			if err != nil {
				return nil, fmt.Errorf("%w: generate helper token: %v", ErrHelper, err)
			}
			// The token is only ever written to the helper's inherited shell
			// stdin and to RPC HELLO frames. It is never logged.
			if _, err := io.WriteString(stdin, token+"\n"); err != nil {
				return nil, fmt.Errorf("%w: send helper token: %w", ErrHelper, err)
			}
			tokenSent = true
			continue
		}
		for _, candidate := range extractJSONObjects(line) {
			if !haveAnn {
				a, perr := helper.ParseAnnouncement(candidate)
				if perr != nil {
					continue
				}
				// Verify helper build, RPC protocol and required capabilities
				// BEFORE any token is sent.
				if err := helper.CheckAnnouncement(a, o.helper.BuildInfo, o.helper.RequiredCapabilities...); err != nil {
					return nil, fmt.Errorf("%w: helper announcement rejected: %w", ErrHelper, err)
				}
				if a.RPCProtocol != o.helper.Protocol {
					return nil, fmt.Errorf("%w: helper RPC protocol %d does not match configured protocol %d", ErrHelper, a.RPCProtocol, o.helper.Protocol)
				}
				ann = a
				haveAnn = true
				break
			}
			if tokenSent {
				r, perr := helper.ParseReady(candidate)
				if perr != nil {
					continue
				}
				if err := helper.CheckReady(r, ann, o.helper.BuildInfo); err != nil {
					return nil, fmt.Errorf("%w: helper ready line rejected: %w", ErrHelper, err)
				}
				if r.RPCProtocol != o.helper.Protocol {
					return nil, fmt.Errorf("%w: helper RPC protocol %d does not match configured protocol %d", ErrHelper, r.RPCProtocol, o.helper.Protocol)
				}
				ready = r
				haveReady = true
				break
			}
		}
		if haveReady {
			break
		}
		// Between announcement and token prompt only non-protocol noise is
		// expected; keep scanning.
	}
	if !haveReady {
		if err := scanner.Err(); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%w: helper startup aborted: %w", ErrHelper, ctx.Err())
			}
			return nil, fmt.Errorf("%w: read helper startup output: %w", ErrHelper, err)
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: helper startup aborted: %w", ErrHelper, ctx.Err())
		}
		return nil, fmt.Errorf("%w: helper exited before reporting ready", ErrHelper)
	}
	stopWatch()

	clearPending()
	link := &sshLink{
		conn:      conn,
		shell:     shell,
		stdin:     stdin,
		scanner:   scanner,
		token:     token,
		addr:      net.JoinHostPort(ready.Host, strconv.Itoa(ready.Port)),
		helper:    ann.Build,
		protocol:  ann.RPCProtocol,
		caps:      append([]string(nil), ann.Capabilities...),
		servePID:  ready.PID,
		servePort: ready.Port,
		done:      make(chan struct{}),
	}
	linkOK = true
	go link.watch()
	return link, nil
}

// Open starts one operation over one direct-tcpip channel to the helper's
// loopback listener. The link must already be up (Ensure succeeded). Once the
// RPC HELLO has been sent the operation is never retried.
func (o *sshOpener) Open(ctx context.Context, spec OperationSpec) (AssetOperation, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	link := o.link
	o.mu.Unlock()
	if link == nil || link.closed.Load() {
		return nil, fmt.Errorf("%w: asset link is down", ErrHelper)
	}
	if !supports(link.caps, string(spec.Kind)) {
		return nil, fmt.Errorf("%w: helper does not advertise %q capability", ErrUnsupported, string(spec.Kind))
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, channelDialTimeout)
	raw, err := link.conn.Client.DialContext(dialCtx, "tcp", link.addr)
	cancelDial()
	if err != nil {
		if link.closed.Load() {
			return nil, fmt.Errorf("%w: asset link is down", ErrHelper)
		}
		return nil, fmt.Errorf("%w: open helper channel: %w", ErrHelper, err)
	}
	client, err := rpc.NewClient(raw, rpc.ClientConfig{
		Token:            link.token,
		Protocol:         o.helper.Protocol,
		Build:            o.helper.BuildInfo,
		HandshakeTimeout: rpcHandshakeTimeout,
		CancelGrace:      rpcCancelGrace,
	})
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: helper RPC handshake: %w", ErrHelper, err)
	}
	switch spec.Kind {
	case OpExec:
		return newExecOp(ctx, client, spec), nil
	case OpPTY:
		sess, err := client.OpenPTY(ctx, rpc.PTYRequest{
			Term: spec.Term,
			Cols: spec.Cols,
			Rows: spec.Rows,
			Env:  spec.Env,
		})
		if err != nil {
			_ = client.Close()
			return nil, normalizeRPCError(err)
		}
		return newPTYOp(ctx, sess), nil
	case OpStdio:
		sess, err := client.OpenStdio(ctx, rpc.StdioRequest{
			Command:    spec.Command,
			LoginShell: spec.LoginShell,
		})
		if err != nil {
			_ = client.Close()
			return nil, normalizeRPCError(err)
		}
		return newStdioOp(ctx, sess), nil
	case OpSFTP:
		sess, err := client.OpenSFTP(ctx)
		if err != nil {
			_ = client.Close()
			return nil, normalizeRPCError(err)
		}
		return newSFTPOp(ctx, sess), nil
	default:
		_ = client.Close()
		return nil, fmt.Errorf("%w: unknown operation kind %q", ErrUnsupported, spec.Kind)
	}
}

// OpenForward opens one helper RPC TCP operation. The helper dials the target
// from the asset and carries directional half-close as explicit RPC frames;
// KoKo's SSH channel EOF is not used as the TCP half-close signal because the
// real tunnel tears down the whole channel on EOF. No retry is attempted after
// the helper request starts.
func (o *sshOpener) OpenForward(ctx context.Context, host string, port int) (ForwardStream, error) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	link := o.link
	o.mu.Unlock()
	if link == nil || link.closed.Load() {
		return nil, fmt.Errorf("%w: asset link is down", ErrHelper)
	}
	dialCtx, cancel := context.WithTimeout(ctx, channelDialTimeout)
	defer cancel()
	raw, err := link.conn.Client.DialContext(dialCtx, "tcp", link.addr)
	if err != nil {
		if link.closed.Load() {
			return nil, fmt.Errorf("%w: asset link is down", ErrHelper)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrCancelled, ctxErr)
		}
		return nil, fmt.Errorf("%w: open helper channel for forwarding: %v", ErrHelper, err)
	}
	client, err := rpc.NewClient(raw, rpc.ClientConfig{
		Token:            link.token,
		Protocol:         o.helper.Protocol,
		Build:            o.helper.BuildInfo,
		HandshakeTimeout: rpcHandshakeTimeout,
		CancelGrace:      rpcCancelGrace,
	})
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: helper RPC handshake for forwarding: %v", ErrHelper, err)
	}
	session, err := client.OpenTCP(ctx, rpc.TCPRequest{Host: host, Port: port})
	if err != nil {
		_ = client.Close()
		return nil, normalizeRPCError(err)
	}
	return session, nil
}

// Probe performs one authenticated helper PING over a fresh direct-tcpip
// channel on the already established link. It never calls Ensure, creates a
// JumpServer token or changes link state. The helper reserves one PING slot
// outside its data-operation limit, so probing does not displace forwarding
// connections when the helper is otherwise full.
func (o *sshOpener) Probe(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return fmt.Errorf("%w: asset link is closed", ErrHelper)
	}
	link := o.link
	o.mu.Unlock()
	if link == nil || link.closed.Load() {
		return fmt.Errorf("%w: asset link is down", ErrHelper)
	}
	dialCtx, cancel := context.WithTimeout(ctx, channelDialTimeout)
	defer cancel()
	raw, err := link.conn.Client.DialContext(dialCtx, "tcp", link.addr)
	if err != nil {
		if link.closed.Load() {
			return fmt.Errorf("%w: asset link is down", ErrHelper)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: open helper channel for probe: %v", ErrHelper, err)
	}
	client, err := rpc.NewClient(raw, rpc.ClientConfig{
		Token:            link.token,
		Protocol:         o.helper.Protocol,
		Build:            o.helper.BuildInfo,
		HandshakeTimeout: rpcHandshakeTimeout,
		CancelGrace:      rpcCancelGrace,
	})
	if err != nil {
		_ = raw.Close()
		return fmt.Errorf("%w: helper RPC handshake for probe: %v", ErrHelper, err)
	}
	if err := client.Ping(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return normalizeRPCError(err)
	}
	return nil
}

// hasTokenPromptSuffix reports whether a line ends with the token prompt
// after a possible shell-prompt prefix. The prompt itself is only a few
// characters; a garbage line that happens to end with the marker is still
// only accepted after a verified announcement.
func hasTokenPromptSuffix(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	marker := []byte(helper.TokenPrompt)
	if len(trimmed) <= len(marker) {
		return false
	}
	return bytes.HasSuffix(trimmed, marker)
}

// extractJSONObjects returns every top-level JSON object embedded in line, in
// order. Braces inside JSON strings are ignored. It lets the startup scanner
// recover the announcement or ready object when a shell prompt or banner
// precedes it on the same wire line.
func extractJSONObjects(line []byte) [][]byte {
	var objects [][]byte
	depth := 0
	start := -1
	inString := false
	escaped := false
	for i, b := range line {
		if inString {
			switch {
			case escaped:
				escaped = false
			case b == '\\':
				escaped = true
			case b == '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					objects = append(objects, line[start:i+1])
					start = -1
				}
			}
		}
	}
	return objects
}

// helperLookupPath is prepended to the asset shell's PATH when the helper is
// addressed by a bare command name (the default "jms"). It makes the common
// user and system binary directories available even when the asset's
// non-interactive/login shell does not add them from its profile, while
// retaining the existing PATH as a fallback. The value contains only static
// shell expansions of HOME and PATH; it is not derived from user input.
const helperLookupPath = `"${HOME:+$HOME/.local/bin:}${HOME:+$HOME/bin:}/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin${PATH:+:$PATH}"`

// helperCommandLine builds a shell-safe command line that replaces the
// no-PTY login shell with the configured helper executable and arguments.
// Every word is single-quoted, so the CLI may pass fixed helper commands
// without shell injection concerns. A bare helper name is searched with
// helperLookupPath so the default helper lookup does not depend on the
// asset's shell profile PATH; an explicit path containing "/" is executed
// unchanged.
func helperCommandLine(cfg HelperConfig) (string, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return "", errors.New("helper command is empty")
	}
	parts := make([]string, 0, len(cfg.Args)+1)
	parts = append(parts, shellQuote(cfg.Command))
	for _, arg := range cfg.Args {
		parts = append(parts, shellQuote(arg))
	}
	command := "exec " + strings.Join(parts, " ")
	if strings.ContainsRune(cfg.Command, '/') {
		return command, nil
	}
	return "PATH=" + helperLookupPath + " " + command, nil
}

// shellQuote quotes one word for a POSIX shell using single quotes.
func shellQuote(word string) string {
	if word == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}
