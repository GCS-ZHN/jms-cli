package transfer

// In-process real SSH + SFTP test server.
//
// The server speaks the real SSH protocol (x/crypto/ssh) and the real SFTP
// protocol (github.com/pkg/sftp server) against a real temporary directory.
// Remote shell commands (md5sum, dd, stat, cat, rm) run through a real
// /bin/sh against real files. For speed, shims execute the host's compatible
// GNU tools when present (md5sum, cat, rm everywhere; dd and stat on Linux).
// When the host lacks a compatible tool (for example BSD dd/stat on macOS),
// the test binary doubles as a small helper implementing the GNU coreutils
// subset the verification/merge commands use. This keeps the suite portable
// to hosts without GNU coreutils without spawning a race-instrumented test
// binary for every common command.
//
// Faults for retry tests are injected through the engine's test-only
// corruption hook after real SFTP writes; SFTP itself is never faked.

import (
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

func TestMain(m *testing.M) {
	if name := os.Getenv("JMS_TRANSFER_HELPER"); name != "" {
		os.Exit(runTestHelper(name, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// requirePOSIXShellServer skips tests whose in-process remote shell executes
// commands through /bin/sh. The transfer engine and local-file tests remain
// cross-platform; only the shell-backed fake server is Unix-only.
func requirePOSIXShellServer(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test server runs remote commands through /bin/sh, which Windows does not provide")
	}
}

// ──── test helper commands (GNU coreutils subset) ─────────────────

func runTestHelper(name string, args []string) int {
	switch name {
	case "md5sum":
		return helperMD5Sum(args)
	case "dd":
		return helperDD(args)
	case "stat":
		return helperStat(args)
	case "cat":
		return helperCat(args)
	case "rm":
		return helperRm(args)
	default:
		fmt.Fprintf(os.Stderr, "test helper: unknown command %q\n", name)
		return 2
	}
}

func helperMD5Sum(args []string) int {
	hashFile := func(path string, r io.Reader) int {
		h := md5.New()
		if _, err := io.Copy(h, r); err != nil {
			fmt.Fprintf(os.Stderr, "md5sum: %s: %v\n", path, err)
			return 1
		}
		fmt.Printf("%x  %s\n", h.Sum(nil), path)
		return 0
	}
	if len(args) == 0 {
		return hashFile("-", os.Stdin)
	}
	for _, path := range args {
		if path == "-" {
			if code := hashFile("-", os.Stdin); code != 0 {
				return code
			}
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "md5sum: %s: %v\n", path, err)
			return 1
		}
		code := hashFile(path, f)
		_ = f.Close()
		if code != 0 {
			return code
		}
	}
	return 0
}

func helperDD(args []string) int {
	var (
		ifPath string
		skip   int64
		count  int64 = -1
	)
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "if="):
			ifPath = a[len("if="):]
		case strings.HasPrefix(a, "skip="):
			v, err := strconv.ParseInt(a[len("skip="):], 10, 64)
			if err != nil {
				fmt.Fprintf(os.Stderr, "dd: bad skip: %v\n", err)
				return 1
			}
			skip = v
		case strings.HasPrefix(a, "count="):
			v, err := strconv.ParseInt(a[len("count="):], 10, 64)
			if err != nil {
				fmt.Fprintf(os.Stderr, "dd: bad count: %v\n", err)
				return 1
			}
			count = v
		case a == "status=none", strings.HasPrefix(a, "bs="), strings.HasPrefix(a, "iflag="):
			// accepted for GNU dd compatibility
		default:
			fmt.Fprintf(os.Stderr, "dd: unknown operand %s\n", a)
			return 1
		}
	}
	if ifPath == "" {
		fmt.Fprintln(os.Stderr, "dd: missing if=")
		return 1
	}
	f, err := os.Open(ifPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dd: %v\n", err)
		return 1
	}
	defer func() { _ = f.Close() }()
	if skip > 0 {
		if _, err := f.Seek(skip, io.SeekStart); err != nil {
			fmt.Fprintf(os.Stderr, "dd: seek: %v\n", err)
			return 1
		}
	}
	var r io.Reader = f
	if count >= 0 {
		r = io.LimitReader(f, count)
	}
	if _, err := io.Copy(os.Stdout, r); err != nil {
		fmt.Fprintf(os.Stderr, "dd: %v\n", err)
		return 1
	}
	return 0
}

