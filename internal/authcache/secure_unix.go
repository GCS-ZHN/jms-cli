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
