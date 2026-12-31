//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectUploadParallelMultipleFiles(t *testing.T) {
	env := newTransferEnv(t)
	localDir := t.TempDir()
	const nFiles = 8
	files := make(map[string][]byte, nFiles)
	var total int64
	for i := 0; i < nFiles; i++ {
		name := fmt.Sprintf("file-%02d.bin", i)
		content := testContent(100 + i*37)
		writeTestFile(t, filepath.Join(localDir, name), content)
		files[name] = content
		total += int64(len(content))
	}
	remoteDir := filepath.Join(env.root, "batch")
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 4
	opts.Recursive = true
	opts.Progress = progress.add
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(localDir, remoteDir), opts)
	if err != nil {
		t.Fatalf("parallel upload: %v", err)
	}
	if summary.Files != nFiles || summary.Tasks != nFiles || summary.Workers != 4 || summary.TotalBytes != total {
		t.Errorf("summary = %+v, want files=%d tasks=%d workers=4 bytes=%d", summary, nFiles, nFiles, total)
	}
	for name, want := range files {
		if got := readTestFile(t, filepath.Join(remoteDir, name)); !bytes.Equal(got, want) {
			t.Errorf("uploaded %s mismatch", name)
		}
	}
	if got := progress.sum(); got != total {
		t.Errorf("progress sum = %d, want %d", got, total)
	}
	if got := status.count("[OK] md5 match:"); got != nFiles {
		t.Errorf("md5 match messages = %d, want %d", got, nFiles)
	}
	status.requireMessage(t, fmt.Sprintf("[OK] Upload complete: %d bytes (%d file(s), 4 workers).", total, nFiles))
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	stats := env.srv.stats()
	if stats.Connections != 1 {
		t.Errorf("SSH connections = %d, want 1", stats.Connections)
	}
	// Base client + one worker SFTP channel per file attempt.
	if stats.SFTPSessions != nFiles+1 {
		t.Errorf("SFTP sessions = %d, want %d (shared SSH connection)", stats.SFTPSessions, nFiles+1)
	}
	if stats.ExecSessions != nFiles {
		t.Errorf("exec sessions = %d, want %d md5sum calls", stats.ExecSessions, nFiles)
	}
}

