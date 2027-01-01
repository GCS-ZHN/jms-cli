// Package benchproto defines the small wire protocol used by the tunnel and
// port-forward benchmark server and client.
package benchproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Greeting is sent immediately after the server accepts a TCP connection.
const Greeting = "JMSBEN1"

// Frame types used by the benchmark protocol.
const (
	EchoRequest    byte = 1
	EchoResponse   byte = 2
	UploadData     byte = 3
	UploadEnd      byte = 4
	UploadDone     byte = 5
	DownloadReq    byte = 6
	DownloadData   byte = 7
	DownloadDone   byte = 8
	ErrorResponse  byte = 9
	MaxFrameLength      = 2 << 20
)

// ErrFrameTooLarge is returned when a peer announces an oversized frame.
var ErrFrameTooLarge = errors.New("bench frame too large")

// WriteFrame writes a length-prefixed frame.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads a length-prefixed frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	return ReadFrameBuf(r, nil)
}

// ReadFrameBuf reads a length-prefixed frame, reusing buf when it is large
// enough. The returned payload aliases buf and is valid until the next read.
func ReadFrameBuf(r io.Reader, buf []byte) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrameLength {
		return 0, nil, fmt.Errorf("%w: %d", ErrFrameTooLarge, n)
	}
	if cap(buf) < int(n) {
		buf = make([]byte, n)
	} else {
		buf = buf[:n]
	}
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, nil, err
		}
	}
	return hdr[0], buf, nil
}
