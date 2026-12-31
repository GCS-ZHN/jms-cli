//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRelayMD5MismatchRetriesBadChunk(t *testing.T) {
	t.Run("seek", func(t *testing.T) {
		env := newRelayEnv(t)
		content := testContent(2000)
		srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
		writeTestFile(t, srcRemote, content)
		dstRemote := filepath.Join(env.dstSrv.root, "big.bin")

		corrupted := append([]byte(nil), content...)
		corrupted[100] ^= 0xFF
		var fired atomic.Int64
		status := &statusRecorder{}
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.Status = status.add
			o.Progress = progress.add
			o.corrupt = corruptOnceAt(100, &fired)
		})
		if err != nil {
			t.Fatalf("chunked relay with one corrupt destination byte should recover: %v", err)
		}
		if fired.Load() != 1 {
			t.Errorf("corruption fired %d times, want 1", fired.Load())
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Fatalf("final content mismatch after chunk retry")
		}
		if got := readTestFile(t, srcRemote); !bytes.Equal(got, content) {
			t.Errorf("source file was modified")
		}
		if summary.Tasks != 2 || summary.TotalBytes != 2000 {
			t.Errorf("summary = %+v", summary)
		}
		wantStatus := []string{
			"[verify] round 1: computing md5sum on both sides ...",
			"[FAIL] md5 mismatch: " + dstRemote + " (src=" + md5Hex(content) + ", dst=" + md5Hex(corrupted) + ", bad_chunks=1)",
			"[retry] re-transmitting 1 corrupt chunk(s) ...",
			"[verify] round 2: computing md5sum on both sides ...",
			"[OK] md5 match: " + dstRemote + " (" + md5Hex(content) + ")",
			"[OK] Relay complete: 2000 bytes (1 file(s), 2 workers).",
		}
		gotStatus := status.messages()
		if len(gotStatus) != len(wantStatus) {
			t.Fatalf("status = %q\nwant       %q", gotStatus, wantStatus)
		}
		for i := range wantStatus {
			if gotStatus[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, gotStatus[i], wantStatus[i])
			}
		}
		// Initial 2000 bytes + only the bad 1000-byte chunk retransmitted.
		if got := progress.sum(); got != 3000 {
			t.Errorf("progress sum = %d, want 3000 (2000 initial + 1000 retried chunk)", got)
		}

		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		// Source: base listing + 2 chunk reads + 1 retried chunk; md5 round 1 & 2.
		if srcStats.Connections != 1 || srcStats.SFTPSessions != 4 || srcStats.ExecSessions != 2 {
			t.Errorf("source stats = %+v, want 1 conn, 4 sftp, 2 exec", srcStats)
		}
		// Destination: base resolve + initial prealloc + 2 writes + retry prealloc
		// + 1 retried write; md5 round 1 + dd ranges + md5 round 2.
		if dstStats.Connections != 1 || dstStats.SFTPSessions != 6 || dstStats.ExecSessions != 3 {
			t.Errorf("destination stats = %+v, want 1 conn, 6 sftp, 3 exec", dstStats)
		}
		for _, cmd := range srcStats.Commands {
			if strings.Contains(cmd, "dd if=") {
				t.Errorf("source endpoint must not be range-hashed: %q", cmd)
			}
		}
		rangesCmd := requireCommandWith(t, dstStats.Commands, "dd if="+shellQuote(dstRemote)+" ", "skip=1000 count=1000")
		if strings.Index(rangesCmd, "skip=0 count=1000") > strings.Index(rangesCmd, "skip=1000 count=1000") {
			t.Errorf("range command not in chunk order: %q", rangesCmd)
		}
		env.assertEndpointsClosed(t)
	})

	t.Run("split_files", func(t *testing.T) {
		env := newRelayEnv(t)
		content := testContent(2000)
		srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
		writeTestFile(t, srcRemote, content)
		dstRemote := filepath.Join(env.dstSrv.root, "out", "big.bin")

		corrupted := append([]byte(nil), content...)
		corrupted[100] ^= 0xFF
		var fired atomic.Int64
		status := &statusRecorder{}
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.SplitPolicy = ChunkSplitFiles
			o.Status = status.add
			o.Progress = progress.add
			o.corrupt = corruptOnceAt(100, &fired)
		})
		if err != nil {
			t.Fatalf("split-files relay with corrupt part should recover: %v", err)
		}
		if fired.Load() != 1 {
			t.Errorf("corruption fired %d times, want 1", fired.Load())
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Fatalf("final merged content mismatch after part retry")
		}
		if summary.Tasks != 2 || summary.TotalBytes != 2000 {
			t.Errorf("summary = %+v", summary)
		}
		for _, suffix := range []string{".part0000", ".part0001"} {
			if _, statErr := os.Stat(dstRemote + suffix); !os.IsNotExist(statErr) {
				t.Errorf("destination part file leaked after successful retry: %s", dstRemote+suffix)
			}
		}
		wantStatus := []string{
			"[verify] round 1: computing md5sum on both sides ...",
			"[FAIL] md5 mismatch: " + dstRemote + " (src=" + md5Hex(content) + ", dst=" + md5Hex(corrupted) + ", bad_chunks=1)",
			"[retry] re-transmitting 1 corrupt chunk(s) ...",
			"[verify] round 2: computing md5sum on both sides ...",
			"[OK] md5 match: " + dstRemote + " (" + md5Hex(content) + ")",
			"[OK] Relay complete: 2000 bytes (1 file(s), 2 workers).",
		}
		gotStatus := status.messages()
		if len(gotStatus) != len(wantStatus) {
			t.Fatalf("status = %q\nwant       %q", gotStatus, wantStatus)
		}
		for i := range wantStatus {
			if gotStatus[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, gotStatus[i], wantStatus[i])
			}
		}
		if got := progress.sum(); got != 3000 {
			t.Errorf("progress sum = %d, want 3000", got)
		}
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		wantNoCleanup, wantCleanup := splitMergeCommands(dstRemote, 2, "/")
		if got := countCommandsWith(dstStats.Commands, wantNoCleanup); got != 2 {
			t.Errorf("destination non-cleanup merge count = %d, want 2; commands=%q", got, dstStats.Commands)
		}
		if got := countCommandsWith(dstStats.Commands, wantCleanup); got != 1 {
			t.Errorf("destination cleanup merge count = %d, want 1; commands=%q", got, dstStats.Commands)
		}
		if got := countCommandsWith(srcStats.Commands, "cat "); got != 0 {
			t.Errorf("source endpoint must not merge: %q", srcStats.Commands)
		}
		// Source: base + initial 2 reads + retried chunk read; md5 round 1 & 2.
		if srcStats.SFTPSessions != 4 || srcStats.ExecSessions != 2 {
			t.Errorf("source stats = %+v, want 4 sftp, 2 exec", srcStats)
		}
		// Destination: base + initial parts (2 writes + 2 reopens) + retried
		// part (write + reopen); merge1 + md5 + dd ranges + merge2 + md5 + merge3.
		if dstStats.SFTPSessions != 7 || dstStats.ExecSessions != 6 {
			t.Errorf("destination stats = %+v, want 7 sftp, 6 exec", dstStats)
		}
		env.assertEndpointsClosed(t)
	})
}

