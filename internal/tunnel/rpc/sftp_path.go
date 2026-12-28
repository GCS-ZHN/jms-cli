package rpc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// defaultSFTPCandidates are the fixed absolute locations where system OpenSSH
// packages install sftp-server. Lookup never consults PATH and never runs a
// shell: each candidate is probed directly as a regular executable file.
var defaultSFTPCandidates = [...]string{
	"/usr/libexec/sftp-server",         // macOS, some BSDs
	"/usr/libexec/openssh/sftp-server", // Fedora, RHEL, openSUSE
	"/usr/lib/openssh/sftp-server",     // Debian, Ubuntu
	"/usr/lib/ssh/sftp-server",         // Arch Linux, Alpine
	"/usr/libexec/ssh/sftp-server",     // other Linux layouts
}

// DefaultSFTPCandidates returns the fixed absolute sftp-server candidate list in
// search order. The returned slice is a copy and may be modified.
func DefaultSFTPCandidates() []string {
	out := make([]string, len(defaultSFTPCandidates))
	copy(out, defaultSFTPCandidates[:])
	return out
}

// ResolveSFTPPath returns the absolute sftp-server executable to run.
//
// An explicit override must be an absolute path and must point to a regular
// executable file; when set it is the only path tried. With no override, the
// fixed DefaultSFTPCandidates list is probed in order. There is no PATH
// lookup and no shell involved in resolution. Errors match ErrSFTPUnavailable
// and never contain command input.
func ResolveSFTPPath(override string) (string, error) {
	if override != "" {
		if !filepath.IsAbs(override) {
			return "", fmt.Errorf("%w: explicit sftp-server path must be absolute", ErrSFTPUnavailable)
		}
		cleaned := filepath.Clean(override)
		if err := checkSFTPExecutable(cleaned); err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrSFTPUnavailable, cleaned, err)
		}
		return cleaned, nil
	}
	tried := make([]string, 0, len(defaultSFTPCandidates))
	for _, candidate := range defaultSFTPCandidates {
		if err := checkSFTPExecutable(candidate); err == nil {
			return candidate, nil
		}
		tried = append(tried, candidate)
	}
	return "", fmt.Errorf("%w: no usable sftp-server in %s", ErrSFTPUnavailable, strings.Join(tried, ", "))
}

// checkSFTPExecutable verifies that path is a regular file with at least one
// execute bit set. It does not resolve symlinks or consult PATH.
func checkSFTPExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return errors.New("not found")
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if info.Mode().Perm()&0o111 == 0 {
		return errors.New("not executable")
	}
	return nil
}
