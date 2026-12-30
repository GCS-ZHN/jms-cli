package rpc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// FrameType identifies one kind of frame on the tunnel RPC wire. It is the
// single byte that follows the 4-byte big-endian frame length.
type FrameType byte

// Frame types. The values 1..12 match the historical Python v1 layout; the
// Go protocol adds FrameStdioEOF to half-close stdio/sftp stdin without
// cancelling the operation, FrameStdinWindow for optional stdin flow-control
// credit and FrameStdinClosed for a flow-controlled remote stdin that closed.
// A protocol version mismatch is rejected during HELLO, so the two layouts
// are never mixed.
const (
	FrameHello       FrameType = 1  // client -> helper: JSON hello metadata
	FrameAck         FrameType = 2  // helper -> client: JSON ack metadata
	FrameStdout      FrameType = 3  // helper -> client: raw stdout / merged pty output
	FrameStderr      FrameType = 4  // helper -> client: raw stderr
	FrameExit        FrameType = 5  // helper -> client: JSON exit status
	FrameCancel      FrameType = 6  // client -> helper: cancel the operation
	FrameResize      FrameType = 7  // client -> helper: JSON pty window size
	FramePing        FrameType = 8  // either direction: keepalive request
	FramePong        FrameType = 9  // either direction: keepalive reply
	FrameShutdown    FrameType = 10 // client -> helper: stop the helper endpoint
	FrameStdin       FrameType = 11 // client -> helper: raw stdin bytes
	FrameError       FrameType = 12 // helper -> client: JSON error metadata
	FrameStdioEOF    FrameType = 13 // client -> helper: half-close stdio/sftp stdin
	FrameStdinWindow FrameType = 14 // helper -> client: JSON stdin byte credit
	FrameStdinClosed FrameType = 15 // helper -> client: remote stdin closed
	FrameStdoutEOF   FrameType = 16 // helper -> client: half-close output, keep input open
)

// Frame codec limits. MaxFramePayload is the largest allowed payload; the
// 4-byte length field counts the type byte, so the largest accepted length
// value is MaxFrameLength. ChunkSize bounds the payload of every data frame
// produced by the client and helper.
const (
	// HeaderSize is the number of bytes in the big-endian length prefix.
	HeaderSize = 4
	// MaxFramePayload is the maximum payload size in bytes (1 MiB).
	MaxFramePayload = 1 << 20
	// MaxFrameLength is the maximum value of the 4-byte length field:
	// one type byte plus MaxFramePayload payload bytes.
	MaxFrameLength = MaxFramePayload + 1
	// ChunkSize is the maximum payload size used for stdin/stdout/stderr
	// data frames. It is smaller than MaxFramePayload so that concurrent
	// control frames are not stuck behind large data frames.
	ChunkSize = 32 * 1024
)

// validFrameType reports whether t is a frame type this protocol version
// defines.
func validFrameType(t FrameType) bool {
	return t >= FrameHello && t <= FrameStdoutEOF
}

// frameTypeName returns a short diagnostic name for t. It never includes
// payload data.
func frameTypeName(t FrameType) string {
	switch t {
	case FrameHello:
		return "hello"
	case FrameAck:
		return "ack"
	case FrameStdout:
		return "stdout"
	case FrameStderr:
		return "stderr"
	case FrameExit:
		return "exit"
	case FrameCancel:
		return "cancel"
	case FrameResize:
		return "resize"
	case FramePing:
		return "ping"
	case FramePong:
		return "pong"
	case FrameShutdown:
		return "shutdown"
	case FrameStdin:
		return "stdin"
	case FrameError:
		return "error"
	case FrameStdioEOF:
		return "stdin-eof"
	case FrameStdinWindow:
		return "stdin-window"
	case FrameStdinClosed:
		return "stdin-closed"
	case FrameStdoutEOF:
		return "stdout-eof"
	default:
		return fmt.Sprintf("0x%02x", byte(t))
	}
}

// EncodeFrame builds the wire representation of one frame. It rejects unknown
// frame types and payloads larger than MaxFramePayload. The returned slice is
// freshly allocated and never aliases payload.
func EncodeFrame(typ FrameType, payload []byte) ([]byte, error) {
	if !validFrameType(typ) {
		return nil, fmt.Errorf("%w: unknown frame type %s", ErrProtocol, frameTypeName(typ))
	}
	if len(payload) > MaxFramePayload {
		return nil, fmt.Errorf("%w: payload is %d bytes, limit is %d", ErrFrameTooLarge, len(payload), MaxFramePayload)
	}
	frame := make([]byte, HeaderSize+1+len(payload))
	binary.BigEndian.PutUint32(frame[:HeaderSize], uint32(len(payload)+1))
	frame[HeaderSize] = byte(typ)
	copy(frame[HeaderSize+1:], payload)
	return frame, nil
}

// FrameReader decodes frames from a stream. It tolerates arbitrary short reads
// because every frame is read with io.ReadFull; it does not buffer beyond one
// frame and it validates the declared length before allocating memory.
//
// A FrameReader is not safe for concurrent use. Each connection has exactly
// one reader goroutine.
type FrameReader struct {
	r io.Reader
}

// NewFrameReader returns a reader that decodes frames from r.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: r}
}

// ReadFrame reads the next frame and returns its type and payload.
//
// The payload is a fresh slice owned by the caller. An I/O failure or a clean
// stream close before the first header byte is returned as io.EOF (or
// io.ErrUnexpectedEOF when a frame was only partially received); callers wrap
// those into ErrStreamClosed. A declared length outside 1..MaxFrameLength or an
// unknown frame type returns an error matching ErrProtocol.
func (r *FrameReader) ReadFrame() (FrameType, []byte, error) {
	if r == nil || r.r == nil {
		return 0, nil, errors.New("rpc: nil frame reader")
	}
	var header [HeaderSize]byte
	if _, err := io.ReadFull(r.r, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length < 1 || length > MaxFrameLength {
		return 0, nil, fmt.Errorf("%w: invalid frame length %d", ErrProtocol, length)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r.r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	typ := FrameType(body[0])
	if !validFrameType(typ) {
		return 0, nil, fmt.Errorf("%w: unknown frame type %s", ErrProtocol, frameTypeName(typ))
	}
	return typ, body[1:], nil
}

// FrameWriter serializes frames onto one stream. WriteFrame is safe for
// concurrent use: frames from different goroutines never interleave.
type FrameWriter struct {
	w  io.Writer
	mu sync.Mutex
}

// NewFrameWriter returns a writer that encodes frames onto w.
func NewFrameWriter(w io.Writer) *FrameWriter {
	return &FrameWriter{w: w}
}

// WriteFrame encodes and writes one frame. It returns an error matching
// ErrFrameTooLarge or ErrProtocol for invalid input; write failures are
// returned as-is. A failed write may leave a partial frame on the stream, so
// callers treat any write error as fatal to the connection.
func (w *FrameWriter) WriteFrame(typ FrameType, payload []byte) error {
	frame, err := EncodeFrame(typ, payload)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.w == nil {
		return errors.New("rpc: nil frame writer")
	}
	return writeFull(w.w, frame)
}

// writeFull writes every byte of p to w, matching io.Writer conventions.
func writeFull(w io.Writer, p []byte) error {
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