func TestDirectDownloadMultipleFilesParallel(t *testing.T) {
	env := newTransferEnv(t)
	remoteDir := filepath.Join(env.root, "batch-in")
	const nFiles = 5
	files := make(map[string][]byte, nFiles)
	var total int64
	for i := 0; i < nFiles; i++ {
		name := fmt.Sprintf("in-%02d.bin", i)
		var content []byte
		if i != 1 { // include an empty file
			content = testContent(150 + i*53)
		}
		writeTestFile(t, filepath.Join(remoteDir, name), content)
		files[name] = content
		total += int64(len(content))
	}
	localDir := filepath.Join(t.TempDir(), "downloaded")
	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 3
	opts.Recursive = true
	opts.Progress = progress.add
	opts.Status = status.add
	summary, err := env.directDownload(context.Background(), downloadSpec(remoteDir, localDir+"/"), opts)
	if err != nil {
		t.Fatalf("parallel download: %v", err)
	}
	if summary.Files != nFiles || summary.Tasks != nFiles || summary.Workers != 3 || summary.TotalBytes != total {
		t.Errorf("summary = %+v, want files=%d tasks=%d workers=3 bytes=%d", summary, nFiles, nFiles, total)
	}
	for name, want := range files {
		if got := readTestFile(t, filepath.Join(localDir, name)); !bytes.Equal(got, want) {
			t.Errorf("downloaded %s mismatch (got %d bytes want %d)", name, len(got), len(want))
		}
	}
	if got := progress.sum(); got != total {
		t.Errorf("progress sum = %d, want %d", got, total)
	}
	if got := status.count("[OK] md5 match:"); got != nFiles {
		t.Errorf("md5 match messages = %d, want %d", got, nFiles)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	stats := env.srv.stats()
	if stats.Connections != 1 {
		t.Errorf("SSH connections = %d, want 1", stats.Connections)
	}
	// Base listing client + one source SFTP client per file.
	if stats.SFTPSessions != nFiles+1 {
		t.Errorf("SFTP sessions = %d, want %d", stats.SFTPSessions, nFiles+1)
	}
	if stats.ExecSessions != nFiles {
		t.Errorf("exec sessions = %d, want %d md5sum calls", stats.ExecSessions, nFiles)
	}
}

func TestDirectUploadChunkPolicies(t *testing.T) {
	content := testContent(2500)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)

	base := func(env *transferEnv, remote string) Options {
		opts := env.opts()
		opts.Workers = 2
		opts.ChunkThreshold = 1000
		opts.MinChunkSize = 1
		_ = remote
		return opts
	}

	t.Run("full_seek_chunks", func(t *testing.T) {
		env := newTransferEnv(t)
		remote := filepath.Join(env.root, "big.bin")
		progress := newProgressRecorder()
		status := &statusRecorder{}
		opts := base(env, remote)
		opts.Progress = progress.add
		opts.Status = status.add
		summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
		if err != nil {
			t.Fatalf("chunked SEEK upload: %v", err)
		}
		if summary.Tasks != 2 || summary.Files != 1 || summary.TotalBytes != int64(len(content)) {
			t.Errorf("summary = %+v, want 2 tasks", summary)
		}
		if got := readTestFile(t, remote); !bytes.Equal(got, content) {
			t.Errorf("chunked destination mismatch")
		}
		if got := progress.sum(); got != int64(len(content)) {
			t.Errorf("progress sum = %d, want %d", got, len(content))
		}
		// Spot checks on chunked SEEK run on the shared r+b handle; no extra
		// writes should happen for clean data.
		if progress.has(-1250) {
			t.Errorf("unexpected spot-check rewind on clean transfer")
		}
		stats := env.srv.stats()
		// base client + preallocation opener + 2 chunk attempts.
		if stats.SFTPSessions != 4 {
			t.Errorf("SFTP sessions = %d, want 4", stats.SFTPSessions)
		}
		if stats.ExecSessions != 1 {
			t.Errorf("exec sessions = %d, want 1 md5sum", stats.ExecSessions)
		}
		status.requireMessage(t, "[OK] md5 match: "+remote+" ("+md5Hex(content)+")")
		status.requireMessage(t, "[OK] Upload complete: 2500 bytes (1 file(s), 2 workers).")
	})

	t.Run("files_only_no_chunk", func(t *testing.T) {
		env := newTransferEnv(t)
		remote := filepath.Join(env.root, "big.bin")
		progress := newProgressRecorder()
		opts := base(env, remote)
		opts.Policy = ChunkPolicyFilesOnly
		opts.Progress = progress.add
		summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
		if err != nil {
			t.Fatalf("FILES_ONLY upload: %v", err)
		}
		if summary.Tasks != 1 || summary.TotalBytes != 2500 {
			t.Errorf("summary = %+v, want 1 task", summary)
		}
		if got := readTestFile(t, remote); !bytes.Equal(got, content) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 2500 {
			t.Errorf("progress sum = %d, want 2500", got)
		}
		// base client + one whole-file worker opener (no preallocation).
		if stats := env.srv.stats(); stats.SFTPSessions != 2 {
			t.Errorf("SFTP sessions = %d, want 2", stats.SFTPSessions)
		}
	})

	t.Run("single_worker_no_chunk", func(t *testing.T) {
		env := newTransferEnv(t)
		remote := filepath.Join(env.root, "big.bin")
		progress := newProgressRecorder()
		opts := base(env, remote)
		opts.Workers = 1
		opts.Progress = progress.add
		summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
		if err != nil {
			t.Fatalf("single-worker upload: %v", err)
		}
		if summary.Tasks != 1 || summary.Workers != 1 {
			t.Errorf("summary = %+v, want 1 task/worker", summary)
		}
		if got := readTestFile(t, remote); !bytes.Equal(got, content) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 2500 {
			t.Errorf("progress sum = %d, want 2500", got)
		}
	})

	t.Run("chunk_count_can_exceed_workers", func(t *testing.T) {
		env := newTransferEnv(t)
		small := testContent(101)
		smallSrc := filepath.Join(t.TempDir(), "small.bin")
		writeTestFile(t, smallSrc, small)
		remote := filepath.Join(env.root, "small.bin")
		progress := newProgressRecorder()
		opts := env.opts()
		opts.Workers = 4
		opts.ChunkThreshold = 10
		opts.MinChunkSize = 1
		opts.Progress = progress.add
		summary, err := env.directUpload(context.Background(), uploadSpec(smallSrc, remote), opts)
		if err != nil {
			t.Fatalf("101-byte chunked upload: %v", err)
		}
		// chunk_size = 101/4 = 25 -> 5 chunks (0-25, 25-50, 50-75, 75-100, 100-101).
		if summary.Tasks != 5 || summary.Workers != 4 {
			t.Errorf("summary = %+v, want 5 tasks with 4 workers", summary)
		}
		if got := readTestFile(t, remote); !bytes.Equal(got, small) {
			t.Errorf("content mismatch")
		}
		if got := progress.sum(); got != 101 {
			t.Errorf("progress sum = %d, want 101", got)
		}
	})
}

