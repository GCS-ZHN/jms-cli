package bridge

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

// sessionResult controls how the in-process test SSH server finishes an exec
// channel after its handler returns.
type sessionResult struct {
	// exitStatus is sent as an SSH "exit-status" request unless omitStatus or
	// signal is set.
	exitStatus int
	// omitStatus closes the channel without sending exit-status or exit-signal,
	// as a server that drops a session mid-command would.
	omitStatus bool
	// signal, when non-empty (for example "TERM"), sends an SSH "exit-signal"
	// request instead of "exit-status".
	signal string
	// dropConn closes the whole SSH connection instead of finishing the channel
	// cleanly, simulating a lost transport.
	dropConn bool
	// keepOpen leaves the channel open after the handler returns. Tests that
	// set it are responsible for closing the channel or connection.
	keepOpen bool
}

// execContext gives a test handler access to the accepted session channel.
type execContext struct {
	server  *testSSHServer
	conn    *xssh.ServerConn
	channel xssh.Channel
	command string
}

// execHandler implements one remote command. The handler reads the client's
// stdin from ec.channel, writes remote stdout to ec.channel and remote stderr
// to ec.channel.Stderr(). The server sends the returned exit status/signal and
// closes the channel afterwards.
type execHandler func(ec *execContext) sessionResult

// testSSHServer is a real in-process x/crypto/ssh server on a loopback TCP
// listener. It accepts password authentication, accepts session channels,
// answers "exec" requests by running an execHandler, and nothing else. The
// test side only ever talks to it through a real *xssh.Client and real TCP
// sockets, channels and byte streams.
type testSSHServer struct {
	t       *testing.T
	ln      net.Listener
	signer  xssh.Signer
	handler execHandler

	// rejectExec makes the server refuse every exec request. It is set before
	// the accept loop starts and never mutated afterwards.
	rejectExec bool

	closeOnce sync.Once
	wg        sync.WaitGroup

	mu             sync.Mutex
	conns          map[*xssh.ServerConn]struct{}
	commands       []string
	requests       []string
	activeHandlers int
}

// newTestSSHServer starts a test server that runs handler for each accepted
// exec request. The server is closed automatically when the test finishes.
func newTestSSHServer(t *testing.T, handler execHandler) *testSSHServer {
	t.Helper()
	return startTestSSHServer(t, handler, false)
}

// newRejectingTestSSHServer starts a test server that refuses every exec
// request (the request reaches the server, but the server replies failure).
func newRejectingTestSSHServer(t *testing.T) *testSSHServer {
	t.Helper()
	return startTestSSHServer(t, nil, true)
}

func startTestSSHServer(t *testing.T, handler execHandler, rejectExec bool) *testSSHServer {
	t.Helper()

	signer := newTestSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for test SSH server: %v", err)
	}

	s := &testSSHServer{
		t:          t,
		ln:         ln,
		signer:     signer,
		handler:    handler,
		rejectExec: rejectExec,
		conns:      make(map[*xssh.ServerConn]struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.acceptLoop()
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *testSSHServer) addr() string {
	return s.ln.Addr().String()
}

// receivedCommands returns the remote command strings the server has accepted
// (or refused, when rejectExec is set), in arrival order.
func (s *testSSHServer) receivedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// receivedRequests returns every session channel request type seen so far, in
// arrival order (for example "exec", or "pty-req" if the client sent one).
func (s *testSSHServer) receivedRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// waitIdle waits until no session handler goroutine is running.
func (s *testSSHServer) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		active := s.activeHandlers
		s.mu.Unlock()
		if active == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("test SSH server still has %d active session handler(s)", active)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Close closes the listener and every live connection, then waits for all
// server goroutines. It is idempotent.
func (s *testSSHServer) Close() {
	s.closeOnce.Do(func() {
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

func (s *testSSHServer) acceptLoop() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(nc)
		}()
	}
}

func (s *testSSHServer) serveConn(nc net.Conn) {
	config := &xssh.ServerConfig{
		PasswordCallback: func(xssh.ConnMetadata, []byte) (*xssh.Permissions, error) {
			return nil, nil
		},
	}
	config.AddHostKey(s.signer)

	conn, chans, reqs, err := xssh.NewServerConn(nc, config)
	if err != nil {
		_ = nc.Close()
		return
	}

	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()

	var connWG sync.WaitGroup
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		// Closing the connection unblocks any handler still reading or
		// writing a channel, so waiting for connWG below cannot hang on a
		// client that vanished.
		_ = conn.Close()
		connWG.Wait()
	}()

	// Global requests are not needed by the bridge; reject them like OpenSSH
	// rejects unknown global requests. Keep draining until the connection
	// closes.
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(xssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}

		s.mu.Lock()
		s.activeHandlers++
		s.mu.Unlock()

		connWG.Add(1)
		go func(ch xssh.Channel, chReqs <-chan *xssh.Request) {
			defer connWG.Done()
			defer func() {
				s.mu.Lock()
				s.activeHandlers--
				s.mu.Unlock()
			}()
			s.serveSession(conn, ch, chReqs)
		}(ch, chReqs)
	}
}

