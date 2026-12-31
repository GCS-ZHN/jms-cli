//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// localCommandRunner executes remote verification/merge commands through the
// local shell against the transport's root directory. It lets the transport
// seam tests exercise a tunnel-style transport without any SSH exec channel:
// the commands are real shell commands, and the shim PATH mirrors the
// in-process SSH test server's coreutils compatibility shims.
type localCommandRunner struct {
	dir     string
	binPath string
	testBin string

	mu       sync.Mutex
	commands []string
}

func (r *localCommandRunner) Execute(ctx context.Context, command string, timeout time.Duration) ([]byte, []byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	r.mu.Lock()
	r.commands = append(r.commands, command)
	r.mu.Unlock()
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, "/bin/sh", "-c", command)
	cmd.Dir = r.dir
	cmd.Env = []string{
		"PATH=" + r.binPath,
		"HOME=" + r.dir,
		"TMPDIR=" + r.dir,
		"LANG=C",
		"LC_ALL=C",
		"JMS_TRANSFER_TESTBIN=" + r.testBin,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), nil
		}
		return stdout.Bytes(), stderr.Bytes(), 0, err
	}
	return stdout.Bytes(), stderr.Bytes(), 0, nil
}

func (r *localCommandRunner) commandSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.commands...)
}

// pipeSFTPTransport is a RemoteTransport that has no *x/crypto/ssh client at
// all. Every NewSFTPClient call opens a fresh in-process SFTP session over
// net.Pipe and returns sftp.NewClientPipe over that stdio stream, mirroring how
// a tunnel adapter would wrap its tunnel stdio stream with
// sftp.NewClientPipe. Commands go through a local shell runner.
type pipeSFTPTransport struct {
	root   string
	runner *localCommandRunner

	mu          sync.Mutex
	closed      bool
	closers     []io.Closer
	clients     []*sftp.Client
	newClients  int
	closeCalls  int
	runnerCalls int
}

func newPipeSFTPTransport(t *testing.T, root, shimDir string) *pipeSFTPTransport {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	return &pipeSFTPTransport{
		root:   root,
		runner: &localCommandRunner{dir: root, binPath: shimDir, testBin: exe},
	}
}

// NewSFTPClient implements RemoteTransport using sftp.NewClientPipe over a
// fresh in-process stdio stream (not sftp.NewClient over an SSH client).
func (t *pipeSFTPTransport) NewSFTPClient(ctx context.Context) (*sftp.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return nil, errors.New("pipe transport: closed")
	}

	clientConn, serverConn := net.Pipe()
	server, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(t.root))
	if err != nil {
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, err
	}
	go func() {
		defer func() { _ = serverConn.Close() }()
		_ = server.Serve()
	}()
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, err
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = client.Close()
		_ = serverConn.Close()
		return nil, errors.New("pipe transport: closed")
	}
	t.clients = append(t.clients, client)
	t.closers = append(t.closers, clientConn, serverConn)
	t.newClients++
	t.mu.Unlock()
	return client, nil
}

// CommandRunner implements RemoteTransport.
func (t *pipeSFTPTransport) CommandRunner() CommandRunner {
	t.mu.Lock()
	t.runnerCalls++
	t.mu.Unlock()
	return t.runner
}

// Close implements RemoteTransport: it aborts the transport and closes every
// stream it opened, unblocking in-flight SFTP I/O.
func (t *pipeSFTPTransport) Close() error {
	t.mu.Lock()
	t.closeCalls++
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	closers := append([]io.Closer(nil), t.closers...)
	t.clients = nil
	t.closers = nil
	t.mu.Unlock()
	for _, c := range closers {
		_ = c.Close()
	}
	return nil
}

func (t *pipeSFTPTransport) stats() (newClients, closeCalls, runnerCalls int, closed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.newClients, t.closeCalls, t.runnerCalls, t.closed
}

