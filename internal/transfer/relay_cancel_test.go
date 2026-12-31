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

func TestRelayPreCanceled(t *testing.T) {
	env := newRelayEnv(t)
	srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, testContent(10))
	dstRemote := filepath.Join(env.dstSrv.root, "f.bin")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := env.relay(ctx, relaySpecOf(srcRemote, dstRemote), nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled relay error = %v, want context.Canceled", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("pre-canceled relay dialed %d endpoint(s)", got)
	}
	if _, statErr := os.Stat(dstRemote); !os.IsNotExist(statErr) {
		t.Errorf("pre-canceled relay should not create a destination file")
	}
}

func TestRelayCancelDuringTransfer(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(2 * 1024 * 1024)
	srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "big.bin")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var once sync.Once
	var wrote atomic.Int64
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := env.relay(ctx, relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 4
			o.Status = status.add
			o.Progress = func(task FileTask, n int64) {
				if n > 0 && wrote.Add(n) >= 64*1024 {
					once.Do(cancel)
				}
			}
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled relay error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Relay did not return after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("relay cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled relay must not report completion: %q", status.messages())
	}
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want [src dst]", roles)
	}
	// Both connections must be closed even though the transfer was canceled.
	env.assertEndpointsClosed(t)
}

func TestRelayCancelParallel(t *testing.T) {
	env := newRelayEnv(t)
	srcDir := filepath.Join(env.srcSrv.root, "batch")
	for i := 0; i < 4; i++ {
		writeTestFile(t, filepath.Join(srcDir, "f"+string(rune('a'+i))+".bin"), testContent(512*1024))
	}
	dstDir := filepath.Join(env.dstSrv.root, "batch")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var once sync.Once
	var total atomic.Int64
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := env.relay(ctx, relaySpecOf(srcDir, dstDir), func(o *Options) {
			o.Recursive = true
			o.Workers = 4
			o.Status = status.add
			o.Progress = func(task FileTask, n int64) {
				if n > 0 && total.Add(n) >= 128*1024 {
					once.Do(cancel)
				}
			}
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled parallel relay error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Relay parallel transfer did not return after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("parallel relay cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled relay must not report completion: %q", status.messages())
	}
	if got := env.conn.dialCount(); got != 2 {
		t.Errorf("connector dials = %d, want 2", got)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayCancelStalledDestinationSFTP(t *testing.T) {
	srcSrv := newTestSSHServer(t)
	dstSrv := newTestSSHServer(t, withStallSFTP())
	env := newRelayEnvWith(t, srcSrv, dstSrv)
	srcRemote := filepath.Join(srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, testContent(100))

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := env.relay(ctx, relaySpecOf(srcRemote, filepath.Join(dstSrv.root, "f.bin")), nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("stalled destination relay error = %v, want context.DeadlineExceeded", err)
		}
		if !errors.Is(err, ErrSFTP) {
			t.Errorf("stalled destination relay error = %v, want ErrSFTP classification", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Relay did not return while destination SFTP handshake was stalled")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("stalled destination cancellation took %v, want prompt close", elapsed)
	}
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want both endpoints dialed", roles)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayCancelDuringVerification(t *testing.T) {
	env := newRelayEnv(t)
	// Destination md5sum hangs; source md5sum works normally.
	bin := env.dstSrv.binDir(t, "dd", "stat", "cat", "rm")
	hang := "#!/bin/sh\nexec /bin/sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "md5sum"), []byte(hang), 0o755); err != nil {
		t.Fatal(err)
	}
	env.dstSrv.setExecPath(bin)

	content := testContent(500)
	srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "f.bin")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := &statusRecorder{}
	var armed atomic.Bool
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := env.relay(ctx, relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Status = func(msg string) {
				status.add(msg)
				if strings.Contains(msg, "[verify] round 1") && armed.CompareAndSwap(false, true) {
					time.AfterFunc(150*time.Millisecond, cancel)
				}
			}
		})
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
		t.Fatal("Relay did not return while destination md5sum was hanging")
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Errorf("relay verification cancellation took %v, want prompt return", elapsed)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("canceled verification must not report completion: %q", status.messages())
	}
	if got := readTestFile(t, dstRemote); len(got) != len(content) {
		t.Errorf("destination file should have been transferred before verification hung")
	}
	// Source md5sum ran and finished; the destination command was aborted.
	if srcStats := env.srcSrv.stats(); srcStats.ExecSessions != 1 {
		t.Errorf("source exec sessions = %d, want 1 completed md5sum", srcStats.ExecSessions)
	}
	env.assertEndpointsClosed(t)
}