func TestDirectDownloadChunkedForcesSeek(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(5000)
	remote := filepath.Join(env.root, "big.bin")
	writeTestFile(t, remote, content)
	localDir := t.TempDir()
	local := filepath.Join(localDir, "big.bin")

	progress := newProgressRecorder()
	status := &statusRecorder{}
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles // ignored for download; SEEK is forced
	opts.Progress = progress.add
	opts.Status = status.add
	summary, err := env.directDownload(context.Background(), downloadSpec(remote, local), opts)
	if err != nil {
		t.Fatalf("chunked download: %v", err)
	}
	if summary.Tasks != 2 || summary.TotalBytes != int64(len(content)) {
		t.Errorf("summary = %+v, want 2 tasks and %d bytes", summary, len(content))
	}
	if got := readTestFile(t, local); !bytes.Equal(got, content) {
		t.Errorf("chunked download mismatch")
	}
	if got := progress.sum(); got != int64(len(content)) {
		t.Errorf("progress sum = %d, want %d", got, len(content))
	}
	// SPLIT_FILES is meaningless for downloads: no local part files.
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(local + suffix); !os.IsNotExist(err) {
			t.Errorf("download created local part file %s", local+suffix)
		}
	}
	stats := env.srv.stats()
	// Base listing client + 2 source chunk attempts.
	if stats.SFTPSessions != 3 {
		t.Errorf("SFTP sessions = %d, want 3", stats.SFTPSessions)
	}
	if stats.ExecSessions != 1 {
		t.Errorf("exec sessions = %d, want 1 md5sum", stats.ExecSessions)
	}
	status.requireMessage(t, "[OK] md5 match: "+local+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Download complete: 5000 bytes (1 file(s), 2 workers).")
}

func splitMergeCommands(target string, nParts int, chroot string) (noCleanup, cleanup string) {
	quoted := make([]string, 0, nParts)
	for i := 0; i < nParts; i++ {
		quoted = append(quoted, shellQuote(TranslateRemotePath(chroot, fmt.Sprintf("%s.part%04d", target, i))))
	}
	parts := strings.Join(quoted, " ")
	targetQ := shellQuote(TranslateRemotePath(chroot, target))
	base := fmt.Sprintf("cat %s > %s && stat -c %%s %s", parts, targetQ, targetQ)
	noCleanup = base + " && echo __MERGE_OK__"
	cleanup = base + " && rm -f " + parts + " && echo __MERGE_OK__"
	return noCleanup, cleanup
}

func TestDirectUploadSplitFiles(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2500)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "out", "big.bin")

	status := &statusRecorder{}
	progress := newProgressRecorder()
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.Status = status.add
	opts.Progress = progress.add
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("split-files upload: %v", err)
	}
	if summary.Tasks != 2 || summary.Files != 1 || summary.TotalBytes != int64(len(content)) {
		t.Errorf("summary = %+v, want 2 tasks", summary)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("merged destination mismatch")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(remote + suffix); !os.IsNotExist(err) {
			t.Errorf("part file leaked after successful verify+cleanup: %s", remote+suffix)
		}
	}
	if got := progress.sum(); got != int64(len(content)) {
		t.Errorf("progress sum = %d, want %d", got, len(content))
	}
	status.requireMessage(t, "[OK] md5 match: "+remote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Upload complete: 2500 bytes (1 file(s), 2 workers).")
	if status.count("[FAIL]") != 0 || status.count("[retry]") != 0 {
		t.Errorf("clean split upload should not report failures: %q", status.messages())
	}

	stats := env.srv.stats()
	wantNoCleanup, wantCleanup := splitMergeCommands(remote, 2, "/")
	if got := countCommandsWith(stats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("initial merge command count = %d, want 1; commands=%q", got, stats.Commands)
	}
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("cleanup merge command count = %d, want 1; commands=%q", got, stats.Commands)
	}
	firstCleanup := -1
	firstPlain := -1
	for i, cmd := range stats.Commands {
		if cmd == wantNoCleanup && firstPlain < 0 {
			firstPlain = i
		}
		if cmd == wantCleanup && firstCleanup < 0 {
			firstCleanup = i
		}
	}
	if firstPlain < 0 || firstCleanup < 0 || firstPlain > firstCleanup {
		t.Errorf("expected initial merge before verify and cleanup merge after; commands=%q", stats.Commands)
	}
	// base client + per-part write + per-part out-of-band spot-check reopen.
	if stats.SFTPSessions != 5 {
		t.Errorf("SFTP sessions = %d, want 5", stats.SFTPSessions)
	}
	// initial merge + md5sum + cleanup merge.
	if stats.ExecSessions != 3 {
		t.Errorf("exec sessions = %d, want 3: %q", stats.ExecSessions, stats.Commands)
	}
}

