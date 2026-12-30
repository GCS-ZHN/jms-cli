package console

import (
	"errors"
	"io"
	"os"
	"testing"
)

type guardedTestRemote struct {
	suppress bool
}

func (*guardedTestRemote) Read([]byte) (int, error)    { return 0, io.EOF }
func (*guardedTestRemote) Write(p []byte) (int, error) { return len(p), nil }
func (*guardedTestRemote) Resize(int, int) error       { return nil }
func (*guardedTestRemote) Close() error                { return nil }
func (r *guardedTestRemote) SuppressExitByte() bool    { return r.suppress }

type plainTestRemote struct{}

func (*plainTestRemote) Read([]byte) (int, error)    { return 0, io.EOF }
func (*plainTestRemote) Write(p []byte) (int, error) { return len(p), nil }
func (*plainTestRemote) Resize(int, int) error       { return nil }
func (*plainTestRemote) Close() error                { return nil }

func TestSuppressExitByte(t *testing.T) {
	if suppressExitByte(&plainTestRemote{}) {
		t.Fatal("plain remote suppressed the exit byte")
	}
	remote := &guardedTestRemote{}
	if suppressExitByte(remote) {
		t.Fatal("guarded remote suppressed the exit byte while inactive")
	}
	remote.suppress = true
	if !suppressExitByte(remote) {
		t.Fatal("guarded remote did not suppress the exit byte while active")
	}
}

func TestCheckTerminalRejectsNonTTY(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()

	// A pipe is never a terminal or console on any platform.
	if err := CheckTerminal(readEnd, io.Discard); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("CheckTerminal(pipe, discard) = %v, want ErrNotTerminal", err)
	}
	if err := CheckTerminal(nil, io.Discard); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("CheckTerminal(nil, discard) = %v, want ErrNotTerminal", err)
	}
}
