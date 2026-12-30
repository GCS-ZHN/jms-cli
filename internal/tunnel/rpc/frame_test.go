package rpc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

func TestFrameRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		typ     FrameType
		payload []byte
	}{
		{name: "empty", typ: FrameHello, payload: nil},
		{name: "one-byte", typ: FrameStdout, payload: []byte{0x00}},
		{name: "binary", typ: FrameStdin, payload: []byte{0x00, 0xff, 0x0a, 0x0d}},
		{name: "chunk", typ: FrameStderr, payload: bytes.Repeat([]byte{0xa5}, ChunkSize)},
		{name: "max", typ: FrameStdout, payload: bytes.Repeat([]byte{0x5a}, MaxFramePayload)},
		{name: "eof", typ: FrameStdioEOF, payload: nil},
		{name: "stdin-window", typ: FrameStdinWindow, payload: []byte(`{"bytes":32768}`)},
		{name: "stdin-closed", typ: FrameStdinClosed, payload: nil},
		{name: "stdout-eof", typ: FrameStdoutEOF, payload: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := EncodeFrame(tc.typ, tc.payload)
			if err != nil {
				t.Fatalf("EncodeFrame: %v", err)
			}
			if got, want := binary.BigEndian.Uint32(wire[:HeaderSize]), uint32(len(tc.payload)+1); got != want {
				t.Fatalf("length prefix = %d, want %d", got, want)
			}
			if FrameType(wire[HeaderSize]) != tc.typ {
				t.Fatalf("type byte = %d, want %d", wire[HeaderSize], tc.typ)
			}
			reader := NewFrameReader(bytes.NewReader(wire))
			typ, payload, err := reader.ReadFrame()
			if err != nil {
				t.Fatalf("ReadFrame: %v", err)
			}
			if typ != tc.typ {
				t.Fatalf("type = %d, want %d", typ, tc.typ)
			}
			if !bytes.Equal(payload, tc.payload) {
				t.Fatalf("payload mismatch: got %d bytes, want %d", len(payload), len(tc.payload))
			}
			// The payload must be a fresh slice, not an alias of the input.
			if len(tc.payload) > 0 {
				original := append([]byte(nil), tc.payload...)
				wire[HeaderSize+1] ^= 0xff
				if !bytes.Equal(payload, original) {
					t.Fatal("decoded payload aliases the wire buffer")
				}
			}
		})
	}
}

func TestEncodeFrameRejectsInvalidInput(t *testing.T) {
	for _, typ := range []FrameType{0, FrameStdoutEOF + 1, FrameType(255)} {
		if _, err := EncodeFrame(typ, nil); !errors.Is(err, ErrProtocol) {
			t.Errorf("EncodeFrame(%d) error = %v, want ErrProtocol", typ, err)
		}
	}
	oversized := make([]byte, MaxFramePayload+1)
	if _, err := EncodeFrame(FrameStdout, oversized); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized payload error = %v, want ErrFrameTooLarge", err)
	}
	// The frame writer must not emit a partial frame for invalid input.
	var buf bytes.Buffer
	w := NewFrameWriter(&buf)
	if err := w.WriteFrame(FrameStdout, oversized); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("WriteFrame oversized error = %v, want ErrFrameTooLarge", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("WriteFrame wrote %d bytes for an oversized payload", buf.Len())
	}
}

func TestReadFrameRejectsMalformedLengths(t *testing.T) {
	cases := []struct {
		name   string
		header [HeaderSize]byte
		body   []byte
	}{
		{name: "zero-length", header: [HeaderSize]byte{0, 0, 0, 0}},
		{name: "length-one-no-type", header: [HeaderSize]byte{0, 0, 0, 0}},
		{name: "just-over-limit", header: [HeaderSize]byte{0, 0x10, 0, 2}, body: nil},
		{name: "huge", header: [HeaderSize]byte{0xff, 0xff, 0xff, 0xff}},
	}
	// length 1*MaxFramePayload+2 = 0x00100002.
	cases[2].header = [HeaderSize]byte{0x00, 0x10, 0x00, 0x02}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := append(append([]byte(nil), tc.header[:]...), tc.body...)
			_, _, err := NewFrameReader(bytes.NewReader(wire)).ReadFrame()
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("ReadFrame error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestReadFrameRejectsUnknownType(t *testing.T) {
	// Length 1: only a type byte, which is unknown.
	wire := []byte{0, 0, 0, 1, 0x7f}
	_, _, err := NewFrameReader(bytes.NewReader(wire)).ReadFrame()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("ReadFrame error = %v, want ErrProtocol", err)
	}
}