// TestDirectUploadViaTransportSeamUsesPipeSFTP drives an upload through the
// tunnel-ready RemoteTransport seam: SFTP clients come from
// sftp.NewClientPipe over an in-process stdio stream, and verification/merge
// commands come from the transport's CommandRunner. The legacy Connector must
// not be called when TransportConnector is set.
func TestDirectUploadViaTransportSeamUsesPipeSFTP(t *testing.T) {
	root := t.TempDir()
	shimDir := writeCommandShims(t, "md5sum", "dd", "stat", "cat", "rm")
	tr := newPipeSFTPTransport(t, root, shimDir)

	content := testContent(5000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(root, "out", "big.bin")

	var legacyCalls atomic.Int32
	legacy := ConnectorFunc(func(context.Context, jumpserver.Session, jumpserver.Asset) (Connection, error) {
		legacyCalls.Add(1)
		return nil, errors.New("legacy Connector must not be called when TransportConnector is set")
	})
	dialed := 0
	var dialedAsset jumpserver.Asset
	connector := TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
		dialed++
		dialedAsset = asset
		if session != nil {
			t.Errorf("session = %v, want nil passed through unchanged", session)
		}
		return tr, nil
	})
	status := &statusRecorder{}
	opts := Options{
		Connector:          legacy,
		TransportConnector: connector,
		Workers:            2,
		ChunkThreshold:     1000,
		MinChunkSize:       1,
		SplitPolicy:        ChunkSplitFiles,
		Status:             status.add,
	}
	asset := jumpserver.Asset{ID: "asset-pipe", Name: "pipe-asset"}
	summary, err := Direct(context.Background(), nil, asset, uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("Direct upload via pipe transport: %v", err)
	}
	if summary.Direction != "upload" || summary.Files != 1 || summary.TotalBytes != int64(len(content)) || summary.Workers != 2 {
		t.Errorf("summary = %+v", summary)
	}
	if summary.Tasks < 2 {
		t.Errorf("tasks = %d, want multiple chunks via SPLIT_FILES", summary.Tasks)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("uploaded destination content mismatch via pipe transport")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(remote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("part file leaked: %s", remote+suffix)
		}
	}
	if dialed != 1 {
		t.Errorf("TransportConnector dials = %d, want 1", dialed)
	}
	if legacyCalls.Load() != 0 {
		t.Errorf("legacy Connector calls = %d, want 0 when TransportConnector is set", legacyCalls.Load())
	}
	if dialedAsset.ID != asset.ID || dialedAsset.Name != asset.Name {
		t.Errorf("dialed asset = %+v, want %+v", dialedAsset, asset)
	}
	status.requireMessage(t, "[OK] md5 match: "+remote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Upload complete: 5000 bytes (1 file(s), 2 workers).")

	// The merge and MD5 verification ran through the transport's own runner.
	commands := tr.runner.commandSnapshot()
	requireCommandWith(t, commands, "md5sum "+shellQuote(remote))
	requireCommandWith(t, commands, "cat ", " && stat -c %s ", " && echo __MERGE_OK__")

	newClients, closeCalls, runnerCalls, closed := tr.stats()
	if newClients < 2 {
		t.Errorf("sftp.NewClientPipe sessions = %d, want base listing plus worker sessions", newClients)
	}
	if runnerCalls != 1 {
		t.Errorf("CommandRunner calls = %d, want 1 (one runner per endpoint)", runnerCalls)
	}
	if closeCalls == 0 || !closed {
		t.Errorf("transport closeCalls=%d closed=%v, want closed after Direct returns", closeCalls, closed)
	}
}

// TestDirectDownloadViaTransportSeamUsesPipeSFTP covers the download direction
// through the same seam: the remote source SFTP factory and remote hasher both
// come from the transport.
func TestDirectDownloadViaTransportSeamUsesPipeSFTP(t *testing.T) {
	root := t.TempDir()
	shimDir := writeCommandShims(t, "md5sum", "dd", "stat", "cat", "rm")
	tr := newPipeSFTPTransport(t, root, shimDir)

	content := testContent(3000)
	remote := filepath.Join(root, "src.bin")
	writeTestFile(t, remote, content)
	local := filepath.Join(t.TempDir(), "nested", "out.bin")

	connector := TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
		return tr, nil
	})
	status := &statusRecorder{}
	opts := Options{
		TransportConnector: connector,
		Workers:            2,
		ChunkThreshold:     1000,
		MinChunkSize:       1,
		Status:             status.add,
	}
	summary, err := Direct(context.Background(), nil, jumpserver.Asset{ID: "asset-pipe", Name: "pipe-asset"},
		downloadSpec(remote, local), opts)
	if err != nil {
		t.Fatalf("Direct download via pipe transport: %v", err)
	}
	if summary.Direction != "download" || summary.Files != 1 || summary.TotalBytes != int64(len(content)) {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, local); !bytes.Equal(got, content) {
		t.Fatalf("downloaded local content mismatch via pipe transport")
	}
	status.requireMessage(t, "[OK] md5 match: "+local+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Download complete: 3000 bytes (1 file(s), 2 workers).")

	requireCommandWith(t, tr.runner.commandSnapshot(), "md5sum "+shellQuote(remote))
	newClients, closeCalls, _, closed := tr.stats()
	if newClients < 2 {
		t.Errorf("sftp.NewClientPipe sessions = %d, want base listing plus worker sessions", newClients)
	}
	if closeCalls == 0 || !closed {
		t.Errorf("transport closeCalls=%d closed=%v, want closed after Direct returns", closeCalls, closed)
	}
}

