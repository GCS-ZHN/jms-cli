//go:build darwin

package rpc

import (
	"bytes"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ptyIoctl performs one ioctl on a pty file descriptor.
func ptyIoctl(fd, req, arg uintptr) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, arg); errno != 0 {
		return errno
	}
	return nil
}

// openPTY allocates a real pseudo-terminal pair on macOS. Unlike a third-party
// pty package it uses only golang.org/x/sys/unix, which is already a
// dependency.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := ptyIoctl(master.Fd(), unix.TIOCPTYGRANT, 0); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", err)
	}
	if err := ptyIoctl(master.Fd(), unix.TIOCPTYUNLK, 0); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", err)
	}
	var nameBuf [128]byte
	if err := ptyIoctl(master.Fd(), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", err)
	}
	name := string(nameBuf[:bytes.IndexByte(nameBuf[:], 0)])
	slave, err = os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("open pty slave %q: %w", name, err)
	}
	return master, slave, nil
}

// setPTYSize applies a terminal window size. cols is the column count and rows
// the line count.
func setPTYSize(master *os.File, cols, rows int) error {
	return unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Row: uint16(rows),
		Col: uint16(cols),
	})
}
