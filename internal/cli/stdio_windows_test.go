//go:build windows

package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestExplainStandardStreamError(t *testing.T) {
	base := fmt.Errorf("bridge: read stdin: %w", windows.ERROR_INVALID_PARAMETER)
	got := explainStandardStreamError(base)
	if !errors.Is(got, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("explained error does not wrap the original: %v", got)
	}
	if !strings.Contains(got.Error(), "cwRsync") {
		t.Fatalf("explained error lacks the rsync/Cygwin hint: %v", got)
	}
	if !strings.Contains(got.Error(), "jms sftp") {
		t.Fatalf("explained error lacks the jms sftp alternative: %v", got)
	}
	plain := errors.New("not a handle error")
	if explainStandardStreamError(plain) != plain {
		t.Fatal("unrelated error was rewritten")
	}
}
