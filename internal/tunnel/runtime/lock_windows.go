//go:build windows

package runtime

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// targetLock is a per-target advisory byte-range lock held for the lifetime
// of a daemon. The lock file is intentionally never removed: deleting a lock
// file another process may already have open would create two independent
// locks. It contains no secrets.
type targetLock struct {
	handle windows.Handle
	path   string
}

// acquireTargetLock opens path without following reparse points, verifies it
// is an owner-only regular file, hardens its DACL, and takes a non-blocking
// exclusive LockFileEx byte-range lock. A busy lock returns ErrOwnerExists.
// The returned lock must be released with Close.
func acquireTargetLock(path string) (*targetLock, error) {
	utf16Path, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("open target lock: %w", err)
	}
	handle, err := windows.CreateFile(utf16Path,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.WRITE_DAC|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, fmt.Errorf("open target lock: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = windows.CloseHandle(handle)
		}
	}()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return nil, fmt.Errorf("inspect target lock: %w", err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, fmt.Errorf("target lock %q is a reparse point", path)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return nil, fmt.Errorf("target lock %q is a directory", path)
	}
	if err := securePrivateHandle(handle, false); err != nil {
		return nil, fmt.Errorf("target lock: %w", err)
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(handle,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrOwnerExists
		}
		return nil, fmt.Errorf("lock target: %w", err)
	}
	ok = true
	return &targetLock{handle: handle, path: path}, nil
}

// Close releases the byte-range lock and closes the handle. It is safe to
// call more than once.
func (l *targetLock) Close() error {
	if l == nil || l.handle == 0 || l.handle == windows.InvalidHandle {
		return nil
	}
	handle := l.handle
	l.handle = 0
	var overlapped windows.Overlapped
	_ = windows.UnlockFileEx(handle, 0, 1, 0, &overlapped)
	return windows.CloseHandle(handle)
}
