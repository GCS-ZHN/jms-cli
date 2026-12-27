//go:build darwin

package ssh

import (
	"bytes"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ioctlReadTermios is the ioctl used by x/term on macOS to read termios state.
const ioctlReadTermios = unix.TIOCGETA

func darwinIoctl(fd, req, arg uintptr) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, arg); errno != 0 {
		return errno
	}
	return nil
}

// openTestPTY allocates a real pseudo-terminal pair on macOS via /dev/ptmx.
func openTestPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := darwinIoctl(master.Fd(), unix.TIOCPTYGRANT, 0); err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", err)
	}
	if err := darwinIoctl(master.Fd(), unix.TIOCPTYUNLK, 0); err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", err)
	}
	var nameBuf [128]byte
	if err := darwinIoctl(master.Fd(), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", err)
	}
	name := string(nameBuf[:bytes.IndexByte(nameBuf[:], 0)])
	slave, err := os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("open pty slave %q: %w", name, err)
	}
	return master, slave, nil
}