func TestDirectUploadSplitFilesNoVerifyCleansUp(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(2500)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "out", "big.bin")

	status := &statusRecorder{}
	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.NoVerify = true
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("split-files no-verify upload: %v", err)
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2500 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("merged destination mismatch")
	}
	// No temporary part files may remain after a successful transfer, even
	// with verification disabled.
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(remote + suffix); !os.IsNotExist(err) {
			t.Errorf("part file leaked after successful no-verify transfer: %s", remote+suffix)
		}
	}
	want := []string{"[OK] Upload complete: 2500 bytes (1 file(s), 2 workers)."}
	if got := status.messages(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("no-verify split status = %q, want %q", got, want)
	}
	stats := env.srv.stats()
	_, wantCleanup := splitMergeCommands(remote, 2, "/")
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("cleanup merge command count = %d, want 1; commands=%q", got, stats.Commands)
	}
	if got := countCommandsWith(stats.Commands, "md5sum "); got != 0 {
		t.Errorf("no-verify should not run md5sum; commands=%q", stats.Commands)
	}
	// Only the merge command runs: cat + stat + rm in one shell command.
	if stats.ExecSessions != 1 {
		t.Errorf("exec sessions = %d, want 1 merge command: %q", stats.ExecSessions, stats.Commands)
	}
}

func TestDirectUploadSplitFilesChrootTranslation(t *testing.T) {
	// Relative SFTP paths under the server working dir + chroot "./" exercise
	// merge path translation for both the cat parts, stat target and rm.
	srv := newTestSSHServer(t)
	env := &transferEnv{srv: srv, conn: &testServerConnector{srv: srv}, root: srv.root}
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remoteRel := "out/big.bin"

	opts := env.opts()
	opts.Workers = 2
	opts.ChunkThreshold = 1000
	opts.MinChunkSize = 1
	opts.SplitPolicy = ChunkSplitFiles
	opts.Chroot = "./"
	if _, err := env.directUpload(context.Background(), uploadSpec(src, remoteRel), opts); err != nil {
		t.Fatalf("split-files chroot upload: %v", err)
	}
	target := filepath.Join(env.root, "out", "big.bin")
	if got := readTestFile(t, target); !bytes.Equal(got, content) {
		t.Fatalf("merged destination mismatch under chroot")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, err := os.Stat(target + suffix); !os.IsNotExist(err) {
			t.Errorf("part file leaked under chroot: %s", target+suffix)
		}
	}
	stats := env.srv.stats()
	wantNoCleanup, wantCleanup := splitMergeCommands(remoteRel, 2, "./")
	if got := countCommandsWith(stats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("chrooted initial merge count = %d, want 1; commands=%q", got, stats.Commands)
	}
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("chrooted cleanup merge count = %d, want 1; commands=%q", got, stats.Commands)
	}
	requireCommandWith(t, stats.Commands, "md5sum ./out/big.bin")
}

func TestDirectDownloadChrootTranslation(t *testing.T) {
	// Absolute chroot: SFTP paths are relative to the server working dir, but
	// SSH exec runs in an unrelated directory and must be given the real path.
	root := t.TempDir()
	otherExecDir := t.TempDir()
	srv := newTestSSHServer(t, withSFTPWorkDir(root), withExecDir(otherExecDir))
	env := &transferEnv{srv: srv, conn: &testServerConnector{srv: srv}, root: root}
	content := testContent(1200)
	writeTestFile(t, filepath.Join(root, "sub", "in.bin"), content)
	local := filepath.Join(t.TempDir(), "in.bin")

	status := &statusRecorder{}
	opts := env.opts()
	opts.Chroot = root
	opts.Status = status.add
	if _, err := env.directDownload(context.Background(), downloadSpec("sub/in.bin", local), opts); err != nil {
		t.Fatalf("download with absolute chroot: %v", err)
	}
	if got := readTestFile(t, local); !bytes.Equal(got, content) {
		t.Errorf("downloaded content mismatch under chroot")
	}
	stats := env.srv.stats()
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(root+"/sub/in.bin"))
	status.requireMessage(t, "[OK] md5 match: "+local+" ("+md5Hex(content)+")")
}
