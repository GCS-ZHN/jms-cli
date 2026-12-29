//go:build linux || darwin

package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectPreCanceled(t *testing.T) {
	env := newTransferEnv(t)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, testContent(10))
	remote := filepath.Join(env.root, "f.bin")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := env.directUpload(ctx, uploadSpec(src, remote), env.opts())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled upload error = %v, want context.Canceled", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("pre-canceled upload dialed %d time(s)", got)
	}
	if _, statErr := os.Stat(remote); !os.IsNotExist(statErr) {
		t.Errorf("pre-canceled upload should not create a remote file")
	}

	writeTestFile(t, remote, testContent(10))
	_, err = env.directDownload(ctx, downloadSpec(remote, filepath.Join(t.TempDir(), "out.bin")), env.opts())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled download error = %v, want context.Canceled", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("pre-canceled download dialed %d time(s)", got)
	}
}

func TestDirectCancelDuringUpload(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2 * 1024 * 1024)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "big.bin")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var once sync.Once
	var wrote atomic.Int64
	opts := env.opts()
	opts.Workers = 4
	opts.Status = status.add
	opts.Progress = func(task FileTask, n int64) {
		if n > 0 && wrote.Add(n) >= 64*1024 {
			once.Do(cancel)
		}
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := env.directUpload(ctx, uploadSpec(src, remote), opts)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled upload error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Direct upload did not return after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled transfer must not report completion: %q", status.messages())
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	waitFor(t, 5*time.Second, "server connection to close", func() bool { return env.srv.openConns() == 0 })
}

func TestDirectCancelParallelUpload(t *testing.T) {
	env := newTransferEnv(t)
	localDir := t.TempDir()
	for i := 0; i < 4; i++ {
		writeTestFile(t, filepath.Join(localDir, "f"+string(rune('a'+i))+".bin"), testContent(512*1024))
	}
	remoteDir := filepath.Join(env.root, "batch")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var once sync.Once
	var total atomic.Int64
	opts := env.opts()
	opts.Recursive = true
	opts.Workers = 4
	opts.Status = status.add
	opts.Progress = func(task FileTask, n int64) {
		if n > 0 && total.Add(n) >= 128*1024 {
			once.Do(cancel)
		}
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := env.directUpload(ctx, uploadSpec(localDir, remoteDir+"/"), opts)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled parallel upload error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Direct parallel upload did not return after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("parallel cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled transfer must not report completion: %q", status.messages())
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	waitFor(t, 5*time.Second, "server connection to close", func() bool { return env.srv.openConns() == 0 })
}

func TestDirectCancelDuringDial(t *testing.T) {
	env := newTransferEnv(t)
	env.conn.delay = 5 * time.Second
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, testContent(10))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := env.directUpload(ctx, uploadSpec(src, filepath.Join(env.root, "f.bin")), env.opts())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("dial cancel error = %v, want context.DeadlineExceeded", err)
	}
	if !errors.Is(err, ErrSSH) {
		t.Errorf("dial cancel error = %v, want ErrSSH classification", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("dial cancellation took %v despite connector delay", elapsed)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
}

func TestDirectCancelStalledSFTP(t *testing.T) {
	cases := []struct {
		name      string
		newCtx    func() (context.Context, context.CancelFunc)
		wantError error
	}{
		{
			name: "deadline",
			newCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 250*time.Millisecond)
			},
			wantError: context.DeadlineExceeded,
		},
		{
			name: "cancel",
			newCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(200*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantError: context.Canceled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTransferEnv(t, withStallSFTP())
			src := filepath.Join(t.TempDir(), "f.bin")
			writeTestFile(t, src, testContent(100))
			ctx, cancel := tc.newCtx()
			defer cancel()
			start := time.Now()
			done := make(chan error, 1)
			go func() {
				_, err := env.directUpload(ctx, uploadSpec(src, filepath.Join(env.root, "f.bin")), env.opts())
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, tc.wantError) {
					t.Errorf("stalled SFTP error = %v, want %v", err, tc.wantError)
				}
				if !errors.Is(err, ErrSFTP) {
					t.Errorf("stalled SFTP error = %v, want ErrSFTP classification", err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("Direct did not return while SFTP handshake was stalled")
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("stalled SFTP cancellation took %v, want prompt close of the connection", elapsed)
			}
			if got := env.conn.dialCount(); got != 1 {
				t.Errorf("connector dials = %d, want 1", got)
			}
			waitFor(t, 5*time.Second, "stalled server connection to close", func() bool { return env.srv.openConns() == 0 })
		})
	}
}

func TestDirectCancelDuringVerification(t *testing.T) {
	env := newTransferEnv(t)
	// Replace md5sum with a hanging command; everything else works normally.
	bin := env.srv.binDir(t, "dd", "stat", "cat", "rm")
	hang := "#!/bin/sh\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "md5sum"), []byte(hang), 0o755); err != nil {
		t.Fatal(err)
	}
	env.srv.setExecPath(bin)

	content := testContent(500)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "f.bin")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var armed atomic.Bool
	opts := env.opts()
	opts.Status = func(msg string) {
		status.add(msg)
		if strings.Contains(msg, "[verify] round 1") && armed.CompareAndSwap(false, true) {
			time.AfterFunc(150*time.Millisecond, cancel)
		}
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := env.directUpload(ctx, uploadSpec(src, remote), opts)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("verification cancel error = %v, want context.Canceled", err)
		}
		if !errors.Is(err, ErrVerify) {
			t.Errorf("verification cancel error = %v, want ErrVerify classification", err)
		}
		if !errors.Is(err, ErrRemoteCommand) {
			t.Errorf("verification cancel error = %v, want ErrRemoteCommand classification", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Direct did not return while md5sum was hanging")
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Errorf("verification cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled verification must not report completion: %q", status.messages())
	}
	// Transfer completed before the hang; the file is present.
	if got := readTestFile(t, remote); len(got) != len(content) {
		t.Errorf("remote file should have been transferred before verification hung")
	}
	waitFor(t, 5*time.Second, "server connection to close after verification cancel", func() bool {
		return env.srv.openConns() == 0
	})
}
