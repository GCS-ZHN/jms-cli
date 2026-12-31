//go:build linux || darwin

package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sftpEchoScript = `#!/bin/sh
printf 'argc=%s\n' "$#" >&2
printf 'sftp-stderr-marker\n' >&2
/bin/cat
exit 7
`

func TestSFTPRawRoundTripAndStderrDrain(t *testing.T) {
	script := writeScript(t, "fake-sftp-echo.sh", sftpEchoScript)
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.SFTPPath = script
	}, nil)
	sess, err := p.client.OpenSFTP(context.Background())
	if err != nil {
		t.Fatalf("OpenSFTP: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)

	payload := make([]byte, 200000)
	for i := range payload {
		payload[i] = byte((i*7 + 3) % 256)
	}
	payload[0] = 0x00
	payload[1] = 0xff
	if _, err := sess.Write(payload); err != nil {
		t.Fatalf("Write raw SFTP bytes: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("second CloseWrite: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status != (ExitStatus{Code: 7}) {
		t.Fatalf("status = %+v, want code 7", status)
	}
	echoed, rerr := out.WaitDone(t, 15*time.Second)
	if !errors.Is(rerr, io.EOF) {
		t.Fatalf("SFTP Read error after clean exit = %v, want io.EOF", rerr)
	}
	if !bytes.Equal(echoed, payload) {
		t.Fatalf("echoed SFTP bytes differ: got %d bytes, want %d", len(echoed), len(payload))
	}
	tail := string(sess.StderrTail())
	if !strings.Contains(tail, "sftp-stderr-marker") {
		t.Errorf("stderr tail = %q, want marker", tail)
	}
	if !strings.Contains(tail, "argc=0") {
		t.Errorf("stderr tail = %q, want argc=0 (sftp-server must be started without args)", tail)
	}
	if bytes.Contains(echoed, []byte("sftp-stderr-marker")) {
		t.Error("sftp-server stderr bytes leaked into the raw SFTP stream")
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error = %v, want nil", err)
	}
}

func TestSFTPStderrTailIsBoundedAndDrained(t *testing.T) {
	script := writeScript(t, "fake-sftp-stderr.sh", `#!/bin/sh
head -c 100000 /dev/zero | tr '\0' 'e' >&2
/bin/cat
exit 0
`)
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.SFTPPath = script
	}, nil)
	sess, err := p.client.OpenSFTP(context.Background())
	if err != nil {
		t.Fatalf("OpenSFTP: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	if _, err := sess.Write([]byte("ping")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := sess.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	status, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status.Code != 0 {
		t.Fatalf("status = %+v, want 0", status)
	}
	echoed, rerr := out.WaitDone(t, 10*time.Second)
	if !errors.Is(rerr, io.EOF) {
		t.Fatalf("Read error = %v, want io.EOF", rerr)
	}
	if string(echoed) != "ping" {
		t.Fatalf("raw stream = %q, want %q", echoed, "ping")
	}
	tail := sess.StderrTail()
	if len(tail) != sftpStderrLimit {
		t.Fatalf("stderr tail length = %d, want bounded at %d", len(tail), sftpStderrLimit)
	}
	for i, b := range tail {
		if b != 'e' {
			t.Fatalf("stderr tail byte %d = %q, want 'e'", i, b)
		}
	}
}

func TestSFTPUnavailable(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-sftp-server")
	notExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write non-executable: %v", err)
	}
	for _, override := range []string{missing, notExec, dir} {
		t.Run(filepath.Base(override), func(t *testing.T) {
			p := newRPCPair(t, func(cfg *ServerConfig) {
				cfg.SFTPPath = override
			}, nil)
			sess, err := p.client.OpenSFTP(context.Background())
			if err == nil {
				_ = sess.Close()
				t.Fatalf("OpenSFTP with unusable sftp-server %q succeeded", override)
			}
			if !errors.Is(err, ErrSFTPUnavailable) {
				t.Fatalf("OpenSFTP error = %v, want ErrSFTPUnavailable", err)
			}
			if serr := p.waitServer(t); !errors.Is(serr, ErrSFTPUnavailable) {
				t.Fatalf("Serve error = %v, want ErrSFTPUnavailable", serr)
			}
		})
	}
}

// TestSFTPDoesNotResolveThroughPATH verifies that the fixed absolute candidate
// list never consults PATH: an executable named sftp-server in a PATH
// directory must not be selected.
func TestSFTPDoesNotResolveThroughPATH(t *testing.T) {
	dir := t.TempDir()
	decoy := filepath.Join(dir, "sftp-server")
	if err := os.WriteFile(decoy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	t.Setenv("PATH", dir)
	got, err := ResolveSFTPPath("")
	if err != nil {
		if !errors.Is(err, ErrSFTPUnavailable) {
			t.Fatalf("ResolveSFTPPath error = %v, want ErrSFTPUnavailable", err)
		}
		return
	}
	if got == decoy {
		t.Fatalf("ResolveSFTPPath consulted PATH and selected %q", decoy)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("resolved path %q is not absolute", got)
	}
}

func TestSFTPCloseCancelsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	script := writeScript(t, "fake-sftp-group.sh", fmt.Sprintf(`#!/bin/sh
echo $$ > %s
sleep 30 &
echo $! > %s
/bin/cat
`, shQuote(pidFile), shQuote(childFile)))
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.SFTPPath = script
	}, nil)
	sess, err := p.client.OpenSFTP(context.Background())
	if err != nil {
		t.Fatalf("OpenSFTP: %v", err)
	}
	out := collect(sess)
	pids := waitPIDFiles(t, pidFile, childFile)

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	if _, rerr := out.WaitDone(t, 5*time.Second); rerr == nil {
		t.Fatal("SFTP Read ended without an error after Close")
	}
	if _, err := sess.Write([]byte("x")); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Write after Close error = %v, want ErrSessionClosed", err)
	}
	if err := sess.CloseWrite(); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("CloseWrite after Close error = %v, want ErrSessionClosed", err)
	}
	if status, err := sess.Wait(context.Background()); err == nil {
		t.Fatalf("Wait after Close returned (%+v, nil), want an error", status)
	}
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after SFTP Close = %v, want nil", err)
	}
}

func TestSFTPWaitCancelCleansProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	script := writeScript(t, "fake-sftp-group.sh", fmt.Sprintf(`#!/bin/sh
echo $$ > %s
sleep 30 &
echo $! > %s
/bin/cat
`, shQuote(pidFile), shQuote(childFile)))
	p := newRPCPair(t, func(cfg *ServerConfig) {
		cfg.SFTPPath = script
	}, nil)
	sess, err := p.client.OpenSFTP(context.Background())
	if err != nil {
		t.Fatalf("OpenSFTP: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	out := collect(sess)
	pids := waitPIDFiles(t, pidFile, childFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitCh := make(chan error, 1)
	var status ExitStatus
	go func() {
		var werr error
		status, werr = sess.Wait(ctx)
		waitCh <- werr
	}()
	cancel()
	select {
	case werr := <-waitCh:
		if !errors.Is(werr, context.Canceled) {
			t.Fatalf("Wait error = %v, want context.Canceled", werr)
		}
		if status.Code == 0 {
			t.Fatalf("cancelled sftp reported clean exit: %+v", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SFTP Wait did not return after cancellation")
	}
	for _, pid := range pids {
		waitProcessGone(t, pid, 8*time.Second)
	}
	_, _ = out.WaitDone(t, 5*time.Second)
	if err := p.waitServer(t); err != nil {
		t.Fatalf("Serve error after SFTP cancel = %v, want nil", err)
	}
}
