//go:build windows

package cli

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// checkStandardStreams rejects the invalid Win32 standard handles produced by
// Cygwin rsync builds when they launch a native -e child. A native child cannot
// reconstruct pipes that its parent never mapped, so report the actionable
// environment limitation before authenticating or starting a transfer.
func checkStandardStreams() error {
	for _, stream := range []struct {
		name string
		file *os.File
	}{
		// Check the handles os.Stdin/os.Stdout/os.Stderr actually use. x/sys
		// GetStdHandle can return a different valid-looking handle in a
		// Cygwin rsync -e child while Go's inherited handles are invalid.
		{name: "stdin", file: os.Stdin},
		{name: "stdout", file: os.Stdout},
		{name: "stderr", file: os.Stderr},
	} {
		if stream.file == nil {
			return stdStreamError(stream.name)
		}
		handle := windows.Handle(stream.file.Fd())
		if handle == 0 || handle == windows.InvalidHandle {
			return stdStreamError(stream.name)
		}
		if _, err := windows.GetFileType(handle); err != nil {
			return stdStreamError(stream.name)
		}
	}
	return nil
}

func stdStreamError(name string) error {
	return fmt.Errorf("standard %s is not a valid Windows handle; a Cygwin/cwRsync rsync -e cannot pass pipes to a native jms.exe (use a native-Windows rsync, a Cygwin-aware wrapper, or jms sftp/--via tunnel)", name)
}

// explainStandardStreamError adds the same actionable hint when a read fails
// with an invalid Windows handle even though the startup preflight passed.
// The bridge returns errors wrapped with %w, so keep the original error
// inspectable with errors.Is.
func explainStandardStreamError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		return fmt.Errorf("%w; standard input/output is not a usable Windows handle (a Cygwin/cwRsync rsync -e cannot pass pipes to a native jms.exe; use a native-Windows rsync, a Cygwin-aware wrapper, or jms sftp/--via tunnel)", err)
	}
	return err
}
