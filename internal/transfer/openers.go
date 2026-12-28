package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"
)

// OpenMode selects how an Opener opens a file.
type OpenMode int

const (
	// OpenRead opens an existing file for reading ("rb").
	OpenRead OpenMode = iota
	// OpenCreate creates or truncates a file for writing ("wb").
	OpenCreate
	// OpenReadWrite opens an existing file for reading and writing ("r+b");
	// used for chunked SEEK writes into a preallocated destination.
	OpenReadWrite
)

// File is the read/write/seek/close surface the engine needs from a local or
// SFTP file. Errors returned by implementations are classified as
// LocalIOError or SFTPError; io.EOF is passed through unchanged.
type File interface {
	io.Reader
	io.Writer
	io.Seeker
	io.Closer
}

// Opener opens files for one worker attempt. An Opener is used by a single
// goroutine; implementations are local filesystem or one SFTP client channel.
type Opener interface {
	// OpenFile opens path in the requested mode.
	OpenFile(path string, mode OpenMode) (File, error)
	// PreAllocate makes path exist with exactly size bytes without truncating a
	// file that already has that size (idempotent for chunk retries).
	PreAllocate(path string, size int64) error
	// MkdirAll ensures the parent directory of path exists.
	MkdirAll(path string) error
	// Close releases the opener's resources (for SFTP: its client channel).
	Close() error
}

// OpenerFactory creates openers for worker attempts and release them
// afterwards. A fresh opener per write attempt mirrors Python's
// OpenerFactory.create(): an inline retry or an out-of-band spot check really
// opens a fresh SFTP channel.
type OpenerFactory interface {
	// NewOpener creates a new opener. ctx may be used for cancellation checks;
	// in-flight SFTP I/O is interrupted by Abort when the factory implements
	// Aborter.
	NewOpener(ctx context.Context) (Opener, error)
	// ReleaseOpener closes an opener previously returned by NewOpener.
	ReleaseOpener(opener Opener)
}

// Aborter is optionally implemented by an OpenerFactory that can interrupt
// in-flight I/O when a transfer context ends or a worker fails. Execute calls
// Abort at most once after cancellation or failure; Abort must be safe to
// call concurrently with NewOpener/ReleaseOpener and must be idempotent.
type Aborter interface {
	Abort()
}

// LocalFactory creates openers over the local filesystem.
type LocalFactory struct{}

// NewOpener implements OpenerFactory.
func (LocalFactory) NewOpener(ctx context.Context) (Opener, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", err, ErrLocalIO)
	}
	return &localOpener{}, nil
}

// ReleaseOpener implements OpenerFactory. Local openers hold no resources.
func (LocalFactory) ReleaseOpener(opener Opener) {
	if opener != nil {
		_ = opener.Close()
	}
}

// SFTPFactory creates independent SFTP clients (one subsystem channel or
// tunnel stream each) for one remote endpoint. It implements OpenerFactory
// and Aborter. NewSFTPFactory builds one over a single shared SSH connection;
// Direct and Relay build one from a RemoteTransport (see
// newSFTPFactoryFromTransport), so a tunnel adapter supplies the SFTP clients.
type SFTPFactory struct {
	client *xssh.Client
	open   func(ctx context.Context) (*sftp.Client, error)
	abort  func()

	mu      sync.Mutex
	aborted bool
}

// NewSFTPFactory returns a factory whose SFTP clients ride client. On Abort
// it closes client directly; production wiring uses newSFTPFactory with the
// owning connection's Close so keepalive goroutines stop as well.
func NewSFTPFactory(client *xssh.Client) *SFTPFactory {
	return &SFTPFactory{client: client}
}

func newSFTPFactory(client *xssh.Client, abort func()) *SFTPFactory {
	return &SFTPFactory{client: client, abort: abort}
}

