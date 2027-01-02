//go:build !windows

package update

import (
	"fmt"
	"os"
	"path/filepath"
)

// applyBinary replaces the resolved executable with an atomically renamed
// sibling. A symlink used to invoke jms remains a link to the same target.
func applyBinary(executable, goos string, binary []byte, workdir, version string) error {
	_ = goos
	_ = workdir
	_ = version
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve current executable: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("inspect current executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("current executable is not a regular file")
	}
	mode := info.Mode().Perm()
	if mode&0o111 == 0 {
		mode |= 0o755
	}
	tmp, err := os.CreateTemp(filepath.Dir(resolved), ".jms-update-*")
	if err != nil {
		return fmt.Errorf("cannot stage update beside %s: %w", resolved, err)
	}
	tmpName := tmp.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(binary); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("stage update: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync staged update: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close staged update: %w", err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return fmt.Errorf("set staged update permissions: %w", err)
	}
	if err := os.Rename(tmpName, resolved); err != nil {
		return fmt.Errorf("replace running executable: %w", err)
	}
	remove = false
	return nil
}
