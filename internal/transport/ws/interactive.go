package ws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/GCS-ZHN/jms-cli/internal/console"
)

// Interactive relays the local terminal to the remote KoKo shell through the
// shared console package. Raw mode, Ctrl+] disconnect, SIGWINCH resize events
// and local terminal restoration are owned by console.Relay; this backend
// only adapts the WebSocket protocol to console.Remote.
//
// The WebSocket stream carries one terminal only, so ending the interactive
// relay (Ctrl+], stdin EOF, remote CLOSE, error or context cancellation) also
// ends the WebSocket: console.Relay calls Remote.Close, which sends an
// application-level CLOSE best-effort and closes the connection. The terminal
// is therefore unusable for later Execute calls and must still be released
// with Close, which joins the remaining goroutines. When stdin is not a TTY,
// console.CheckTerminal (or console.Relay) returns console.ErrNotTerminal
// before the WebSocket is touched, and the terminal remains usable. On Windows
// both stdin and stdout must be real consoles, so redirected output is
// rejected the same way.
//
// Interactive is serialized with Execute and other Interactive calls; a call
// waiting for another operation honors its context.
func (t *terminal) Interactive(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := t.acquireOp(ctx); err != nil {
		return err
	}
	defer t.releaseOp()

	if t.isClosed() {
		return ErrClosed
	}
	if err := ctxEndedErr(ctx); err != nil {
		return err
	}
	// Reject a non-interactive local console before starting the watcher or
	// touching the WebSocket, so a failed interactive attempt leaves the
	// terminal usable for later operations. On Unix this only checks stdin; on
	// Windows it also requires a real console on stdout.
	if err := console.CheckTerminal(os.Stdin, os.Stdout); err != nil {
		return err
	}

	// Once the relay starts, cancellation tears the stream down so a blocked
	// Read or Write cannot outlive the caller's context; console.Relay then
	// returns ctx.Err(). The watcher is joined before Interactive returns.
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			t.shutdown(ctx.Err(), true)
		case <-watchStop:
		}
	}()
	defer func() {
		close(watchStop)
		<-watchDone
	}()

	remote := &interactiveRemote{t: t}
	return console.Relay(ctx, remote, console.Options{})
}

// interactiveRemote adapts one terminal's WebSocket stream to console.Remote.
// Read and Write are safe to call concurrently (console.Relay copies remote
// output and local input in separate paths); Resize is called from the relay
// loop and from SIGWINCH handling; Close is idempotent.
type interactiveRemote struct {
	t *terminal

	closeOnce sync.Once

	// decodeMu guards the input decoder, which holds trailing incomplete
	// UTF-8 bytes across Write calls.
	decodeMu sync.Mutex
	decoder  inputDecoder
}

// Read returns binary terminal output from the WebSocket. It blocks until
// output arrives or the terminal shuts down. A server CLOSE, a local close
// (Remote.Close/Terminal.Close) and context teardown surface as io.EOF, so
// console.Relay ends normally; an unexpected connection loss surfaces as an
// error so the relay can report it.
func (r *interactiveRemote) Read(p []byte) (int, error) {
	for {
		n, err := r.t.output.read(p)
		if err == nil {
			return n, nil
		}
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		// The queue drained and closed. A clean EOF is reported for normal
		// endings; a broken connection is reported as an error.
		reason := r.t.failureReason()
		if reason == nil || errors.Is(reason, ErrClosed) || errors.Is(reason, ErrServerClosed) {
			return 0, io.EOF
		}
		return 0, reason
	}
}

// Write sends raw local input bytes as one TERMINAL_DATA text frame. Input is
// decoded to valid UTF-8 with Python-compatible replacement; an incomplete
// multi-byte sequence at the end of p is buffered and completed by a later
// Write instead of being corrupted. Invalid bytes become U+FFFD immediately.
// A trailing incomplete sequence at Remote.Close is discarded (it is not
// input the user completed).
func (r *interactiveRemote) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.decodeMu.Lock()
	text := r.decoder.decode(p)
	r.decodeMu.Unlock()
	if text == "" {
		// Only an incomplete multi-byte prefix arrived; wait for the rest.
		return len(p), nil
	}
	if err := r.t.sendTerminalData(text); err != nil {
		return 0, r.t.writeFailure("send input", err)
	}
	return len(p), nil
}

// Resize reports the local terminal dimensions to KoKo as a TERMINAL_RESIZE
// text frame whose data field is the JSON string {"cols":N,"rows":M}.
func (r *interactiveRemote) Resize(cols, rows int) error {
	size, err := json.Marshal(screenSize{Cols: cols, Rows: rows})
	if err != nil {
		return err
	}
	if r.t.isClosed() {
		if reason := r.t.failureReason(); reason != nil && !errors.Is(reason, ErrClosed) {
			return reason
		}
		return ErrClosed
	}
	if err := r.t.sendControl(wireMessage{ID: r.t.wsID, Type: "TERMINAL_RESIZE", Data: string(size)}); err != nil {
		return r.t.writeFailure("send resize", err)
	}
	return nil
}

// Close ends the interactive session's WebSocket stream: it sends
// {"type":"CLOSE"} best-effort, closes the connection and waits for the
// reader and heartbeat goroutines to exit. It is idempotent and, unlike
// Terminal.Close, does not wait for the operation that is currently calling
// it (console.Relay invokes Remote.Close from inside Interactive).
func (r *interactiveRemote) Close() error {
	r.closeOnce.Do(func() {
		r.t.shutdown(ErrClosed, true)
		<-r.t.readerDone
		<-r.t.heartbeatDone
	})
	return nil
}

// Compile-time check that the adapter satisfies the shared relay contract.
var _ console.Remote = (*interactiveRemote)(nil)

// inputDecoder turns raw local input bytes into valid UTF-8 text while
// preserving multi-byte characters split across Write calls. It mirrors the
// maximal-subpart replacement rule used for terminal output.
type inputDecoder struct {
	pending []byte
}

// decode consumes p and returns the valid UTF-8 text that is complete so far.
// A trailing incomplete but well-formed prefix is retained for the next call;
// every invalid byte or truncated sequence becomes U+FFFD on the call that
// makes it invalid.
func (d *inputDecoder) decode(p []byte) string {
	data := make([]byte, 0, len(d.pending)+len(p))
	data = append(data, d.pending...)
	data = append(data, p...)
	d.pending = nil

	var sb strings.Builder
	sb.Grow(len(data))
	for len(data) > 0 {
		if !utf8.FullRune(data) {
			// A well-formed prefix cut short by the end of input: hold it.
			d.pending = append([]byte(nil), data...)
			break
		}
		r, size := utf8.DecodeRune(data)
		if r != utf8.RuneError || size > 1 {
			sb.WriteRune(r)
			data = data[size:]
			continue
		}
		// Invalid or truncated sequence: replace its maximal subpart with
		// one U+FFFD, matching Python's errors="replace".
		n := maximalSubpartLen(data)
		sb.WriteRune(utf8.RuneError)
		data = data[n:]
	}
	return sb.String()
}
