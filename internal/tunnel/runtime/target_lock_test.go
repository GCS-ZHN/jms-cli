package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTargetLockReleasedTracksOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target.lock")
	released, err := targetLockReleased(path)
	if err != nil || !released {
		t.Fatalf("targetLockReleased(absent) = %v, %v; want true, nil", released, err)
	}

	lock, err := acquireTargetLock(path)
	if err != nil {
		t.Fatalf("acquire target lock: %v", err)
	}
	released, err = targetLockReleased(path)
	if err != nil || released {
		t.Fatalf("targetLockReleased(held) = %v, %v; want false, nil", released, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("release target lock: %v", err)
	}
	released, err = targetLockReleased(path)
	if err != nil || !released {
		t.Fatalf("targetLockReleased(released) = %v, %v; want true, nil", released, err)
	}

	// The helper must not mistake an unrelated filesystem error for a busy
	// lock: an unsafe lock path is returned to the caller.
	dir := filepath.Join(t.TempDir(), "not-a-lock")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if released, err := targetLockReleased(dir); err == nil || released {
		t.Fatalf("targetLockReleased(directory) = %v, %v; want false and an error", released, err)
	}
	if errors.Is(err, ErrOwnerExists) {
		t.Fatal("directory lock path was misclassified as a busy owner")
	}
}
