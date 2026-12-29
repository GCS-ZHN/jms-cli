//go:build linux || darwin

package runtime

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestStdinRelayQueueByteBounded verifies that the daemon's stdin relay queue
// is limited by bytes, not by frame count, and that a half-close marker needs
// no buffer space.
func TestStdinRelayQueueByteBounded(t *testing.T) {
	q := newStdinRelayQueue(8)
	if !q.push([]byte("abcdefg")) {
		t.Fatal("queue rejected data within its byte limit")
	}
	buf := make([]byte, 3)
	n, eof, ok := q.take(buf)
	if !ok || eof || string(buf[:n]) != "abc" {
		t.Fatalf("first take = (%d, %v, %v, %q), want abc", n, eof, ok, buf[:n])
	}
	// This append wraps around the ring and reaches the byte limit.
	if !q.push([]byte("hij")) {
		t.Fatal("queue rejected wrapped data within its byte limit")
	}
	if !q.push([]byte("k")) {
		t.Fatal("queue rejected data exactly at its byte limit")
	}
	if q.push([]byte("l")) {
		t.Fatal("queue accepted data beyond its byte limit")
	}
	if !q.push([]byte("")) {
		t.Fatal("queue rejected an empty push")
	}
	q.pushEOF()
	var got []byte
	for {
		n, eof, ok := q.take(buf)
		if !ok {
			t.Fatal("queue reported empty before EOF")
		}
		if eof {
			break
		}
		got = append(got, buf[:n]...)
	}
	if string(got) != "defghijk" {
		t.Fatalf("queue data = %q, want defghijk", got)
	}
}

// TestStdioSmallWritesCancelResponsive verifies that many small stdin frames
// cannot block the daemon's local control-frame reader, so Cancel still stops a
// remote operation whose stdin consumer is stalled.
func TestStdioSmallWritesCancelResponsive(t *testing.T) {
	js := newFakeJS(t)
	dir := shortRuntimeDir(t)
	mgr := newTestManager(t, dir, testBuildA)
	ctx := context.Background()
	req := startRequest(js, "")
	client, err := mgr.Start(ctx, req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Down(context.Background(), queryFor(req, testBuildA)) })

	marker := filepath.Join(t.TempDir(), "hold")
	op, err := client.Open(ctx, OperationSpec{Kind: OpStdio, Command: "mark=" + marker + ";hold"})
	if err != nil {
		t.Fatalf("open hold stdio: %v", err)
	}
	waitFor(t, 5*time.Second, "stdio operation start marker", func() bool {
		return fileExists(marker + ".started")
	})

	// The remote side never reads stdin, so the daemon's stdin writer blocks
	// on its first write while the local reader keeps receiving small frames.
	// More than the old 32-slot channel capacity is sent before cancellation.
	progress := make(chan struct{})
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		payload := bytes.Repeat([]byte("x"), 128)
		for i := range payload {
			if _, err := op.Stdin().Write(payload[i : i+1]); err != nil {
				return
			}
			if i == 64 {
				close(progress)
			}
		}
		_ = op.Stdin().Close()
	}()
	select {
	case <-progress:
	case <-time.After(5 * time.Second):
		t.Fatal("small stdin writes did not progress")
	}
	time.Sleep(150 * time.Millisecond)

	op.Cancel()
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, werr := op.Wait(waitCtx)
	if !errors.Is(werr, ErrCancelled) {
		t.Fatalf("cancelled stdio Wait error = %v, want ErrCancelled", werr)
	}
	waitFor(t, 5*time.Second, "stdio operation stop marker", func() bool {
		return fileExists(marker + ".stopped")
	})
	select {
	case <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stdin writer goroutine did not unblock after cancellation")
	}
	_ = op.Close()
}