func TestRelaySpotCheckRetry(t *testing.T) {
	t.Run("seek", func(t *testing.T) {
		env := newRelayEnv(t)
		content := testContent(2000)
		srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
		writeTestFile(t, srcRemote, content)
		dstRemote := filepath.Join(env.dstSrv.root, "big.bin")

		var fired atomic.Int64
		status := &statusRecorder{}
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.Status = status.add
			o.Progress = progress.add
			o.corrupt = corruptOnceAt(0, &fired) // destination start sample
		})
		if err != nil {
			t.Fatalf("relay with one spot-check failure should recover inline: %v", err)
		}
		if fired.Load() != 1 {
			t.Errorf("corruption fired %d times, want 1", fired.Load())
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Fatalf("final content mismatch")
		}
		if summary.TotalBytes != 2000 {
			t.Errorf("summary = %+v", summary)
		}
		wantStatus := []string{
			"[verify] round 1: computing md5sum on both sides ...",
			"[OK] md5 match: " + dstRemote + " (" + md5Hex(content) + ")",
			"[OK] Relay complete: 2000 bytes (1 file(s), 2 workers).",
		}
		gotStatus := status.messages()
		if len(gotStatus) != len(wantStatus) {
			t.Fatalf("status = %q, want %q", gotStatus, wantStatus)
		}
		for i := range wantStatus {
			if gotStatus[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, gotStatus[i], wantStatus[i])
			}
		}
		if !progress.has(-1000) {
			t.Errorf("progress deltas missing -1000 rewind: %v", progress.all())
		}
		if got := progress.sum(); got != 2000 {
			t.Errorf("progress sum = %d, want 2000 after rewind", got)
		}
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		// Source: base + chunk0 (2 attempts) + chunk1 (1 attempt).
		if srcStats.SFTPSessions != 4 || srcStats.ExecSessions != 1 {
			t.Errorf("source stats = %+v, want 4 sftp, 1 exec", srcStats)
		}
		// Destination: base + prealloc + chunk0 (2 attempts) + chunk1 (1 attempt).
		if dstStats.SFTPSessions != 5 || dstStats.ExecSessions != 1 {
			t.Errorf("destination stats = %+v, want 5 sftp, 1 exec", dstStats)
		}
		env.assertEndpointsClosed(t)
	})

	t.Run("split_files", func(t *testing.T) {
		env := newRelayEnv(t)
		content := testContent(2000)
		srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
		writeTestFile(t, srcRemote, content)
		dstRemote := filepath.Join(env.dstSrv.root, "out", "big.bin")

		var fired atomic.Int64
		status := &statusRecorder{}
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.SplitPolicy = ChunkSplitFiles
			o.Status = status.add
			o.Progress = progress.add
			o.corrupt = corruptOnceAt(0, &fired) // part start sample, caught on reopen
		})
		if err != nil {
			t.Fatalf("split relay with one spot-check failure should recover inline: %v", err)
		}
		if fired.Load() != 1 {
			t.Errorf("corruption fired %d times, want 1", fired.Load())
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Fatalf("final merged content mismatch")
		}
		if summary.TotalBytes != 2000 {
			t.Errorf("summary = %+v", summary)
		}
		for _, suffix := range []string{".part0000", ".part0001"} {
			if _, statErr := os.Stat(dstRemote + suffix); !os.IsNotExist(statErr) {
				t.Errorf("destination part file leaked: %s", dstRemote+suffix)
			}
		}
		if !progress.has(-1000) {
			t.Errorf("progress deltas missing -1000 rewind: %v", progress.all())
		}
		if got := progress.sum(); got != 2000 {
			t.Errorf("progress sum = %d, want 2000", got)
		}
		if got := status.count("[FAIL]"); got != 0 {
			t.Errorf("inline retry should not produce verify failures: %q", status.messages())
		}
		if got := status.count("[OK] md5 match:"); got != 1 {
			t.Errorf("md5 match rounds = %d, want 1", got)
		}
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		// Source: base + 2 chunk reads + 1 retried chunk read.
		if srcStats.SFTPSessions != 4 || srcStats.ExecSessions != 1 {
			t.Errorf("source stats = %+v, want 4 sftp, 1 exec", srcStats)
		}
		// Destination: base + chunk0 2 attempts*(write+reopen) + chunk1 1*(write+reopen).
		if dstStats.SFTPSessions != 7 || dstStats.ExecSessions != 3 {
			t.Errorf("destination stats = %+v, want 7 sftp, 3 exec", dstStats)
		}
		env.assertEndpointsClosed(t)
	})
}