// TestRelayViaTransportSeamUsesPipeSFTP covers remote-to-remote relay through
// two independent tunnel-style transports, one per endpoint. Both SFTP clients
// and remote commands (source/destination MD5 and destination merge) go through
// the transport seam, and both transports are closed on return.
func TestRelayViaTransportSeamUsesPipeSFTP(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	shimDir := writeCommandShims(t, "md5sum", "dd", "stat", "cat", "rm")
	srcTr := newPipeSFTPTransport(t, srcRoot, shimDir)
	dstTr := newPipeSFTPTransport(t, dstRoot, shimDir)

	content := testContent(4000)
	srcPath := filepath.Join(srcRoot, "in.bin")
	dstPath := filepath.Join(dstRoot, "out", "in.bin")
	writeTestFile(t, srcPath, content)

	srcAsset := jumpserver.Asset{ID: "asset-src", Name: "src-asset"}
	dstAsset := jumpserver.Asset{ID: "asset-dst", Name: "dst-asset"}
	srcSession := &fakeSession{baseURL: "http://src.test"}
	dstSession := &fakeSession{baseURL: "http://dst.test"}

	var mu sync.Mutex
	var roles []string
	connector := TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case session == srcSession && asset.ID == srcAsset.ID:
			roles = append(roles, "src")
			return srcTr, nil
		case session == dstSession && asset.ID == dstAsset.ID:
			roles = append(roles, "dst")
			return dstTr, nil
		default:
			return nil, fmt.Errorf("unexpected relay endpoint session=%v asset=%+v", session, asset)
		}
	})
	status := &statusRecorder{}
	opts := Options{
		TransportConnector: connector,
		Workers:            2,
		ChunkThreshold:     1000,
		MinChunkSize:       1,
		SplitPolicy:        ChunkSplitFiles,
		Status:             status.add,
	}
	summary, err := Relay(context.Background(), srcSession, srcAsset, dstSession, dstAsset,
		RelaySpec{SrcPath: srcPath, DstPath: dstPath}, opts)
	if err != nil {
		t.Fatalf("Relay via pipe transports: %v", err)
	}
	if summary.Direction != "relay" || summary.Files != 1 || summary.TotalBytes != int64(len(content)) {
		t.Errorf("summary = %+v", summary)
	}
	if summary.Tasks < 2 {
		t.Errorf("tasks = %d, want multiple chunks via SPLIT_FILES", summary.Tasks)
	}
	if got := readTestFile(t, dstPath); !bytes.Equal(got, content) {
		t.Fatalf("relayed destination content mismatch via pipe transports")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dstPath + suffix); !os.IsNotExist(statErr) {
			t.Errorf("part file leaked: %s", dstPath+suffix)
		}
	}
	mu.Lock()
	gotRoles := append([]string(nil), roles...)
	mu.Unlock()
	if len(gotRoles) != 2 || gotRoles[0] != "src" || gotRoles[1] != "dst" {
		t.Errorf("dial roles = %v, want [src dst]", gotRoles)
	}
	status.requireMessage(t, "[OK] md5 match: "+dstPath+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Relay complete: 4000 bytes (1 file(s), 2 workers).")

	requireCommandWith(t, srcTr.runner.commandSnapshot(), "md5sum "+shellQuote(srcPath))
	dstCommands := dstTr.runner.commandSnapshot()
	requireCommandWith(t, dstCommands, "md5sum "+shellQuote(dstPath))
	requireCommandWith(t, dstCommands, "cat ", " && stat -c %s ", " && echo __MERGE_OK__")

	for role, tr := range map[string]*pipeSFTPTransport{"src": srcTr, "dst": dstTr} {
		newClients, closeCalls, runnerCalls, closed := tr.stats()
		if newClients < 2 {
			t.Errorf("%s: sftp.NewClientPipe sessions = %d, want base listing plus worker sessions", role, newClients)
		}
		if runnerCalls != 1 {
			t.Errorf("%s: CommandRunner calls = %d, want 1", role, runnerCalls)
		}
		if closeCalls == 0 || !closed {
			t.Errorf("%s: transport closeCalls=%d closed=%v, want closed after Relay returns", role, closeCalls, closed)
		}
	}
}