func helperStat(args []string) int {
	format := ""
	var path string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" && i+1 < len(args) {
			format = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "-c") && len(a) > 2 {
			format = a[2:]
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		path = a
	}
	if format != "%s" || path == "" {
		fmt.Fprintf(os.Stderr, "stat: only `-c %%s <path>` is supported (got %q %q)\n", format, path)
		return 1
	}
	info, err := os.Stat(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stat: %v\n", err)
		return 1
	}
	fmt.Printf("%d\n", info.Size())
	return 0
}

func helperCat(args []string) int {
	if len(args) == 0 {
		_, err := io.Copy(os.Stdout, os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cat: %v\n", err)
			return 1
		}
		return 0
	}
	for _, path := range args {
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cat: %s: %v\n", path, err)
			return 1
		}
		_, copyErr := io.Copy(os.Stdout, f)
		_ = f.Close()
		if copyErr != nil {
			fmt.Fprintf(os.Stderr, "cat: %s: %v\n", path, copyErr)
			return 1
		}
	}
	return 0
}

func helperRm(args []string) int {
	force := false
	paths := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			if strings.Contains(a, "f") {
				force = true
			}
			continue
		}
		paths = append(paths, a)
	}
	code := 0
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			if force && errors.Is(err, os.ErrNotExist) {
				continue
			}
			fmt.Fprintf(os.Stderr, "rm: %s: %v\n", p, err)
			code = 1
		}
	}
	return code
}

// ──── SSH + SFTP test server ─────────────────────────────────────

// serverOptions configures newTestSSHServer.
type serverOptions struct {
	addr        string
	skipOnBind  bool
	stallSFTP   bool
	execDir     string // overrides the default (root)
	sftpWorkDir string // overrides the default (root)
}

type serverOption func(*serverOptions)

func withAddr(addr string, skipOnBind bool) serverOption {
	return func(o *serverOptions) {
		o.addr = addr
		o.skipOnBind = skipOnBind
	}
}

func withStallSFTP() serverOption {
	return func(o *serverOptions) { o.stallSFTP = true }
}

func withExecDir(dir string) serverOption {
	return func(o *serverOptions) { o.execDir = dir }
}

func withSFTPWorkDir(dir string) serverOption {
	return func(o *serverOptions) { o.sftpWorkDir = dir }
}

type testSSHServer struct {
	t           *testing.T
	ln          net.Listener
	root        string
	execDir     string
	sftpWorkDir string
	shimDir     string
	testBin     string
	stallSFTP   bool

	mu            sync.Mutex
	closed        bool
	conns         map[net.Conn]struct{}
	connections   int
	sftpSessions  int
	execSessions  int
	commands      []string
	authUsers     []string
	authPasswords []string
	execPath      string
	wg            sync.WaitGroup
}

func newTestSSHServer(t *testing.T, opts ...serverOption) *testSSHServer {
	t.Helper()
	o := serverOptions{addr: "127.0.0.1:0"}
	for _, fn := range opts {
		fn(&o)
	}
	root := t.TempDir()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("test server: resolve test binary: %v", err)
	}
	s := &testSSHServer{
		t:           t,
		root:        root,
		execDir:     root,
		sftpWorkDir: root,
		testBin:     testBin,
		stallSFTP:   o.stallSFTP,
		conns:       make(map[net.Conn]struct{}),
	}
	if o.execDir != "" {
		s.execDir = o.execDir
	}
	if o.sftpWorkDir != "" {
		s.sftpWorkDir = o.sftpWorkDir
	}
	s.shimDir = s.binDir(t, "md5sum", "dd", "stat", "cat", "rm")
	s.execPath = s.shimDir

	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		if o.skipOnBind {
			t.Skipf("test server: cannot bind %s: %v", o.addr, err)
		}
		t.Fatalf("test server: listen %s: %v", o.addr, err)
	}
	s.ln = ln
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *testSSHServer) addr() string { return s.ln.Addr().String() }

// binDir creates a directory of shell shims named after the given helper
// commands. PATH can be pointed at a restricted directory to simulate a
// missing remote command.
func (s *testSSHServer) binDir(t *testing.T, names ...string) string {
	t.Helper()
	return writeCommandShims(t, names...)
}

// writeCommandShims creates a directory of shell shims named after the given
// helper commands (host GNU tools when available, otherwise this test binary
// acting as the JMS_TRANSFER_HELPER). It is shared by the SSH test server and
// the local shell runner used to exercise transport seams.
func writeCommandShims(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		var script string
		if target := hostTool(name); target != "" {
			script = "#!/bin/sh\nexec \"" + target + "\" \"$@\"\n"
		} else {
			script = "#!/bin/sh\nJMS_TRANSFER_HELPER=" + name + " exec \"$JMS_TRANSFER_TESTBIN\" \"$@\"\n"
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatalf("write shim %s: %v", name, err)
		}
	}
	return dir
}

