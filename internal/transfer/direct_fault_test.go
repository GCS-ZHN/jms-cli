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

// corruptOnceAt returns a corruption hook that flips one byte at offset
// within the buffer written at writePos == 0 of chunk 0, at most once across
// the whole transfer (including md5 retry rounds, whose worker attempts restart
// at 1).
func corruptOnceAt(offset int, fired *atomic.Int64) corruptionFunc {
	return func(task FileTask, _ int, writePos int64, data []byte) []byte {
		if task.ChunkIndex != 0 || writePos != 0 || offset >= len(data) {
			return nil
		}
		if !fired.CompareAndSwap(0, 1) {
			return nil
		}
		bad := append([]byte(nil), data...)
		bad[offset] ^= 0xFF
		return bad
	}
}

// corruptEveryTimeAt flips one byte at offset on every attempt of chunk 0.
func corruptEveryTimeAt(offset int, fired *atomic.Int64) corruptionFunc {
	return func(task FileTask, _ int, writePos int64, data []byte) []byte {
		if task.ChunkIndex != 0 || writePos != 0 || offset >= len(data) {
			return nil
		}
		fired.Add(1)
		bad := append([]byte(nil), data...)
		bad[offset] ^= 0xFF
		return bad
	}
}

func TestDirectUploadMD5MismatchRetriesSingleFile(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(300)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "f.bin")

	corrupted := append([]byte(nil), content...)
	corrupted[10] ^= 0xFF
	var fired atomic.Int64
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Status = status.add
	opts.Progress = progress.add
	opts.corrupt = corruptOnceAt(10, &fired)

	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("upload with one corrupt write should recover: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("final content mismatch after retry")
	}
	if summary.TotalBytes != 300 || summary.Tasks != 1 {
		t.Errorf("summary = %+v, want 300 bytes/1 task", summary)
	}
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[FAIL] md5 mismatch: " + remote + " (src=" + md5Hex(content) + ", dst=" + md5Hex(corrupted) + ", bad_chunks=1)",
		"[retry] re-transmitting 1 corrupt chunk(s) ...",
		"[verify] round 2: computing md5sum on both sides ...",
		"[OK] md5 match: " + remote + " (" + md5Hex(content) + ")",
		"[OK] Upload complete: 300 bytes (1 file(s), 4 workers).",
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
	// Whole file was written twice (initial + retry).
	if got := progress.sum(); got != 600 {
		t.Errorf("progress sum = %d, want 600 (full retransmit of the single task)", got)
	}
	stats := env.srv.stats()
	if stats.Connections != 1 || env.conn.dialCount() != 1 {
		t.Errorf("expected one SSH connection/token; dials=%d stats=%+v", env.conn.dialCount(), stats)
	}
	// Round 1: dst md5sum + dst dd ranges; round 2: dst md5sum.
	if stats.ExecSessions != 3 {
		t.Errorf("exec sessions = %d, want 3: %q", stats.ExecSessions, stats.Commands)
	}
	requireCommandWith(t, stats.Commands, "dd if="+shellQuote(remote)+" bs=1M iflag=skip_bytes,count_bytes skip=0 count=300")
}

func TestDirectUploadMD5MismatchRetriesOnlyBadChunkSeek(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "big.bin")

	corrupted := append([]byte(nil), content...)
	corrupted[100] ^= 0xFF
	var fired atomic.Int64
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.Status = status.add
	opts.Progress = progress.add
	opts.corrupt = corruptOnceAt(100, &fired)

	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("chunked upload with one corrupt non-sample byte should recover: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("final content mismatch after chunk retry")
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[FAIL] md5 mismatch: " + remote + " (src=" + md5Hex(content) + ", dst=" + md5Hex(corrupted) + ", bad_chunks=1)",
		"[retry] re-transmitting 1 corrupt chunk(s) ...",
		"[verify] round 2: computing md5sum on both sides ...",
		"[OK] md5 match: " + remote + " (" + md5Hex(content) + ")",
		"[OK] Upload complete: 2000 bytes (1 file(s), 2 workers).",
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
	stats := env.srv.stats()
	// Round 1 full md5 + one dd|md5sum command with two ranges; round 2 full md5.
	if stats.ExecSessions != 3 {
		t.Errorf("exec sessions = %d, want 3: %q", stats.ExecSessions, stats.Commands)
	}
	// The range command must hash both chunks in chunk order.
	rangesCmd := requireCommandWith(t, stats.Commands, "dd if="+shellQuote(remote)+" ", "skip=1000 count=1000")
	if strings.Index(rangesCmd, "skip=0 count=1000") > strings.Index(rangesCmd, "skip=1000 count=1000") {
		t.Errorf("range command not in chunk order: %q", rangesCmd)
	}
	// Base client + initial preallocation opener + 2 chunk attempts + retry
	// preallocation opener (idempotent skip still opens a channel) + 1 retried
	// chunk attempt.
	if stats.SFTPSessions != 6 {
		t.Errorf("SFTP sessions = %d, want 6", stats.SFTPSessions)
	}
}

