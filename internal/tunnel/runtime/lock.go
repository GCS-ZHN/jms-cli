//go:build linux || darwin

package runtime

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// targetLock is a per-target advisory lock held for the lifetime of a daemon.
// The lock file is intentionally never removed: unlinking a lock file while
// another process may already have opened it can create two independent
// locks. It contains no secrets.
type targetLock struct {
	file *os.File
	path string
}

// acquireTargetLock opens path without following symlinks, verifies it is an
// owner-only regular file owned by the current user, and takes a non-blocking
// exclusive flock. A busy lock returns ErrOwnerExists. The returned lock must
// be released with Close.
func acquireTargetLock(path string) (*targetLock, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrOwnerExists
		}
		return nil, fmt.Errorf("open target lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open target lock: invalid file descriptor")
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("stat target lock: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("target lock %q is not a regular file", path)
	}
	if err := checkOwnerOnly(info, path); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("target lock: %w", err)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrOwnerExists
		}
		return nil, fmt.Errorf("lock target: %w", err)
	}
	return &targetLock{file: file, path: path}, nil
}

// Close releases the lock. It is safe to call more than once.
func (l *targetLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	// Closing the descriptor releases the flock. Unlocking explicitly first
	// keeps intent clear and ignores errors from an already-closed fd.
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	return file.Close()
}
