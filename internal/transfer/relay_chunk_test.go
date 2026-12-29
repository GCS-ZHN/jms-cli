//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRelayMultipleFilesParallel(t *testing.T) {
	env := newRelayEnv(t)
	srcDir := filepath.Join(env.srcSrv.root, "batch")
	const nFiles = 6
	files := make(map[string][]byte, nFiles)
	var total int64
	for i := 0; i < nFiles; i++ {
		name := fmt.Sprintf("file-%02d.bin", i)
		content := testContent(300 + i*61)
		writeTestFile(t, filepath.Join(srcDir, name), content)
		files[name] = content
		total += int64(len(content))
	}
	dstDir := filepath.Join(env.dstSrv.root, "relayed")
	status := &statusRecorder{}
	progress := newProgressRecorder()
	summary, err := env.relay(context.Background(), relaySpecOf(srcDir, dstDir), func(o *Options) {
		o.Recursive = true
		o.Workers = 3
		o.Status = status.add
		o.Progress = progress.add
	})
	if err != nil {
		t.Fatalf("parallel relay: %v", err)
	}
	if summary.Files != nFiles || summary.Tasks != nFiles || summary.Workers != 3 || summary.TotalBytes != total {
		t.Errorf("summary = %+v, want files=%d tasks=%d workers=3 bytes=%d", summary, nFiles, nFiles, total)
	}
	for name, want := range files {
		if got := readTestFile(t, filepath.Join(dstDir, name)); !bytes.Equal(got, want) {
			t.Errorf("relayed %s mismatch", name)
		}
	}
	if got := progress.sum(); got != total {
		t.Errorf("progress sum = %d, want %d", got, total)
	}
	if got := status.count("[OK] md5 match:"); got != nFiles {
		t.Errorf("md5 match messages = %d, want %d", got, nFiles)
	}
	status.requireMessage(t, fmt.Sprintf("[OK] Relay complete: %d bytes (%d file(s), 3 workers).", total, nFiles))
	// One connection per endpoint; base client + one worker SFTP channel per
	// file; one md5sum per file on each endpoint.
	srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
	if srcStats.Connections != 1 || srcStats.SFTPSessions != nFiles+1 || srcStats.ExecSessions != nFiles {
		t.Errorf("source stats = %+v, want 1 conn, %d sftp, %d exec", srcStats, nFiles+1, nFiles)
	}
	if dstStats.Connections != 1 || dstStats.SFTPSessions != nFiles+1 || dstStats.ExecSessions != nFiles {
		t.Errorf("destination stats = %+v, want 1 conn, %d sftp, %d exec", dstStats, nFiles+1, nFiles)
	}
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want [src dst]", roles)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayChunkPolicies(t *testing.T) {
	content := testContent(2500)

	setup := func(t *testing.T) (*relayEnv, string, string) {
		t.Helper()
		env := newRelayEnv(t)
		srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
		if err := os.WriteFile(srcRemote, content, 0o644); err != nil {
			t.Fatal(err)
		}
		return env, srcRemote, filepath.Join(env.dstSrv.root, "big.bin")
	}

	t.Run("full_seek_chunks", func(t *testing.T) {
		env, srcRemote, dstRemote := setup(t)
		progress := newProgressRecorder()
		status := &statusRecorder{}
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.Progress = progress.add
			o.Status = status.add
		})
		if err != nil {
			t.Fatalf("chunked relay SEEK: %v", err)
		}
		if summary.Tasks != 2 || summary.Files != 1 || summary.TotalBytes != 2500 {
			t.Errorf("summary = %+v, want 2 tasks", summary)
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Errorf("relayed chunked content mismatch")
		}
		if got := progress.sum(); got != 2500 {
			t.Errorf("progress sum = %d, want 2500", got)
		}
		if progress.has(-1250) {
			t.Errorf("unexpected spot-check rewind on clean relay")
		}
		status.requireMessage(t, "[OK] md5 match: "+dstRemote+" ("+md5Hex(content)+")")
		status.requireMessage(t, "[OK] Relay complete: 2500 bytes (1 file(s), 2 workers).")
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		// Source: base listing client + 2 chunk attempts. Destination: base
		// resolve client + preallocation opener + 2 chunk attempts.
		if srcStats.Connections != 1 || srcStats.SFTPSessions != 3 || srcStats.ExecSessions != 1 {
			t.Errorf("source stats = %+v, want 1 conn, 3 sftp, 1 exec", srcStats)
		}
		if dstStats.Connections != 1 || dstStats.SFTPSessions != 4 || dstStats.ExecSessions != 1 {
			t.Errorf("destination stats = %+v, want 1 conn, 4 sftp, 1 exec", dstStats)
		}
		env.assertEndpointsClosed(t)
	})

	t.Run("files_only_no_chunk", func(t *testing.T) {
		env, srcRemote, dstRemote := setup(t)
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 2
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.Policy = ChunkPolicyFilesOnly
			o.Progress = progress.add
		})
		if err != nil {
			t.Fatalf("FILES_ONLY relay: %v", err)
		}
		if summary.Tasks != 1 || summary.TotalBytes != 2500 {
			t.Errorf("summary = %+v, want 1 task", summary)
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 2500 {
			t.Errorf("progress sum = %d, want 2500", got)
		}
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		if srcStats.SFTPSessions != 2 || dstStats.SFTPSessions != 2 {
			t.Errorf("sftp sessions = src:%d dst:%d, want 2 each (base + whole-file worker)", srcStats.SFTPSessions, dstStats.SFTPSessions)
		}
		env.assertEndpointsClosed(t)
	})

	t.Run("single_worker_no_chunk", func(t *testing.T) {
		env, srcRemote, dstRemote := setup(t)
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 1
			o.ChunkThreshold = 1000
			o.MinChunkSize = 1
			o.Progress = progress.add
		})
		if err != nil {
			t.Fatalf("single-worker relay: %v", err)
		}
		if summary.Tasks != 1 || summary.Workers != 1 {
			t.Errorf("summary = %+v, want 1 task/worker", summary)
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 2500 {
			t.Errorf("progress sum = %d, want 2500", got)
		}
		env.assertEndpointsClosed(t)
	})

	t.Run("chunk_count_can_exceed_workers", func(t *testing.T) {
		env := newRelayEnv(t)
		small := testContent(101)
		srcRemote := filepath.Join(env.srcSrv.root, "small.bin")
		if err := os.WriteFile(srcRemote, small, 0o644); err != nil {
			t.Fatal(err)
		}
		dstRemote := filepath.Join(env.dstSrv.root, "small.bin")
		progress := newProgressRecorder()
		summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
			o.Workers = 4
			o.ChunkThreshold = 10
			o.MinChunkSize = 1
			o.Progress = progress.add
		})
		if err != nil {
			t.Fatalf("101-byte chunked relay: %v", err)
		}
		// chunk_size = 101/4 = 25 -> 5 chunks (0-25, 25-50, 50-75, 75-100, 100-101).
		if summary.Tasks != 5 || summary.Workers != 4 {
			t.Errorf("summary = %+v, want 5 tasks with 4 workers", summary)
		}
		if got := readTestFile(t, dstRemote); !bytes.Equal(got, small) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 101 {
			t.Errorf("progress sum = %d, want 101", got)
		}
		srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
		// Source: base + 5 chunk attempts. Destination: base + prealloc + 5 attempts.
		if srcStats.SFTPSessions != 6 || dstStats.SFTPSessions != 7 {
			t.Errorf("sftp sessions = src:%d dst:%d, want 6/7", srcStats.SFTPSessions, dstStats.SFTPSessions)
		}
		env.assertEndpointsClosed(t)
	})
}