func TestRelayGivesUpAfterMaxRetries(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(2000)
	srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "big.bin")

	var fired atomic.Int64
	status := &statusRecorder{}
	_, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Workers = 2
		o.ChunkThreshold = 1000
		o.MinChunkSize = 1
		o.MaxRetries = 1
		o.Status = status.add
		o.corrupt = corruptEveryTimeAt(0, &fired)
	})
	if err == nil {
		t.Fatal("expected verification failure after exhausting retries")
	}
	if !errors.Is(err, ErrVerify) {
		t.Errorf("error = %v, want ErrVerify", err)
	}
	if !strings.Contains(err.Error(), "md5 mismatch after 1 retries; giving up. 1 chunk(s) still bad") {
		t.Errorf("error = %v, want giving-up message", err)
	}
	if got := fired.Load(); got != int64(2*SpotCheckMaxAttempts) {
		t.Errorf("corruption fired %d times, want %d", got, 2*SpotCheckMaxAttempts)
	}
	if got := status.count("[verify] round"); got != 2 {
		t.Errorf("verify rounds = %d, want 2: %q", got, status.messages())
	}
	if got := status.count("[FAIL] md5 mismatch"); got != 2 {
		t.Errorf("failure messages = %d, want 2: %q", got, status.messages())
	}
	if got := status.count("[retry]"); got != 1 {
		t.Errorf("retry messages = %d, want 1: %q", got, status.messages())
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("relay must not report success: %q", status.messages())
	}
	if _, statErr := os.Stat(dstRemote); statErr != nil {
		t.Errorf("destination file should exist even though verification failed: %v", statErr)
	}
	if got := readTestFile(t, dstRemote); bytes.Equal(got, content) {
		t.Errorf("destination content should be corrupt in this test")
	}
	// Both connections are closed on failure as well.
	env.assertEndpointsClosed(t)
}