func TestDirectUploadMD5MismatchRetriesSplitPart(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "out", "big.bin")

	corrupted := append([]byte(nil), content...)
	corrupted[100] ^= 0xFF
	var fired atomic.Int64
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.Status = status.add
	opts.Progress = progress.add
	opts.corrupt = corruptOnceAt(100, &fired)

	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("split-files upload with corrupt part should recover: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("final merged content mismatch after part retry")
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(remote + suffix); !os.IsNotExist(err) {
			t.Errorf("part file leaked after successful retry: %s", remote+suffix)
		}
	}
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[FAIL] md5 mismatch: " + remote + " (src=" + md5Hex(content) + ", dst=" + md5Hex(corrupted) + ", bad_chunks=1)",
		"[retry] re-transmitting 1 corrupt chunk(s) ...",
		"[verify] round 2: computing md5sum on both sides ...",
		"[OK] md5 match: " + remote + " (" + md5Hex(content) + ")",
		"[OK] Upload complete: 2000 bytes (1 file(s), 2 workers).",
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
	stats := env.srv.stats()
	wantNoCleanup, wantCleanup := splitMergeCommands(remote, 2, "/")
	// Initial merge, re-merge after retry, final cleanup merge.
	if got := countCommandsWith(stats.Commands, wantNoCleanup); got != 2 {
		t.Errorf("non-cleanup merge count = %d, want 2; commands=%q", got, stats.Commands)
	}
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("cleanup merge count = %d, want 1; commands=%q", got, stats.Commands)
	}
	if stats.ExecSessions != 6 {
		t.Errorf("exec sessions = %d, want 6: %q", stats.ExecSessions, stats.Commands)
	}
}

func TestDirectUploadSpotCheckRetrySeek(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "big.bin")

	var fired atomic.Int64
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.Status = status.add
	opts.Progress = progress.add
	// Corrupt the start sample of chunk 0 on its first attempt so the inline
	// spot check catches it; the retry writes clean bytes.
	opts.corrupt = corruptOnceAt(0, &fired)

	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("upload with one spot-check failure should recover inline: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("final content mismatch")
	}
	if summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	// Inline retry means verification succeeds on round 1 with no md5 retry.
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[OK] md5 match: " + remote + " (" + md5Hex(content) + ")",
		"[OK] Upload complete: 2000 bytes (1 file(s), 2 workers).",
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
	stats := env.srv.stats()
	// Base + preallocation + chunk0 (2 attempts) + chunk1 (1 attempt).
	if stats.SFTPSessions != 5 {
		t.Errorf("SFTP sessions = %d, want 5: %+v", stats.SFTPSessions, stats)
	}
	if stats.ExecSessions != 1 {
		t.Errorf("exec sessions = %d, want 1 (single verification round)", stats.ExecSessions)
	}
}

func TestDirectUploadSpotCheckRetrySplitFiles(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "out", "big.bin")

	var fired atomic.Int64
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.Status = status.add
	opts.Progress = progress.add
	// Part files are checked out of band by reopening the part; corrupt the
	// start sample on the first attempt so the reopen catches it.
	opts.corrupt = corruptOnceAt(0, &fired)

	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("split-files upload with one spot-check failure should recover inline: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("final merged content mismatch")
	}
	if summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(remote + suffix); !os.IsNotExist(err) {
			t.Errorf("part file leaked: %s", remote+suffix)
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
	stats := env.srv.stats()
	_, wantCleanup := splitMergeCommands(remote, 2, "/")
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("cleanup merge count = %d, want 1", got)
	}
	// Exec: initial merge + md5sum + cleanup merge.
	if stats.ExecSessions != 3 {
		t.Errorf("exec sessions = %d, want 3: %q", stats.ExecSessions, stats.Commands)
	}
	// SFTP: base + chunk0 2 attempts*(write+reopen) + chunk1 1 attempt*(write+reopen) = 7.
	if stats.SFTPSessions != 7 {
		t.Errorf("SFTP sessions = %d, want 7", stats.SFTPSessions)
	}
}