func TestRelaySplitFiles(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(2500)
	srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "out", "big.bin")

	status := &statusRecorder{}
	progress := newProgressRecorder()
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Workers = 2
		o.ChunkThreshold = 1000
		o.MinChunkSize = 1
		o.SplitPolicy = ChunkSplitFiles
		o.Status = status.add
		o.Progress = progress.add
	})
	if err != nil {
		t.Fatalf("split-files relay: %v", err)
	}
	if summary.Tasks != 2 || summary.Files != 1 || summary.TotalBytes != 2500 {
		t.Errorf("summary = %+v, want 2 tasks", summary)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("merged destination content mismatch")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dstRemote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("destination part file leaked after successful relay: %s", dstRemote+suffix)
		}
		if _, statErr := os.Stat(srcRemote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("source should never have part files: %s", srcRemote+suffix)
		}
	}
	if got := progress.sum(); got != 2500 {
		t.Errorf("progress sum = %d, want 2500", got)
	}
	status.requireMessage(t, "[OK] md5 match: "+dstRemote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Relay complete: 2500 bytes (1 file(s), 2 workers).")
	if status.count("[FAIL]") != 0 || status.count("[retry]") != 0 {
		t.Errorf("clean split relay should not report failures: %q", status.messages())
	}

	srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
	// Merge and cleanup run on the destination connection only.
	wantNoCleanup, wantCleanup := splitMergeCommands(dstRemote, 2, "/")
	if got := countCommandsWith(dstStats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("destination initial merge count = %d, want 1; commands=%q", got, dstStats.Commands)
	}
	if got := countCommandsWith(dstStats.Commands, wantCleanup); got != 1 {
		t.Errorf("destination cleanup merge count = %d, want 1; commands=%q", got, dstStats.Commands)
	}
	if got := countCommandsWith(srcStats.Commands, "cat "); got != 0 {
		t.Errorf("source endpoint must not run merge commands: %q", srcStats.Commands)
	}
	requireCommandWith(t, srcStats.Commands, "md5sum "+shellQuote(srcRemote))
	requireCommandWith(t, dstStats.Commands, "md5sum "+shellQuote(dstRemote))
	// Source: base listing + 2 chunk reads. Destination: base resolve + 2 part
	// writes + 2 out-of-band part spot-check reopens.
	if srcStats.Connections != 1 || srcStats.SFTPSessions != 3 || srcStats.ExecSessions != 1 {
		t.Errorf("source stats = %+v, want 1 conn, 3 sftp, 1 exec", srcStats)
	}
	if dstStats.Connections != 1 || dstStats.SFTPSessions != 5 || dstStats.ExecSessions != 3 {
		t.Errorf("destination stats = %+v, want 1 conn, 5 sftp, 3 exec", dstStats)
	}
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want [src dst]", roles)
	}
	env.assertEndpointsClosed(t)
}

