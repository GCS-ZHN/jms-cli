//go:build windows

package cli

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// checkStandardStreams rejects the invalid Win32 standard handles produced by
// Cygwin rsync builds when they launch a native -e child. A native child cannot
// reconstruct pipes that its parent never mapped, so report the actionable
// environment limitation before authenticating or starting a transfer.
func checkStandardStreams() error {
	for _, stream := range []struct {
		name string
		id   uint32
	}{
		{name: "stdin", id: windows.STD_INPUT_HANDLE},
		{name: "stdout", id: windows.STD_OUTPUT_HANDLE},
		{name: "stderr", id: windows.STD_ERROR_HANDLE},
	} {
		handle, err := windows.GetStdHandle(stream.id)
		if err != nil || handle == 0 || handle == windows.InvalidHandle {
			return fmt.Errorf("standard %s is not a valid Windows handle; a Cygwin/cwRsync rsync -e cannot pass pipes to a native jms.exe (use a native-Windows rsync, a Cygwin-aware wrapper, or jms sftp/--via tunnel)", stream.name)
		}
		if _, err := windows.GetFileType(handle); err != nil {
			return fmt.Errorf("standard %s is not a valid Windows handle; a Cygwin/cwRsync rsync -e cannot pass pipes to a native jms.exe (use a native-Windows rsync, a Cygwin-aware wrapper, or jms sftp/--via tunnel)", stream.name)
		}
	}
	return nil
}