// newSFTPFactoryFromTransport returns a factory whose SFTP clients come from
// transport. Abort closes the transport, unblocking in-flight SFTP I/O on all
// workers; production wiring passes the same transport whose Close Direct and
// Relay also call on cleanup.
func newSFTPFactoryFromTransport(transport RemoteTransport) *SFTPFactory {
	return &SFTPFactory{
		open:  transport.NewSFTPClient,
		abort: func() { _ = transport.Close() },
	}
}

// NewOpener opens a new SFTP client: a subsystem channel on the shared SSH
// connection for NewSFTPFactory, or one session from the RemoteTransport the
// factory was built from.
func (f *SFTPFactory) NewOpener(ctx context.Context) (Opener, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", err, ErrSFTP)
	}
	f.mu.Lock()
	aborted := f.aborted
	f.mu.Unlock()
	if aborted {
		return nil, fmt.Errorf("%w: SFTP connection was aborted", ErrSFTP)
	}
	var (
		client *sftp.Client
		err    error
	)
	if f.open != nil {
		client, err = f.open(ctx)
	} else {
		if f.client == nil {
			return nil, fmt.Errorf("%w: nil SSH client", ErrSFTP)
		}
		client, err = sftp.NewClient(f.client)
	}
	if err != nil {
		return nil, wrapSFTPError("open subsystem", "", err)
	}
	return &sftpOpener{client: client}, nil
}

// ReleaseOpener closes the opener's SFTP client channel.
func (f *SFTPFactory) ReleaseOpener(opener Opener) {
	if opener != nil {
		_ = opener.Close()
	}
}

// Abort closes the shared SSH connection so blocked SFTP operations on all
// workers unblock. It is idempotent and safe for concurrent use.
func (f *SFTPFactory) Abort() {
	f.mu.Lock()
	if f.aborted {
		f.mu.Unlock()
		return
	}
	f.aborted = true
	abort := f.abort
	f.mu.Unlock()
	if abort != nil {
		abort()
		return
	}
	if f.client != nil {
		_ = f.client.Close()
	}
}

// ──── local opener ────────────────────────────────────────────────

type localOpener struct{}

func (o *localOpener) OpenFile(path string, mode OpenMode) (File, error) {
	var (
		f   *os.File
		err error
	)
	switch mode {
	case OpenRead:
		f, err = os.Open(path)
	case OpenCreate:
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	case OpenReadWrite:
		f, err = os.OpenFile(path, os.O_RDWR, 0)
	default:
		return nil, fmt.Errorf("%w: unknown open mode %d", ErrInvalidOption, mode)
	}
	if err != nil {
		return nil, wrapLocalError("open", path, err)
	}
	return &localFile{f: f}, nil
}

func (o *localOpener) PreAllocate(path string, size int64) error {
	if info, err := os.Stat(path); err == nil && info.Size() == size {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return wrapLocalError("pre-allocate", path, err)
	}
	if size > 0 {
		if _, err := f.Seek(size-1, io.SeekStart); err != nil {
			_ = f.Close()
			return wrapLocalError("pre-allocate seek", path, err)
		}
		if _, err := f.Write([]byte{0}); err != nil {
			_ = f.Close()
			return wrapLocalError("pre-allocate write", path, err)
		}
	}
	if err := f.Close(); err != nil {
		return wrapLocalError("pre-allocate close", path, err)
	}
	return nil
}

func (o *localOpener) MkdirAll(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return wrapLocalError("mkdir", dir, err)
	}
	return nil
}

func (o *localOpener) Close() error { return nil }

// localFile wraps *os.File and classifies every non-EOF error.
type localFile struct {
	f *os.File
}

func (f *localFile) Read(p []byte) (int, error) {
	n, err := f.f.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, wrapLocalError("read", f.f.Name(), err)
	}
	return n, err
}

func (f *localFile) Write(p []byte) (int, error) {
	n, err := f.f.Write(p)
	if err != nil {
		return n, wrapLocalError("write", f.f.Name(), err)
	}
	return n, nil
}