// TestTransportConnectorFailureClassification checks that TransportConnector
// dial errors and a nil transport are classified as ErrSSH with nil transports
// never dereferenced, and that context cancellation during dial surfaces both
// the context error and ErrSSH.
func TestTransportConnectorFailureClassification(t *testing.T) {
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, testContent(10))
	asset := jumpserver.Asset{ID: "asset-pipe", Name: "pipe-asset"}

	t.Run("nil transport", func(t *testing.T) {
		legacyCalled := false
		opts := Options{
			TransportConnector: TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
				return nil, nil
			}),
			Connector: ConnectorFunc(func(context.Context, jumpserver.Session, jumpserver.Asset) (Connection, error) {
				legacyCalled = true
				return nil, errors.New("legacy connector must not be called")
			}),
		}
		_, err := Direct(context.Background(), nil, asset, uploadSpec(src, "/remote/f.bin"), opts)
		if !errors.Is(err, ErrSSH) {
			t.Errorf("error = %v, want ErrSSH classification", err)
		}
		if legacyCalled {
			t.Error("legacy Connector called when TransportConnector was set")
		}
	})

	t.Run("dial error", func(t *testing.T) {
		dialErr := errors.New("tunnel dial failed")
		opts := Options{
			TransportConnector: TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
				return nil, dialErr
			}),
		}
		_, err := Direct(context.Background(), nil, asset, uploadSpec(src, "/remote/f.bin"), opts)
		if !errors.Is(err, ErrSSH) || !errors.Is(err, dialErr) {
			t.Errorf("error = %v, want ErrSSH and dial cause", err)
		}
	})

	t.Run("cancel during dial", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		opts := Options{
			TransportConnector: TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}),
		}
		_, err := Direct(ctx, nil, asset, uploadSpec(src, "/remote/f.bin"), opts)
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrSSH) {
			t.Errorf("error = %v, want context.DeadlineExceeded and ErrSSH", err)
		}
	})
}

// blockingTransport is a RemoteTransport whose NewSFTPClient waits until the
// context ends or the transport is closed. It proves Direct both propagates
// cancellation and closes the transport from the context watcher.
type blockingTransport struct {
	closed    chan struct{}
	closeOnce sync.Once
	entered   chan struct{}
	enterOnce sync.Once
}

func newBlockingTransport() *blockingTransport {
	return &blockingTransport{closed: make(chan struct{}), entered: make(chan struct{})}
}

func (t *blockingTransport) NewSFTPClient(ctx context.Context) (*sftp.Client, error) {
	t.enterOnce.Do(func() { close(t.entered) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closed:
		return nil, errors.New("blocking transport: closed")
	}
}

func (t *blockingTransport) CommandRunner() CommandRunner { return nil }

func (t *blockingTransport) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

// TestTransportSeamCancellationClosesTransport checks that context
// cancellation while opening an SFTP session on a tunnel transport aborts the
// transport and returns promptly with the context error.
func TestTransportSeamCancellationClosesTransport(t *testing.T) {
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, testContent(10))
	tr := newBlockingTransport()
	opts := Options{
		TransportConnector: TransportConnectorFunc(func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (RemoteTransport, error) {
			return tr, nil
		}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Direct(ctx, nil, jumpserver.Asset{ID: "asset-pipe", Name: "pipe-asset"},
		uploadSpec(src, "/remote/f.bin"), opts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("cancellation took %v despite the transport close watcher", elapsed)
	}
	select {
	case <-tr.entered:
	default:
		t.Error("transport.NewSFTPClient was never called")
	}
	select {
	case <-tr.closed:
	default:
		t.Error("transport was not closed by context cancellation")
	}
}

// TestTransportSFTPFactoryAbortClosesTransport checks the worker-facing factory
// built from a RemoteTransport: it opens SFTP clients through the transport and
// its Abort path closes the transport, after which NewOpener refuses work.
func TestTransportSFTPFactoryAbortClosesTransport(t *testing.T) {
	root := t.TempDir()
	shimDir := writeCommandShims(t, "md5sum")
	tr := newPipeSFTPTransport(t, root, shimDir)
	factory := newSFTPFactoryFromTransport(tr)

	opener, err := factory.NewOpener(context.Background())
	if err != nil {
		t.Fatalf("factory.NewOpener via pipe transport: %v", err)
	}
	factory.ReleaseOpener(opener)
	if _, _, _, closed := tr.stats(); closed {
		t.Fatal("transport closed before Abort")
	}
	factory.Abort()
	if _, _, _, closed := tr.stats(); !closed {
		t.Fatal("factory Abort did not close the transport")
	}
	if _, err := factory.NewOpener(context.Background()); !errors.Is(err, ErrSFTP) {
		t.Errorf("NewOpener after Abort error = %v, want ErrSFTP", err)
	}
	factory.Abort() // idempotent
}
