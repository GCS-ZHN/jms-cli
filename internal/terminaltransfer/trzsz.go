// Package terminaltransfer connects terminal-native file-transfer protocols
// to an existing interactive remote stream.
package terminaltransfer

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/trzsz/trzsz-go/trzsz"

	"github.com/GCS-ZHN/jms-cli/internal/console"
)

// Options configures the local trzsz integration for one interactive session.
type Options struct {
	// Columns is the initial local terminal width.
	Columns int32
	// DownloadPath, when non-empty, saves downloads directly into this local
	// directory instead of opening the local directory chooser.
	DownloadPath string
}

// Trzsz wraps remote so that the local trzsz-go filter can service remote
// trz/tsz requests through the same PTY. File selection and progress are local
// UI actions; file bytes travel only through the underlying interactive
// stream.
//
// The returned Remote remains owned by console.Relay: raw mode, resize
// forwarding, Ctrl+] and terminal restoration stay there. While a transfer is
// active, SuppressExitByte makes console.Relay remember a Ctrl+] request and
// disconnect as soon as the transfer ends. Ctrl+C remains available to cancel
// the transfer.
func Trzsz(remote console.Remote, opts Options) (console.Remote, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	adapter := &trzszRemote{
		base: remote,
		inR:  inR,
		inW:  inW,
		outR: outR,
		outW: outW,
	}
	adapter.filter = trzsz.NewTrzszFilter(
		inR,
		outW,
		&closeNoopWriter{Writer: &trackedWriter{writer: remote}},
		&trackedReader{state: &adapter.streamState, reader: remote},
		trzsz.TrzszOptions{TerminalColumns: opts.Columns},
	)
	if err := adapter.filter.SetDefaultDownloadPath(opts.DownloadPath); err != nil {
		adapter.filter.Close()
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
		return nil, fmt.Errorf("configure trzsz download path: %w", err)
	}
	adapter.filter.SetTransferStateCallback(func(transferring bool) {
		adapter.transferring.Store(transferring)
	})
	return adapter, nil
}

type streamState struct {
	mu      sync.Mutex
	readErr error
}

func (s *streamState) setReadError(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	s.mu.Lock()
	s.readErr = err
	s.mu.Unlock()
}

func (s *streamState) getReadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readErr
}

type trackedReader struct {
	state  *streamState
	reader io.Reader
}

func (r *trackedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil {
		r.state.setReadError(err)
	}
	return n, err
}

type trackedWriter struct {
	writer io.Writer
}

func (w *trackedWriter) Write(p []byte) (int, error) {
	return w.writer.Write(p)
}

// closeNoopWriter prevents the filter's input loop from closing the shared
// interactive remote. The console relay owns Remote.Close.
type closeNoopWriter struct {
	io.Writer
}

func (*closeNoopWriter) Close() error { return nil }

type trzszRemote struct {
	base   console.Remote
	filter *trzsz.TrzszFilter

	inR  *io.PipeReader
	inW  *io.PipeWriter
	outR *io.PipeReader
	outW *io.PipeWriter

	streamState  streamState
	transferring atomic.Bool

	closeOnce sync.Once
}

func (r *trzszRemote) Read(p []byte) (int, error) {
	n, err := r.outR.Read(p)
	if errors.Is(err, io.EOF) {
		if readErr := r.streamState.getReadError(); readErr != nil {
			return n, readErr
		}
	}
	return n, err
}

func (r *trzszRemote) Write(p []byte) (int, error) {
	return r.inW.Write(p)
}

func (r *trzszRemote) Resize(cols, rows int) error {
	r.filter.SetTerminalColumns(int32(cols))
	return r.base.Resize(cols, rows)
}

// SuppressExitByte reports whether an exit request must be deferred until the
// filter reports completion or cancellation. It is deliberately conservative:
// a transfer remains guarded until it is completely finished.
func (r *trzszRemote) SuppressExitByte() bool {
	return r.transferring.Load() || r.filter.IsTransferringFiles()
}

func (r *trzszRemote) Close() error {
	var closeErr error
	r.closeOnce.Do(func() {
		if r.filter.IsTransferringFiles() {
			r.filter.StopTransferringFiles(true)
		}
		r.filter.ResetTerminal()
		r.filter.Close()
		_ = r.inW.Close()
		_ = r.inR.Close()
		closeErr = r.base.Close()
		_ = r.outR.Close()
	})
	return closeErr
}

var (
	_ console.Remote        = (*trzszRemote)(nil)
	_ console.ExitByteGuard = (*trzszRemote)(nil)
)