func (f *localFile) Seek(offset int64, whence int) (int64, error) {
	pos, err := f.f.Seek(offset, whence)
	if err != nil {
		return pos, wrapLocalError("seek", f.f.Name(), err)
	}
	return pos, nil
}

func (f *localFile) Close() error {
	if err := f.f.Close(); err != nil {
		return wrapLocalError("close", f.f.Name(), err)
	}
	return nil
}

// ──── SFTP opener ─────────────────────────────────────────────────

type sftpOpener struct {
	client *sftp.Client
}

func (o *sftpOpener) OpenFile(path string, mode OpenMode) (File, error) {
	var (
		f   *sftp.File
		err error
	)
	switch mode {
	case OpenRead:
		f, err = o.client.Open(path)
	case OpenCreate:
		f, err = o.client.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	case OpenReadWrite:
		f, err = o.client.OpenFile(path, os.O_RDWR)
	default:
		return nil, fmt.Errorf("%w: unknown open mode %d", ErrInvalidOption, mode)
	}
	if err != nil {
		return nil, wrapSFTPError("open", path, err)
	}
	return &sftpFile{f: f}, nil
}

func (o *sftpOpener) PreAllocate(path string, size int64) error {
	// Idempotent: a chunk retry must not truncate previously written chunks.
	if info, err := o.client.Stat(path); err == nil && info.Size() == size {
		return nil
	}
	f, err := o.client.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return wrapSFTPError("pre-allocate", path, err)
	}
	if size > 0 {
		if _, err := f.Seek(size-1, io.SeekStart); err != nil {
			_ = f.Close()
			return wrapSFTPError("pre-allocate seek", path, err)
		}
		if _, err := f.Write([]byte{0}); err != nil {
			_ = f.Close()
			return wrapSFTPError("pre-allocate write", path, err)
		}
	}
	if err := f.Close(); err != nil {
		return wrapSFTPError("pre-allocate close", path, err)
	}
	return nil
}

// MkdirAll mirrors Python's SFTPChannelOpener.mkdir_p / _ensure_dirs: create
// the parent components of path recursively, ignoring errors (the subsequent
// open reports any real failure).
func (o *sftpOpener) MkdirAll(path string) error {
	idx := strings.LastIndexByte(path, '/')
	if idx <= 0 {
		return nil
	}
	o.ensureDirs(path[:idx])
	return nil
}

func (o *sftpOpener) ensureDirs(dir string) {
	if dir == "" {
		return
	}
	if _, err := o.client.Stat(dir); err == nil {
		return
	}
	if idx := strings.LastIndexByte(dir, '/'); idx > 0 {
		o.ensureDirs(dir[:idx])
	}
	_ = o.client.Mkdir(dir)
}

func (o *sftpOpener) Close() error { return o.client.Close() }

// sftpFile wraps *sftp.File and classifies every non-EOF error. pkg/sftp
// writes are synchronous (each Write waits for the server's status), so a
// successful Write is durable at the protocol level and Close only releases
// the handle.
type sftpFile struct {
	f *sftp.File
}

func (f *sftpFile) Read(p []byte) (int, error) {
	n, err := f.f.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, wrapSFTPError("read", f.f.Name(), err)
	}
	return n, err
}

func (f *sftpFile) Write(p []byte) (int, error) {
	n, err := f.f.Write(p)
	if err != nil {
		return n, wrapSFTPError("write", f.f.Name(), err)
	}
	return n, nil
}

func (f *sftpFile) Seek(offset int64, whence int) (int64, error) {
	pos, err := f.f.Seek(offset, whence)
	if err != nil {
		return pos, wrapSFTPError("seek", f.f.Name(), err)
	}
	return pos, nil
}

func (f *sftpFile) Close() error {
	if err := f.f.Close(); err != nil {
		return wrapSFTPError("close", f.f.Name(), err)
	}
	return nil
}
