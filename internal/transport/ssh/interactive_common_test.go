//go:build linux || darwin || windows

package ssh

import (
	"testing"
	"time"
)

// blockingCloseSession models an SSH session whose channel-close write never
// completes. Close must not wait for it.
type blockingCloseSession struct {
	release chan struct{}
	rows    int
	cols    int
}

func (s *blockingCloseSession) Close() error {
	<-s.release
	return nil
}

func (s *blockingCloseSession) WindowChange(rows, cols int) error {
	s.rows = rows
	s.cols = cols
	return nil
}

func TestSSHRemoteCloseIsNonBlocking(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	remote := &sshRemote{session: &blockingCloseSession{release: release}}

	returned := make(chan error, 1)
	go func() { returned <- remote.Close() }()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("Close() = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked on a stalled session close")
	}

	// A second Close is idempotent and also non-blocking.
	start := time.Now()
	if err := remote.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("second Close took %s, want non-blocking", elapsed)
	}
}

func TestSSHRemoteResizeMapsColumnsRows(t *testing.T) {
	session := &blockingCloseSession{release: make(chan struct{})}
	defer close(session.release)
	remote := &sshRemote{session: session}
	if err := remote.Resize(120, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	// console.Resize(cols, rows) maps to WindowChange(rows, cols).
	if session.rows != 40 || session.cols != 120 {
		t.Fatalf("WindowChange(rows=%d, cols=%d), want rows=40, cols=120", session.rows, session.cols)
	}
}