func TestRelaySplitFilesNoVerifyCleansUp(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(2500)
	srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "out", "big.bin")

	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Workers = 2
		o.ChunkThreshold = 1000
		o.MinChunkSize = 1
		o.SplitPolicy = ChunkSplitFiles
		o.NoVerify = true
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("split-files no-verify relay: %v", err)
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2500 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("merged destination content mismatch")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dstRemote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("destination part file leaked after successful no-verify relay: %s", dstRemote+suffix)
		}
	}
	want := []string{"[OK] Relay complete: 2500 bytes (1 file(s), 2 workers)."}
	if got := status.messages(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("status = %q, want %q", got, want)
	}
	srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
	_, wantCleanup := splitMergeCommands(dstRemote, 2, "/")
	if got := countCommandsWith(dstStats.Commands, wantCleanup); got != 1 {
		t.Errorf("destination cleanup merge count = %d, want 1; commands=%q", got, dstStats.Commands)
	}
	if got := countCommandsWith(srcStats.Commands, "md5sum "); got != 0 {
		t.Errorf("no-verify relay must not run source md5sum: %q", srcStats.Commands)
	}
	if got := countCommandsWith(dstStats.Commands, "md5sum "); got != 0 {
		t.Errorf("no-verify relay must not run destination md5sum: %q", dstStats.Commands)
	}
	if srcStats.ExecSessions != 0 || dstStats.ExecSessions != 1 {
		t.Errorf("exec sessions = src:%d dst:%d, want 0/1 (merge only)", srcStats.ExecSessions, dstStats.ExecSessions)
	}
	env.assertEndpointsClosed(t)
}

func TestRelaySplitFilesChroot(t *testing.T) {
	// Relative paths on both endpoints with chroot "./": source md5sum, merge
	// cat/stat/rm and destination md5sum all use translated paths in their
	// respective endpoint's exec working directory.
	env := newRelayEnv(t)
	content := testContent(2000)
	writeTestFile(t, filepath.Join(env.srcSrv.root, "data", "big.bin"), content)

	summary, err := env.relay(context.Background(), relaySpecOf("data/big.bin", "out/big.bin"), func(o *Options) {
		o.Workers = 2
		o.ChunkThreshold = 1000
		o.MinChunkSize = 1
		o.SplitPolicy = ChunkSplitFiles
		o.Chroot = "./"
	})
	if err != nil {
		t.Fatalf("chroot split relay: %v", err)
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	dstTarget := filepath.Join(env.dstSrv.root, "out", "big.bin")
	if got := readTestFile(t, dstTarget); !bytes.Equal(got, content) {
		t.Fatalf("merged destination mismatch under chroot")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dstTarget + suffix); !os.IsNotExist(statErr) {
			t.Errorf("part file leaked under chroot: %s", dstTarget+suffix)
		}
	}
	srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
	requireCommandWith(t, srcStats.Commands, "md5sum ./data/big.bin")
	requireCommandWith(t, dstStats.Commands, "md5sum ./out/big.bin")
	wantNoCleanup, wantCleanup := splitMergeCommands("out/big.bin", 2, "./")
	if got := countCommandsWith(dstStats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("chrooted initial merge count = %d, want 1; commands=%q", got, dstStats.Commands)
	}
	if got := countCommandsWith(dstStats.Commands, wantCleanup); got != 1 {
		t.Errorf("chrooted cleanup merge count = %d, want 1; commands=%q", got, dstStats.Commands)
	}
	if got := countCommandsWith(srcStats.Commands, "cat "); got != 0 {
		t.Errorf("source endpoint must not run merge commands: %q", srcStats.Commands)
	}
	env.assertEndpointsClosed(t)
}
