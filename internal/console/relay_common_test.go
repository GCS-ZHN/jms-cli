package console

import (
	"errors"
	"io"
	"os"
	"testing"
)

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
