package terminaltransfer

import (
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

type pipeRemote struct {
	out    chan []byte
	in     chan []byte
	closed chan struct{}
	once   sync.Once
}

func newPipeRemote() *pipeRemote {
	return &pipeRemote{
		out:    make(chan []byte, 4),
		in:     make(chan []byte, 4),
		closed: make(chan struct{}),
	}
}

func (r *pipeRemote) Read(p []byte) (int, error) {
	select {
	case data := <-r.out:
		return copy(p, data), nil
	case <-r.closed:
		return 0, io.EOF
	}
}

func (r *pipeRemote) Write(p []byte) (int, error) {
	select {
	case r.in <- append([]byte(nil), p...):
		return len(p), nil
	case <-r.closed:
		return 0, errors.New("closed")
	}
}

func (*pipeRemote) Resize(int, int) error { return nil }

func (r *pipeRemote) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func TestTrzszRelaysOrdinaryBytesAndCloses(t *testing.T) {
	base := newPipeRemote()
	remote, err := Trzsz(base, Options{Columns: 100})
	if err != nil {
		t.Fatalf("Trzsz: %v", err)
	}

	if n, err := remote.Write([]byte("echo hello\r")); err != nil || n != len("echo hello\r") {
		t.Fatalf("Write = %d, %v", n, err)
	}
	select {
	case got := <-base.in:
		if string(got) != "echo hello\r" {
			t.Fatalf("remote input = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ordinary input did not reach remote")
	}

	base.out <- []byte("hello\r\n")
	buf := make([]byte, len("hello\r\n"))
	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(remote, buf)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ordinary remote output did not reach the terminal")
	}
	if string(buf) != "hello\r\n" {
		t.Fatalf("terminal output = %q", buf)
	}

	guard, ok := remote.(interface{ SuppressExitByte() bool })
	if !ok {
		t.Fatal("trzsz remote does not implement the exit-byte guard")
	}
	if guard.SuppressExitByte() {
		t.Fatal("exit byte was suppressed without a transfer")
	}
	if err := remote.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