// hostToolCache maps a command name to a usable absolute host executable path,
// or "" when the test helper must emulate it.
var hostToolCache sync.Map

// hostTool reports an absolute host executable that implements the GNU
// behavior the verification/merge commands rely on, or "" to use the helper.
func hostTool(name string) string {
	if v, ok := hostToolCache.Load(name); ok {
		return v.(string)
	}
	target := ""
	if p, err := exec.LookPath(name); err == nil {
		switch name {
		case "dd":
			// BSD dd (macOS) rejects GNU iflag=skip_bytes,count_bytes.
			cmd := exec.Command(p, "if=/dev/null", "bs=1M", "iflag=skip_bytes,count_bytes", "skip=0", "count=0", "status=none")
			cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
			if cmd.Run() == nil {
				target = p
			}
		case "stat":
			// BSD stat (macOS) rejects -c %s.
			cmd := exec.Command(p, "-c", "%s", "/dev/null")
			cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
			if cmd.Run() == nil {
				target = p
			}
		default:
			// md5sum, cat and rm behave compatibly on Linux and macOS.
			target = p
		}
	}
	hostToolCache.Store(name, target)
	return target
}

func (s *testSSHServer) setExecPath(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execPath = path
}

func (s *testSSHServer) getExecPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execPath
}

type serverStats struct {
	Connections  int
	SFTPSessions int
	ExecSessions int
	Commands     []string
	AuthUsers    []string
}

func (s *testSSHServer) stats() serverStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return serverStats{
		Connections:  s.connections,
		SFTPSessions: s.sftpSessions,
		ExecSessions: s.execSessions,
		Commands:     append([]string(nil), s.commands...),
		AuthUsers:    append([]string(nil), s.authUsers...),
	}
}

// openConns reports how many SSH connections the server still considers open.
func (s *testSSHServer) openConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func (s *testSSHServer) hostKey() xssh.Signer {
	s.t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("test server: generate host key: %v", err)
	}
	signer, err := xssh.NewSignerFromKey(priv)
	if err != nil {
		s.t.Fatalf("test server: signer: %v", err)
	}
	return signer
}

func (s *testSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = nc.Close()
			return
		}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(nc)
		}()
	}
}

func (s *testSSHServer) handleConn(nc net.Conn) {
	defer func() { _ = nc.Close() }()
	cfg := &xssh.ServerConfig{
		PasswordCallback: func(c xssh.ConnMetadata, pass []byte) (*xssh.Permissions, error) {
			s.mu.Lock()
			s.authUsers = append(s.authUsers, c.User())
			s.authPasswords = append(s.authPasswords, string(pass))
			s.mu.Unlock()
			// Mirror KoKo token auth: username JMS-{id} and a shared test secret.
			if !strings.HasPrefix(c.User(), "JMS-") || string(pass) != "secret" {
				return nil, errors.New("invalid credentials")
			}
			return &xssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(s.hostKey())

	sconn, chans, reqs, err := xssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sconn.Close() }()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.conns[nc] = struct{}{}
	s.connections++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, nc)
		s.mu.Unlock()
	}()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for req := range reqs {
			ok := req.Type == "keepalive@openssh.com"
			if req.WantReply {
				_ = req.Reply(ok, nil)
			}
		}
	}()

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(xssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleSession(ch, chReqs)
		}()
	}
}

