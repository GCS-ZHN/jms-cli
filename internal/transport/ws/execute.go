package ws

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// rcPattern matches the captured exit-code marker. Only decimal digits are
// accepted, mirroring the Python reference's __JMSRC:(\d+)__.
var rcPattern = regexp.MustCompile(`__JMSRC:(\d+)__`)

// ansiPattern mirrors the Python oracle's
// \x1b\[[0-9;]*[a-zA-Z]|\x1b\][^\x07]*\x07|\x08.
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]|\x1b\][^\x07]*\x07|\x08.`)

// markerCounter makes fallback markers unique even if crypto/rand fails and
// the clock repeats.
var markerCounter atomic.Uint64

// newMarker returns a per-command completion marker. It is random so a
// command cannot accidentally collide with a previous marker or with ordinary
// output; the shell-safe alphabet is restricted to letters, digits and
// underscores. It keeps the Python reference's __JMSDONE_ prefix.
func newMarker() string {
	var random [8]byte
	if _, err := rand.Read(random[:]); err == nil {
		return fmt.Sprintf("__JMSDONE_%x__", random[:])
	}
	return fmt.Sprintf("__JMSDONE_%x_%x__", time.Now().UnixNano(), markerCounter.Add(1))
}

// stripANSI removes ANSI escape sequences (CSI, OSC) and backspace overstrike
// pairs from text, matching the Python reference's strip_ansi().
func stripANSI(text string) string {
	return ansiPattern.ReplaceAllString(text, "")
}

// decodeUTF8Replace decodes b exactly like Python's
// bytes.decode("utf-8", errors="replace"): every maximal ill-formed
// subsequence becomes a single U+FFFD, while well-formed text is preserved.
func decodeUTF8Replace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r != utf8.RuneError || size > 1 {
			sb.WriteRune(r)
			b = b[size:]
			continue
		}
		n := maximalSubpartLen(b)
		sb.WriteRune(utf8.RuneError)
		b = b[n:]
	}
	return sb.String()
}

// maximalSubpartLen returns the length of the maximal subpart of the
// ill-formed UTF-8 sequence at the start of b (at least 1). It follows the
// Unicode/WHATWG maximal-subpart rule so replacement matches Python's decoder:
// as many bytes of a valid prefix as possible are replaced by one U+FFFD.
func maximalSubpartLen(b []byte) int {
	lead := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 2
	case lead == 0xE0:
		need = 3
		lo = 0xA0
	case lead >= 0xE1 && lead <= 0xEC:
		need = 3
	case lead == 0xED:
		need = 3
		hi = 0x9F
	case lead >= 0xEE && lead <= 0xEF:
		need = 3
	case lead == 0xF0:
		need = 4
		lo = 0x90
	case lead >= 0xF1 && lead <= 0xF3:
		need = 4
	case lead == 0xF4:
		need = 4
		hi = 0x8F
	default:
		// 0x80..0xC1, 0xF5..0xFF: never a valid lead byte.
		return 1
	}
	consumed := 1
	if len(b) < 2 || b[1] < lo || b[1] > hi {
		return consumed
	}
	consumed = 2
	for consumed < need && consumed < len(b) {
		if b[consumed] < 0x80 || b[consumed] > 0xBF {
			break
		}
		consumed++
	}
	return consumed
}

// cleanOutput turns raw terminal bytes into the cleaned string used for
// parsing and results: UTF-8 replaced decode, ANSI stripped, and CRLF/CR
// normalized to LF (in that order), matching the Python reference.
func cleanOutput(raw []byte) string {
	clean := stripANSI(decodeUTF8Replace(raw))
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	return clean
}

// resultBetween extracts the command output between the first marker (inside
// the echoed command line) and the second marker (echo output), exactly like
// the Python reference:
//
//   - output starts after the first newline following the first marker;
//   - output ends at the second marker;
//   - an empty range or a missing newline yields an empty string;
//   - the result is whitespace-trimmed.
//
// second == -1 means the second marker has not arrived yet; the partial output
// after outputStart is returned (used for error results).
func resultBetween(clean string, afterFirst, second int) string {
	outputStart := -1
	if rel := strings.Index(clean[afterFirst:], "\n"); rel >= 0 {
		outputStart = afterFirst + rel
	}
	if second == -1 {
		if outputStart == -1 {
			return ""
		}
		return strings.TrimSpace(clean[outputStart:])
	}
	if outputStart == -1 || outputStart >= second {
		return ""
	}
	return strings.TrimSpace(clean[outputStart:second])
}

// parseOutput extracts the best-effort command output from cleaned output
// without requiring the completion markers. When the first marker exists it
// returns what lies after it (up to the second marker, or to the end); when
// no marker arrived it returns the cleaned transcript, matching the Python
// reference's fallbacks. It is used for partial results on errors.
func parseOutput(clean, marker string) string {
	first := strings.Index(clean, marker)
	if first < 0 {
		return strings.TrimSpace(clean)
	}
	afterFirst := first + len(marker)
	second := -1
	if rel := strings.Index(clean[afterFirst:], marker); rel >= 0 {
		second = afterFirst + rel
	}
	return resultBetween(clean, afterFirst, second)
}

// parseCompletion checks whether clean contains a complete command result:
// the marker echoed twice and a valid __JMSRC:N__ after the second marker.
//
// ok is false while the result is still incomplete (the caller keeps reading
// until the timeout or connection end). A non-nil err reports a protocol
// violation: two markers arrived but the exit-code digits are invalid
// (overflow). The output is always the best-effort extraction.
func parseCompletion(clean, marker string) (rc int, output string, ok bool, err error) {
	first := strings.Index(clean, marker)
	if first < 0 {
		return 0, "", false, nil
	}
	afterFirst := first + len(marker)
	rel := strings.Index(clean[afterFirst:], marker)
	if rel < 0 {
		return 0, "", false, nil
	}
	second := afterFirst + rel
	output = resultBetween(clean, afterFirst, second)

	tail := clean[second+len(marker):]
	match := rcPattern.FindStringSubmatchIndex(tail)
	if match == nil {
		// The second marker is present but the exit-code marker has not
		// arrived yet (or is malformed). Keep waiting; a timeout or the end
		// of the stream turns this into an error.
		return 0, output, false, nil
	}
	digits := tail[match[2]:match[3]]
	parsed, convErr := strconv.Atoi(digits)
	if convErr != nil {
		return 0, output, false, errors.New("invalid __JMSRC exit-code marker")
	}
	return parsed, output, true, nil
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

// Execute runs command in the remote shell and captures its terminal output.
// Calls on one terminal are serialized (with Interactive as well); a call
// waiting for another operation honors its context.
//
// The overall timeout is ExecOptions.Timeout, defaulting to the backend's
// 30s; a shorter context deadline wins. The command is sent as
//
//	command; __rc=$?; echo <unique marker>; echo __JMSRC:${__rc}__
//
// followed by a carriage return, the same shell semantics as the Python
// reference. Completion requires the unique marker echoed twice (once in the
// echoed command line, once as echo output) plus a valid __JMSRC:N__ after the
// second marker. Output between the markers is returned after ANSI stripping,
// CRLF/CR normalization and UTF-8 replacement decoding. A non-zero remote
// exit status is a normal result: ExitCode carries it and err is nil.
//
// WebSocket merges stdout and stderr into one terminal stream, so Stderr is
// always empty and Stdout carries the combined, cleaned terminal output. The
// bytes are text, not a byte-exact pipe of the remote stdout.
//
// The marker protocol relies on the remote shell echoing the command line.
// Commands ending in "#" or "\" or with unbalanced quotes can swallow the
// appended rc-capture chain; as in the Python reference they then run until
// the timeout, which closes the terminal.
//
// Timeouts, cancellation, connection loss, a server CLOSE, malformed exit-code
// markers and (before sending) a closed terminal are errors. After a command
// has been sent, every ambiguous outcome closes the terminal: the WebSocket is
// torn down and later calls fail with ErrClosed, so residual output can never
// poison a later command. No command is ever retried or re-sent. Any output
// captured so far is returned with errors when useful.
func (t *terminal) Execute(
	ctx context.Context,
	command string,
	opts transport.ExecOptions,
) (transport.ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = t.opts.commandTimeout
	}
	// context.WithTimeout keeps the earlier of ctx's deadline and this one.
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := t.acquireOp(execCtx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return transport.ExecResult{}, execContextErr(err)
		}
		return transport.ExecResult{}, err
	}
	defer t.releaseOp()

	if t.isClosed() {
		return transport.ExecResult{}, ErrClosed
	}
	if err := ctxEndedErr(execCtx); err != nil {
		// Nothing has been sent: the terminal is still clean and stays usable.
		return transport.ExecResult{}, execContextErr(err)
	}

	// Once the command may have been sent, cancellation must unblock a
	// blocked read or write promptly by closing the WebSocket. The watcher is
	// joined before Execute returns.
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-execCtx.Done():
			t.shutdown(execCtx.Err(), true)
		case <-watchStop:
		}
	}()
	defer func() {
		close(watchStop)
		<-watchDone
	}()

	marker := newMarker()
	markerBytes := []byte(marker)
	fullCmd := command + "; __rc=$?; echo " + marker + "; echo __JMSRC:${__rc}__"

	if err := t.sendTerminalData(fullCmd + "\r"); err != nil {
		reason := t.writeFailure("send command", err)
		switch {
		case errors.Is(reason, context.Canceled), errors.Is(reason, context.DeadlineExceeded):
			return transport.ExecResult{}, execContextErr(reason)
		case errors.Is(reason, ErrClosed):
			return transport.ExecResult{}, fmt.Errorf("%w: terminal closed while command was running", ErrClosed)
		default:
			return transport.ExecResult{}, fmt.Errorf("%w: %w", ErrExec, reason)
		}
	}

	// From here on at least part of the command may have reached the remote
	// shell: never retry or reconnect, and close the terminal on ambiguity.
	raw := make([]byte, 0, 4096)
	markerCount := 0

	for {
		chunk, readErr := t.output.readChunk(execCtx)
		if len(chunk) > 0 {
			prevLen := len(raw)
			raw = append(raw, chunk...)
			// Count marker occurrences ending in the new chunk, including
			// markers spanning the chunk boundary, so the gate stays O(n)
			// overall even for large outputs.
			scanFrom := prevLen - (len(markerBytes) - 1)
			if scanFrom < 0 {
				scanFrom = 0
			}
			markerCount += bytes.Count(raw[scanFrom:], markerBytes)

			// Cheap gate mirroring the Python reference: only parse for
			// completion once both marker occurrences are in the stream.
			if markerCount >= 2 {
				clean := cleanOutput(raw)
				rc, output, complete, protoErr := parseCompletion(clean, marker)
				if protoErr != nil {
					reason := fmt.Errorf("%w: %w", ErrProtocol, protoErr)
					t.shutdown(reason, true)
					return transport.ExecResult{Stdout: []byte(output)}, fmt.Errorf("%w: %w", ErrExec, reason)
				}
				if complete {
					return transport.ExecResult{Stdout: []byte(output), ExitCode: rc}, nil
				}
			}
		}
		if readErr == nil {
			continue
		}

		partial := transport.ExecResult{Stdout: []byte(parseOutput(cleanOutput(raw), marker))}
		if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(readErr, context.Canceled) {
			// Ambiguous: the remote shell may still produce output. Tear the
			// terminal down so nothing left over can poison a later command.
			reason := execContextErr(readErr)
			t.shutdown(readErr, true)
			return partial, reason
		}
		if !errors.Is(readErr, io.EOF) {
			// readChunk only returns io.EOF or a context error; anything else
			// is unexpected and treated as a lost connection.
			reason := t.writeFailure("read output", readErr)
			return partial, fmt.Errorf("%w: %w", ErrExec, reason)
		}

		// The output queue closed: the stream ended before completion.
		reason := t.failureReason()
		if reason != nil && (errors.Is(reason, context.Canceled) || errors.Is(reason, context.DeadlineExceeded)) {
			// The cancellation watcher closed the terminal first.
			return partial, execContextErr(reason)
		}
		if reason == nil || errors.Is(reason, ErrClosed) {
			return partial, fmt.Errorf("%w: terminal closed while command was running", ErrClosed)
		}
		return partial, fmt.Errorf("%w: %w", ErrExec, reason)
	}
}