func TestDirectUploadGivesUpAfterMaxRetries(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "big.bin")

	var fired atomic.Int64
	status := &statusRecorder{}
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.MaxRetries = 1
	opts.Status = status.add
	// Keep corrupting the start sample on every attempt of chunk 0: the inline
	// spot check retries 3 times per round and the md5 pass retries the chunk
	// once, then gives up.
	opts.corrupt = corruptEveryTimeAt(0, &fired)

	_, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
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
		t.Errorf("corruption fired %d times, want %d (two rounds x %d attempts)", got, 2*SpotCheckMaxAttempts, SpotCheckMaxAttempts)
	}
	// Round 1 -> FAIL -> retry -> round 2 -> FAIL, then giving up (no complete).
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
		t.Errorf("transfer must not report success: %q", status.messages())
	}
	// Transfer did write the file (partial/corrupt bytes remain, as in Python).
	if _, statErr := os.Stat(remote); statErr != nil {
		t.Errorf("transferred file should exist even though verification failed: %v", statErr)
	}
	if got := readTestFile(t, remote); bytes.Equal(got, content) {
		t.Errorf("remote content should be corrupt in this test")
	}
}

func TestDirectUploadMissingMD5Sum(t *testing.T) {
	env := newTransferEnv(t)
	env.srv.setExecPath(env.srv.binDir(t, "dd", "stat", "cat", "rm")) // no md5sum
	content := testContent(100)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "f.bin")

	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	_, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err == nil {
		t.Fatal("expected missing md5sum to fail verification")
	}
	if !errors.Is(err, ErrVerify) {
		t.Errorf("error = %v, want ErrVerify", err)
	}
	if !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("error = %v, want ErrRemoteCommand", err)
	}
	if !strings.Contains(err.Error(), "md5sum") {
		t.Errorf("error should identify md5sum failure: %v", err)
	}
	// The file transfer itself completed before verification.
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Errorf("remote content should be complete despite verify failure")
	}
	if got := status.messages(); len(got) != 1 || got[0] != "[verify] round 1: computing md5sum on both sides ..." {
		t.Errorf("status = %q, want only the verify-round notice", got)
	}
	stats := env.srv.stats()
	if stats.ExecSessions != 1 {
		t.Errorf("exec sessions = %d, want 1 failed md5sum: %q", stats.ExecSessions, stats.Commands)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("dials = %d, want 1", got)
	}
}

func TestDirectSplitFilesMissingCat(t *testing.T) {
	env := newTransferEnv(t)
	env.srv.setExecPath(env.srv.binDir(t, "md5sum", "dd", "stat", "rm")) // no cat
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "out", "big.bin")

	status := &statusRecorder{}
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.Status = status.add
	_, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err == nil {
		t.Fatal("expected merge failure when cat is missing")
	}
	if !errors.Is(err, ErrRemoteCommand) || !errors.Is(err, ErrVerify) {
		t.Errorf("error = %v, want ErrRemoteCommand+ErrVerify", err)
	}
	if !strings.Contains(err.Error(), "merge failed for "+remote) {
		t.Errorf("error = %v, want merge failed message", err)
	}
	// The merge command failed before rm, so both part files remain.
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(remote + suffix); statErr != nil {
			t.Errorf("part file %s should remain after failed merge: %v", remote+suffix, statErr)
		}
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("must not report success: %q", status.messages())
	}
	stats := env.srv.stats()
	// Verification is enabled, so the initial merge (before verification) does
	// not remove the part files.
	wantNoCleanup, _ := splitMergeCommands(remote, 2, "/")
	if got := countCommandsWith(stats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("merge command count = %d, want 1; commands=%q", got, stats.Commands)
	}
	if got := countCommandsWith(stats.Commands, "md5sum "); got != 0 {
		t.Errorf("verification should not run after failed merge: %q", stats.Commands)
	}
	if stats.Connections != 1 || env.conn.dialCount() != 1 {
		t.Errorf("expected one connection; dials=%d stats=%+v", env.conn.dialCount(), stats)
	}
}