func (s *testSSHServer) handleSession(ch xssh.Channel, reqs <-chan *xssh.Request) {
	var closeOnce sync.Once
	closeCh := func() { closeOnce.Do(func() { _ = ch.Close() }) }
	defer closeCh()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for req := range reqs {
		switch req.Type {
		case "subsystem":
			var payload struct{ Name string }
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			if payload.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			s.mu.Lock()
			s.sftpSessions++
			s.mu.Unlock()
			if s.stallSFTP {
				// Never answer the SFTP version handshake; used to test that
				// cancellation closes the connection instead of hanging.
				for range reqs {
				}
				return
			}
			server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.sftpWorkDir))
			if err != nil {
				return
			}
			_ = server.Serve()
			return
		case "exec":
			var payload struct{ Command string }
			if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			s.mu.Lock()
			s.execSessions++
			s.commands = append(s.commands, payload.Command)
			s.mu.Unlock()
			s.wg.Add(1)
			go func(cmdStr string) {
				defer s.wg.Done()
				s.runExec(ctx, ch, cmdStr, closeCh)
			}(payload.Command)
			// Keep reading requests until the client closes the channel; the
			// deferred cancel then stops a still-running command.
		case "env":
			_ = req.Reply(false, nil)
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *testSSHServer) runExec(ctx context.Context, ch xssh.Channel, command string, closeCh func()) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = s.execDir
	cmd.Env = []string{
		"PATH=" + s.getExecPath(),
		"HOME=" + s.root,
		"TMPDIR=" + s.root,
		"LANG=C",
		"LC_ALL=C",
		"JMS_TRANSFER_TESTBIN=" + s.testBin,
	}
	cmd.Stdin = nil
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			if code < 0 {
				code = 1
			}
		} else {
			code = 1
			fmt.Fprintf(ch.Stderr(), "test server exec: %v\n", err)
		}
	}
	_, _ = ch.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = ch.CloseWrite()
	closeCh()
}

// Close stops the listener, closes all connections and waits for handlers and
// command goroutines to finish. It is idempotent.
func (s *testSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

// ──── client helpers ─────────────────────────────────────────────

type testConnection struct {
	client *xssh.Client
	once   sync.Once
	err    error
}

func (c *testConnection) Client() *xssh.Client { return c.client }

func (c *testConnection) Close() error {
	c.once.Do(func() { c.err = c.client.Close() })
	return c.err
}

func dialTestClient(ctx context.Context, addr string) (*xssh.Client, error) {
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	cfg := &xssh.ClientConfig{
		User:            "JMS-test",
		Auth:            []xssh.AuthMethod{xssh.Password("secret")},
		HostKeyCallback: xssh.InsecureIgnoreHostKey(),
	}
	c, chans, reqs, err := xssh.NewClientConn(nc, addr, cfg)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	return xssh.NewClient(c, chans, reqs), nil
}

type testServerConnector struct {
	srv   *testSSHServer
	dials int64 // accessed atomically in hook tests; tests read after Direct returns
	mu    sync.Mutex
	delay time.Duration
}

func (c *testServerConnector) Dial(ctx context.Context, _ jumpserver.Session, _ jumpserver.Asset) (Connection, error) {
	c.mu.Lock()
	c.dials++
	delay := c.delay
	c.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	client, err := dialTestClient(ctx, c.srv.addr())
	if err != nil {
		return nil, err
	}
	return &testConnection{client: client}, nil
}

func (c *testServerConnector) dialCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int(c.dials)
}

// transferEnv bundles an in-process server and an injecting connector.
type transferEnv struct {
	srv  *testSSHServer
	conn *testServerConnector
	root string
}

func newTransferEnv(t *testing.T, opts ...serverOption) *transferEnv {
	t.Helper()
	srv := newTestSSHServer(t, opts...)
	return &transferEnv{srv: srv, conn: &testServerConnector{srv: srv}, root: srv.root}
}

func (e *transferEnv) opts() Options {
	return Options{Connector: e.conn}
}

// ──── fake JumpServer session for the production connector test ──

type fakeTokenCall struct {
	AssetID       string
	AssetName     string
	Protocol      string
	ConnectMethod string
}

type fakeSession struct {
	mu      sync.Mutex
	baseURL string
	calls   []fakeTokenCall
	nextID  int
}

func (s *fakeSession) BaseURL() string { return s.baseURL }

func (s *fakeSession) SessionID() string { return "test-session-id" }

func (s *fakeSession) ListAssets(context.Context, string, int) ([]jumpserver.Asset, error) {
	return nil, nil
}

func (s *fakeSession) ResolveAsset(_ context.Context, name, _, _ string) (jumpserver.Asset, error) {
	return jumpserver.Asset{Name: name}, nil
}

func (s *fakeSession) CreateConnectionToken(_ context.Context, asset jumpserver.Asset, protocol, connectMethod string) (jumpserver.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.calls = append(s.calls, fakeTokenCall{
		AssetID: asset.ID, AssetName: asset.Name,
		Protocol: protocol, ConnectMethod: connectMethod,
	})
	return jumpserver.Token{ID: fmt.Sprintf("tok%d", s.nextID), Value: "secret"}, nil
}

func (s *fakeSession) tokenCalls() []fakeTokenCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeTokenCall(nil), s.calls...)
}
