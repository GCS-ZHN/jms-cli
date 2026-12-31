package runtime

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// Local wire framing: every frame is a 4-byte big-endian length followed by a
// 1-byte type and that many payload bytes minus one. The length covers the
// type byte. Payloads are bounded by maxFramePayload so a peer cannot force
// unbounded allocation. Streaming payloads are sent in streamChunkSize
// slices, which together with blocking writes provides backpressure.
const (
	// maxFramePayload is the largest payload accepted in one frame.
	maxFramePayload = 1 << 20
	// streamChunkSize is the largest binary chunk emitted for one stream.
	streamChunkSize = 32 * 1024
)

// frameType identifies a local protocol frame.
type frameType byte

const (
	frameHello frameType = iota + 1
	frameHelloOK
	frameOpen
	frameOpenOK
	frameStdin
	frameStdinEOF
	frameStdout
	frameStderr
	frameResize
	frameCancel
	frameExit
	frameError
	frameStatusOK
	frameDownOK
	frameStdinWindow
	frameForwardRequest
	frameForwardOK
	// frameRenew and frameRenewOK implement session hot-swap for the same
	// protocol version. New frame types are appended so existing frame
	// numbers remain stable for older protocol-2 peers.
	frameRenew
	frameRenewOK
)

// frame is one decoded protocol frame.
type frame struct {
	typ     frameType
	payload []byte
}

// hello kinds carried in helloMsg.Kind.
const (
	kindStatus  = "status"
	kindDown    = "down"
	kindOpen    = "open"
	kindForward = "forward"
	// kindRenew asks the owner to atomically replace its in-memory JumpServer
	// session with a freshly authenticated one supplied by the CLI. It is an
	// additive request kind of local protocol version 2 and is only served to
	// a same-build client.
	kindRenew = "renew"
)

// helloMsg is the first client frame on every connection.
type helloMsg struct {
	ProtocolVersion int            `json:"protocol_version"`
	BuildInfo       buildinfo.Info `json:"build_info"`
	// TargetKey is optional for a read-only status scan (empty means "any
	// owner"); every other request must match the owner's full key.
	TargetKey string `json:"target_key,omitempty"`
	Kind      string `json:"kind"`
}

// helloOKMsg is the daemon's response to a valid hello.
type helloOKMsg struct {
	ProtocolVersion int            `json:"protocol_version"`
	BuildInfo       buildinfo.Info `json:"build_info"`
	Target          Target         `json:"target"`
	TargetKey       string         `json:"target_key"`
}

// openOKMsg acknowledges a started operation. StdinWindow is the initial
// byte credit for client stdin frames; zero means the operation has no stdin
// flow control (OpExec has no stdin at all).
type openOKMsg struct {
	Kind        OpKind `json:"kind"`
	StdinWindow int    `json:"stdin_window,omitempty"`
}

// windowMsg grants additional stdin byte credit from the daemon.
type windowMsg struct {
	Bytes int `json:"bytes"`
}

// stdinWindowBytes is the initial and maximum outstanding client stdin credit
// for operations with stdin (PTY, stdio, SFTP). Together with the client's
// frame chunking it bounds daemon-side stdin buffering while keeping control
// frames (cancel, resize) able to overtake stdin flow control.
const stdinWindowBytes = 256 * 1024

// resizeMsg carries a PTY size update.
type resizeMsg struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// exitMsg carries a terminal exit status.
type exitMsg struct {
	Status ExitStatus `json:"status"`
}

// errorMsg carries a classified, non-secret error.
type errorMsg struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// downOKMsg acknowledges an explicit down request.
type downOKMsg struct {
	PID int `json:"pid"`
}

// writeFrame writes one frame to w. It is the caller's responsibility to
// serialize concurrent writes to the same connection.
func writeFrame(w io.Writer, typ frameType, payload []byte) error {
	if len(payload) > maxFramePayload {
		return errFrameTooLarge
	}
	buf := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(payload)+1))
	buf[4] = byte(typ)
	copy(buf[5:], payload)
	if err := writeAll(w, buf); err != nil {
		return err
	}
	return nil
}

// writeAll writes all of p, returning the first error.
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

// readFrame reads one bounded frame from r.
func readFrame(r io.Reader) (frame, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return frame{}, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 {
		return frame{}, errFrameTooSmall
	}
	if length > maxFramePayload+1 {
		return frame{}, errFrameTooLarge
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			return frame{}, io.ErrUnexpectedEOF
		}
		return frame{}, err
	}
	return frame{typ: frameType(buf[0]), payload: buf[1:]}, nil
}

// encodeJSONFrame marshals v into a frame payload.
func encodeJSONFrame(v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: encode frame: %v", ErrInternal, err)
	}
	if len(payload) > maxFramePayload {
		return nil, fmt.Errorf("%w: encoded frame exceeds maximum size", ErrInternal)
	}
	return payload, nil
}

// writeJSONFrame marshals v and writes it as a frame.
func writeJSONFrame(w io.Writer, typ frameType, v any) error {
	payload, err := encodeJSONFrame(v)
	if err != nil {
		return err
	}
	return writeFrame(w, typ, payload)
}

// decodeJSONFrame unmarshals a frame payload into v.
func decodeJSONFrame(f frame, v any) error {
	if err := json.Unmarshal(f.payload, v); err != nil {
		return fmt.Errorf("%w: decode frame type %d: %v", ErrProtocol, f.typ, err)
	}
	return nil
}

// writeErrorFrame sends a classified error frame. The error must be
// secret-free.
func writeErrorFrame(w io.Writer, err error) error {
	code, message := codeForError(err)
	return writeJSONFrame(w, frameError, errorMsg{Code: code, Message: message})
}