func TestReadFrameToleratesShortReads(t *testing.T) {
	var wire bytes.Buffer
	w := NewFrameWriter(&wire)
	want := [][]byte{[]byte("first"), bytes.Repeat([]byte{0x01, 0x02}, 100), {}, []byte("last")}
	types := []FrameType{FrameStdout, FrameStderr, FramePong, FrameExit}
	for i := range want {
		if err := w.WriteFrame(types[i], want[i]); err != nil {
			t.Fatalf("WriteFrame: %v", err)
		}
	}
	r := NewFrameReader(iotest.OneByteReader(bytes.NewReader(wire.Bytes())))
	for i := range want {
		typ, payload, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("frame %d: ReadFrame: %v", i, err)
		}
		if typ != types[i] || !bytes.Equal(payload, want[i]) {
			t.Fatalf("frame %d mismatch: type %d, payload %x", i, typ, payload)
		}
	}
	if _, _, err := r.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("final ReadFrame error = %v, want io.EOF", err)
	}
}

func TestReadFrameTruncated(t *testing.T) {
	wire, err := EncodeFrame(FrameStdout, []byte("hello world"))
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}
	// Truncated header: two bytes.
	if _, _, err := NewFrameReader(bytes.NewReader(wire[:2])).ReadFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated header error = %v, want io.ErrUnexpectedEOF", err)
	}
	// Truncated body.
	if _, _, err := NewFrameReader(bytes.NewReader(wire[:len(wire)-3])).ReadFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated body error = %v, want io.ErrUnexpectedEOF", err)
	}
	// Empty stream.
	if _, _, err := NewFrameReader(bytes.NewReader(nil)).ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream error = %v, want io.EOF", err)
	}
}

// oneByteWriter writes at most one byte per call to exercise short-write
// handling.
type oneByteWriter struct {
	w io.Writer
}

func (o oneByteWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := o.w.Write(p[:1])
	if err != nil {
		return n, err
	}
	if n != 1 {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func TestFrameWriterHandlesShortWritesAndConcurrency(t *testing.T) {
	var buf bytes.Buffer
	w := NewFrameWriter(oneByteWriter{&buf})
	if err := w.WriteFrame(FrameHello, []byte(`{"x":1}`)); err != nil {
		t.Fatalf("WriteFrame with one-byte writer: %v", err)
	}
	typ, payload, err := NewFrameReader(bytes.NewReader(buf.Bytes())).ReadFrame()
	if err != nil || typ != FrameHello || string(payload) != `{"x":1}` {
		t.Fatalf("round trip with short writer = (%v, %q, %v)", typ, payload, err)
	}

	// Concurrent writers must not interleave frame bytes.
	const goroutines = 24
	const perGoroutine = 40
	var shared bytes.Buffer
	cw := NewFrameWriter(&shared)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				payload := []byte(strings.Repeat(string(rune('a'+g%26)), 64+i))
				if err := cw.WriteFrame(FrameStdin, payload); err != nil {
					t.Errorf("concurrent WriteFrame: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	r := NewFrameReader(bytes.NewReader(shared.Bytes()))
	seen := 0
	for {
		typ, payload, err := r.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("reading concurrent frames: %v", err)
		}
		if typ != FrameStdin {
			t.Fatalf("frame type = %v, want stdin", typ)
		}
		if len(payload) < 64 || len(payload) >= 64+perGoroutine {
			t.Fatalf("frame payload length %d is not one of the per-goroutine lengths", len(payload))
		}
		for i := 1; i < len(payload); i++ {
			if payload[i] != payload[0] {
				t.Fatalf("frame payload mixes bytes from different goroutines")
			}
		}
		seen++
	}
	if want := goroutines * perGoroutine; seen != want {
		t.Fatalf("read %d frames, want %d", seen, want)
	}
}