// serveSession waits for the exec request on an accepted session channel,
// runs the test handler, then reports the configured exit status/signal and
// closes the channel (unless the result asks otherwise).
func (s *testSSHServer) serveSession(conn *xssh.ServerConn, ch xssh.Channel, reqs <-chan *xssh.Request) {
	command, ok := s.acceptExec(ch, reqs)
	if !ok {
		_ = ch.Close()
		return
	}

	s.mu.Lock()
	s.commands = append(s.commands, command)
	s.mu.Unlock()

	res := sessionResult{}
	if s.handler != nil {
		res = s.handler(&execContext{
			server:  s,
			conn:    conn,
			channel: ch,
			command: command,
		})
	}

	if res.dropConn {
		_ = conn.Close()
		return
	}

	switch {
	case res.signal != "":
		sig := struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{
			Signal: res.signal,
			Error:  "terminated by test server",
			Lang:   "en",
		}
		_, _ = ch.SendRequest("exit-signal", false, xssh.Marshal(&sig))
	case !res.omitStatus:
		status := struct{ Status uint32 }{Status: uint32(res.exitStatus)}
		_, _ = ch.SendRequest("exit-status", false, xssh.Marshal(&status))
	}

	if !res.keepOpen {
		_ = ch.Close()
	}
}

// acceptExec reads session requests until the exec request, rejecting anything
// else (such as a pty-req). It returns the command string once the server has
// accepted the exec request, or false if the channel ended or exec was refused.
func (s *testSSHServer) acceptExec(ch xssh.Channel, reqs <-chan *xssh.Request) (string, bool) {
	for req := range reqs {
		s.mu.Lock()
		s.requests = append(s.requests, req.Type)
		s.mu.Unlock()

		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}

		var payload struct{ Command string }
		if err := xssh.Unmarshal(req.Payload, &payload); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return "", false
		}

		if s.rejectExec {
			// Record before replying: the client returns on the rejection and
			// tests may inspect the received command immediately afterwards.
			s.mu.Lock()
			s.commands = append(s.commands, payload.Command)
			s.mu.Unlock()
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return "", false
		}

		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		return payload.Command, true
	}
	return "", false
}

// newTestSigner generates an ephemeral ed25519 host key for a test server.
func newTestSigner(t *testing.T) xssh.Signer {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate test host key: %v", err)
	}
	signer, err := xssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("build test host key signer: %v", err)
	}
	return signer
}

// dialTestClientAddr connects a real x/crypto/ssh client to addr over loopback
// TCP, authenticating with a password the test servers accept. The client is
// closed when the test finishes.
func dialTestClientAddr(t *testing.T, addr string) *xssh.Client {
	t.Helper()
	config := &xssh.ClientConfig{
		User: "bridge-test",
		Auth: []xssh.AuthMethod{xssh.Password("bridge-test-password")},
		HostKeyCallback: func(string, net.Addr, xssh.PublicKey) error {
			return nil
		},
		Timeout: 5 * time.Second,
	}
	client, err := xssh.Dial("tcp", addr, config)
	if err != nil {
		t.Fatalf("dial test SSH server at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// stallChannelServer completes the SSH handshake and authentication but never
// confirms channel-open requests, so a client's NewSession blocks indefinitely.
// It exercises cancellation during the session-open phase.
type stallChannelServer struct {
	ln        net.Listener
	signer    xssh.Signer
	ready     chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newStallChannelServer(t *testing.T) *stallChannelServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for stall SSH server: %v", err)
	}
	s := &stallChannelServer{
		ln:     ln,
		signer: newTestSigner(t),
		ready:  make(chan struct{}),
		done:   make(chan struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		config := &xssh.ServerConfig{
			PasswordCallback: func(xssh.ConnMetadata, []byte) (*xssh.Permissions, error) {
				return nil, nil
			},
		}
		config.AddHostKey(s.signer)
		conn, chans, reqs, err := xssh.NewServerConn(nc, config)
		if err != nil {
			_ = nc.Close()
			return
		}
		// Deliberately never accept from chans and never service reqs: incoming
		// channel-open requests are buffered by the mux but never confirmed.
		_ = chans
		_ = reqs
		close(s.ready)
		<-s.done
		_ = conn.Close()
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *stallChannelServer) addr() string {
	return s.ln.Addr().String()
}

func (s *stallChannelServer) Close() {
	s.closeOnce.Do(func() {
		_ = s.ln.Close()
		close(s.done)
		s.wg.Wait()
	})
}

// writeAllTo writes every byte of p to w, retrying after short writes. Test
// handlers use it for server->client channel writes.
func writeAllTo(w interface{ Write([]byte) (int, error) }, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 {
			return fmt.Errorf("write made no progress")
		}
		p = p[n:]
	}
	return nil
}
