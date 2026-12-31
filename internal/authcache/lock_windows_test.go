//go:build windows

package authcache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockFileExExcludesSecondHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	busy, err := tryLockFile(first)
	if err != nil || busy {
		t.Fatalf("first tryLockFile = (%v, %v), want (false, nil)", busy, err)
	}
	busy, err = tryLockFile(second)
	if err != nil {
		t.Fatalf("second tryLockFile error: %v", err)
	}
	if !busy {
		t.Fatal("a second handle acquired an overlapping LockFileEx lock")
	}
	if err := unlockFile(first); err != nil {
		t.Fatalf("unlockFile: %v", err)
	}
	busy, err = tryLockFile(second)
	if err != nil || busy {
		t.Fatalf("tryLockFile after unlock = (%v, %v), want (false, nil)", busy, err)
	}
	if err := unlockFile(second); err != nil {
		t.Fatalf("unlockFile(second): %v", err)
	}
}
