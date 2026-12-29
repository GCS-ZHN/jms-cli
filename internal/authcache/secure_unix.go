//go:build linux || darwin

package authcache

import (
	"errors"
	"os"
	"syscall"
)

func checkOwner(_ string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot determine file owner")
	}
	if int(stat.Uid) != os.Getuid() {
		return errors.New("cache state belongs to another user")
	}
	return nil
}

// rejectReparsePoint is a no-op on Unix: the shared checks already reject
// symlinks through os.FileInfo mode bits.
func rejectReparsePoint(_ string, _ os.FileInfo) error { return nil }

// securePrivatePath is a no-op on Unix: POSIX mode bits, enforced by the
// shared file and directory handling, own access control here.
func securePrivatePath(_ string, _ bool) error { return nil }
