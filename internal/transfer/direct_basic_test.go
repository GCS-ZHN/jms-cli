//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectUploadSingleFile(t *testing.T) {
	env := newTransferEnv(t)
	localDir := t.TempDir()
	src := filepath.Join(localDir, "report.pdf")
	content := testContent(4096)
	writeTestFile(t, src, content)
	// Nested remote parent does not exist: MkdirAll must create it.
	remote := filepath.Join(env.root, "srv", "tmp", "report.pdf")

	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("Direct upload: %v", err)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("uploaded content mismatch: got %d bytes want %d", len(got), len(content))
	}
	wantSummary := Summary{Direction: "upload", Files: 1, Tasks: 1, Workers: DefaultWorkers, TotalBytes: int64(len(content))}
	if summary != wantSummary {
		t.Errorf("summary = %+v, want %+v", summary, wantSummary)
	}

	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[OK] md5 match: " + remote + " (" + md5Hex(content) + ")",
		"[OK] Upload complete: 4096 bytes (1 file(s), 4 workers).",
	}
	if got := status.messages(); len(got) != len(wantStatus) {
		t.Fatalf("status messages = %q, want %q", got, wantStatus)
	} else {
		for i := range wantStatus {
			if got[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, got[i], wantStatus[i])
			}
		}
	}

	// One connector call, one token/SSH connection; base client + one worker
	// SFTP channel share it; md5sum runs as an exec channel on the same conn.
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	stats := env.srv.stats()
	if stats.Connections != 1 {
		t.Errorf("SSH connections = %d, want 1", stats.Connections)
	}
	if stats.SFTPSessions != 2 {
		t.Errorf("SFTP sessions = %d, want 2 (base client + one worker attempt)", stats.SFTPSessions)
	}
	if stats.ExecSessions != 1 {
		t.Errorf("exec sessions = %d, want 1 (remote md5sum)", stats.ExecSessions)
	}
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(TranslateRemotePath("", remote)))
}

func TestDirectUploadEmptyFile(t *testing.T) {
	env := newTransferEnv(t)
	src := filepath.Join(t.TempDir(), "empty.bin")
	writeTestFile(t, src, nil)
	remote := filepath.Join(env.root, "e.bin")
	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("Direct upload empty: %v", err)
	}
	if got := readTestFile(t, remote); len(got) != 0 {
		t.Errorf("remote empty file has %d bytes", len(got))
	}
	if summary.TotalBytes != 0 || summary.Files != 1 || summary.Tasks != 1 {
		t.Errorf("summary = %+v", summary)
	}
	const emptyMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	status.requireMessage(t, "[OK] md5 match: "+remote+" ("+emptyMD5+")")
	status.requireMessage(t, "[OK] Upload complete: 0 bytes (1 file(s), 4 workers).")
}

func TestDirectUploadCPSemantics(t *testing.T) {
	env := newTransferEnv(t)
	localDir := t.TempDir()
	src := filepath.Join(localDir, "data.bin")
	content := testContent(500)
	writeTestFile(t, src, content)

	remoteDir := filepath.Join(env.root, "existing")
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Existing remote directory without trailing slash: basename goes inside.
	opts := env.opts()
	if _, err := env.directUpload(context.Background(), uploadSpec(src, remoteDir), opts); err != nil {
		t.Fatalf("upload into dir: %v", err)
	}
	inside := filepath.Join(remoteDir, "data.bin")
	if got := readTestFile(t, inside); !bytes.Equal(got, content) {
		t.Errorf("file not placed inside existing remote dir")
	}

	// Trailing slash behaves the same and overwrites the existing file.
	updated := testContent(777)
	writeTestFile(t, src, updated)
	if _, err := env.directUpload(context.Background(), uploadSpec(src, remoteDir+"/"), opts); err != nil {
		t.Fatalf("upload into dir with slash: %v", err)
	}
	if got := readTestFile(t, inside); !bytes.Equal(got, updated) {
		t.Errorf("overwrite via trailing-slash dir failed")
	}

	// Existing remote *file* path is overwritten verbatim.
	existingFile := filepath.Join(env.root, "existing.txt")
	writeTestFile(t, existingFile, []byte("old"))
	if _, err := env.directUpload(context.Background(), uploadSpec(src, existingFile), opts); err != nil {
		t.Fatalf("overwrite remote file: %v", err)
	}
	if got := readTestFile(t, existingFile); !bytes.Equal(got, updated) {
		t.Errorf("existing remote file not overwritten verbatim")
	}
}

func TestDirectDownloadSingleFile(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(4096)
	remote := filepath.Join(env.root, "data", "out.csv")
	writeTestFile(t, remote, content)

	// Existing local directory with trailing slash receives the basename.
	localDir := t.TempDir()
	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	summary, err := env.directDownload(context.Background(), downloadSpec(remote, localDir+"/"), opts)
	if err != nil {
		t.Fatalf("Direct download: %v", err)
	}
	local := filepath.Join(localDir, "out.csv")
	if got := readTestFile(t, local); !bytes.Equal(got, content) {
		t.Fatalf("downloaded content mismatch")
	}
	wantSummary := Summary{Direction: "download", Files: 1, Tasks: 1, Workers: DefaultWorkers, TotalBytes: int64(len(content))}
	if summary != wantSummary {
		t.Errorf("summary = %+v, want %+v", summary, wantSummary)
	}
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[OK] md5 match: " + local + " (" + md5Hex(content) + ")",
		"[OK] Download complete: 4096 bytes (1 file(s), 4 workers).",
	}
	if got := status.messages(); len(got) != len(wantStatus) {
		t.Fatalf("status messages = %q, want %q", got, wantStatus)
	} else {
		for i := range wantStatus {
			if got[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, got[i], wantStatus[i])
			}
		}
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1", got)
	}
	stats := env.srv.stats()
	if stats.Connections != 1 || stats.SFTPSessions != 2 || stats.ExecSessions != 1 {
		t.Errorf("stats = %+v, want 1 conn, 2 sftp sessions, 1 exec", stats)
	}
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(TranslateRemotePath("", remote)))
}

func TestDirectDownloadToNewPathWithParents(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(123)
	remote := filepath.Join(env.root, "in.bin")
	writeTestFile(t, remote, content)

	dst := filepath.Join(t.TempDir(), "nested", "deep", "out.bin")
	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	if _, err := env.directDownload(context.Background(), downloadSpec(remote, dst), opts); err != nil {
		t.Fatalf("download to new nested path: %v", err)
	}
	if got := readTestFile(t, dst); !bytes.Equal(got, content) {
		t.Errorf("downloaded content mismatch at new path")
	}
	status.requireMessage(t, "[OK] md5 match: "+dst+" ("+md5Hex(content)+")")

	// Existing local file path is overwritten verbatim.
	dst2 := filepath.Join(t.TempDir(), "plain.bin")
	writeTestFile(t, dst2, []byte("old"))
	if _, err := env.directDownload(context.Background(), downloadSpec(remote, dst2), env.opts()); err != nil {
		t.Fatalf("overwrite local file: %v", err)
	}
	if got := readTestFile(t, dst2); !bytes.Equal(got, content) {
		t.Errorf("existing local file not overwritten verbatim")
	}
}

func TestDirectDownloadEmptyFile(t *testing.T) {
	env := newTransferEnv(t)
	remote := filepath.Join(env.root, "empty.bin")
	writeTestFile(t, remote, nil)
	dst := filepath.Join(t.TempDir(), "empty.bin")
	status := &statusRecorder{}
	opts := env.opts()
	opts.Status = status.add
	summary, err := env.directDownload(context.Background(), downloadSpec(remote, dst), opts)
	if err != nil {
		t.Fatalf("download empty: %v", err)
	}
	if info, err := os.Stat(dst); err != nil || info.Size() != 0 {
		t.Errorf("local empty file = %v, %v", info, err)
	}
	if summary.TotalBytes != 0 || summary.Files != 1 || summary.Tasks != 1 {
		t.Errorf("summary = %+v", summary)
	}
	const emptyMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	status.requireMessage(t, "[OK] md5 match: "+dst+" ("+emptyMD5+")")
}

func makeLocalTree(t *testing.T, root string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "a.txt"), []byte("aaa"))
	writeTestFile(t, filepath.Join(root, ".hidden"), []byte("h"))
	writeTestFile(t, filepath.Join(root, "sub", "b.txt"), []byte("bbbbb"))
	writeTestFile(t, filepath.Join(root, "sub", ".h2"), []byte("x"))
	writeTestFile(t, filepath.Join(root, ".hdir", "c.txt"), []byte("cc"))
	if err := os.MkdirAll(filepath.Join(root, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDirectRecursiveUploadAndSkipHidden(t *testing.T) {
	env := newTransferEnv(t)
	localRoot := t.TempDir()
	makeLocalTree(t, localRoot)

	remoteBase := filepath.Join(env.root, "uploaded")
	opts := env.opts()
	opts.Recursive = true
	summary, err := env.directUpload(context.Background(), uploadSpec(localRoot, remoteBase+"/"), opts)
	if err != nil {
		t.Fatalf("recursive upload: %v", err)
	}
	if summary.Files != 5 || summary.Tasks != 5 {
		t.Errorf("summary = %+v, want 5 files/tasks", summary)
	}
	checks := map[string]string{
		"a.txt":       "aaa",
		".hidden":     "h",
		"sub/b.txt":   "bbbbb",
		"sub/.h2":     "x",
		".hdir/c.txt": "cc",
	}
	for rel, want := range checks {
		if got := readTestFile(t, filepath.Join(remoteBase, rel)); string(got) != want {
			t.Errorf("uploaded %s = %q, want %q", rel, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(remoteBase, "emptydir")); !os.IsNotExist(err) {
		t.Errorf("empty local directory should not create a remote directory")
	}

	// skipHidden skips hidden files and hidden directories at every level.
	remoteVisible := filepath.Join(env.root, "uploaded-visible")
	status := &statusRecorder{}
	opts = env.opts()
	opts.Recursive = true
	opts.SkipHidden = true
	opts.Status = status.add
	summary, err = env.directUpload(context.Background(), uploadSpec(localRoot, remoteVisible), opts)
	if err != nil {
		t.Fatalf("recursive upload skip hidden: %v", err)
	}
	if summary.Files != 2 {
		t.Errorf("visible files = %d, want 2", summary.Files)
	}
	for _, rel := range []string{"a.txt", "sub/b.txt"} {
		if _, err := os.Stat(filepath.Join(remoteVisible, rel)); err != nil {
			t.Errorf("expected visible file %s: %v", rel, err)
		}
	}
	for _, rel := range []string{".hidden", "sub/.h2", ".hdir/c.txt", ".hdir"} {
		if _, err := os.Stat(filepath.Join(remoteVisible, rel)); !os.IsNotExist(err) {
			t.Errorf("hidden path %s should not be uploaded", rel)
		}
	}
	if got := env.conn.dialCount(); got != 2 {
		t.Errorf("connector dials = %d, want 2 (one per transfer)", got)
	}
	if stats := env.srv.stats(); stats.Connections != 2 {
		t.Errorf("SSH connections = %d, want 2 (one per transfer)", stats.Connections)
	}
}

func TestDirectRecursiveDownloadAndSkipHidden(t *testing.T) {
	env := newTransferEnv(t)
	remoteRoot := filepath.Join(env.root, "rsrc")
	makeLocalTree(t, remoteRoot)

	// Trailing slash on a remote directory is accepted.
	localBase := filepath.Join(t.TempDir(), "out")
	status := &statusRecorder{}
	opts := env.opts()
	opts.Recursive = true
	opts.SkipHidden = true
	opts.Status = status.add
	summary, err := env.directDownload(context.Background(), downloadSpec(remoteRoot+"/", localBase), opts)
	if err != nil {
		t.Fatalf("recursive download: %v", err)
	}
	if summary.Files != 2 || summary.Tasks != 2 {
		t.Errorf("summary = %+v, want 2 visible files", summary)
	}
	for rel, want := range map[string]string{"a.txt": "aaa", "sub/b.txt": "bbbbb"} {
		if got := readTestFile(t, filepath.Join(localBase, filepath.FromSlash(rel))); string(got) != want {
			t.Errorf("downloaded %s = %q, want %q", rel, got, want)
		}
	}
	for _, rel := range []string{".hidden", "sub/.h2", ".hdir/c.txt"} {
		if _, err := os.Stat(filepath.Join(localBase, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("hidden path %s should not be downloaded", rel)
		}
	}
	status.requireMessage(t, "[OK] Download complete:")

	// Without skipHidden all files (including hidden) are downloaded.
	localAll := filepath.Join(t.TempDir(), "all")
	opts = env.opts()
	opts.Recursive = true
	if _, err := env.directDownload(context.Background(), downloadSpec(remoteRoot, localAll), opts); err != nil {
		t.Fatalf("recursive download all: %v", err)
	}
	for rel, want := range map[string]string{
		"a.txt": "aaa", ".hidden": "h", "sub/b.txt": "bbbbb", "sub/.h2": "x", ".hdir/c.txt": "cc",
	} {
		if got := readTestFile(t, filepath.Join(localAll, filepath.FromSlash(rel))); string(got) != want {
			t.Errorf("downloaded %s = %q, want %q", rel, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(localAll, "emptydir")); !os.IsNotExist(err) {
		t.Errorf("empty remote directory should not create a local directory")
	}
}

func TestDirectDirectoryWithoutRecursive(t *testing.T) {
	env := newTransferEnv(t)
	localDir := t.TempDir()
	writeTestFile(t, filepath.Join(localDir, "a.txt"), []byte("a"))
	remoteTarget := filepath.Join(env.root, "out.bin")

	_, err := env.directUpload(context.Background(), uploadSpec(localDir, remoteTarget), env.opts())
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("upload dir error = %v, want ErrInvalidOption", err)
	}
	if err == nil || !strings.Contains(err.Error(), "is a directory. Use -R to transfer recursively") {
		t.Errorf("upload dir message = %v", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("directory-without-R upload should not connect; dials = %d", got)
	}

	remoteDir := filepath.Join(env.root, "rdir")
	writeTestFile(t, filepath.Join(remoteDir, "a.txt"), []byte("a"))
	localTarget := filepath.Join(t.TempDir(), "out")
	_, err = env.directDownload(context.Background(), downloadSpec(remoteDir, localTarget), env.opts())
	if !errors.Is(err, ErrInvalidOption) || err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("download dir error = %v, want directory ErrInvalidOption", err)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("download connects before directory check; dials = %d, want 1", got)
	}
	if _, statErr := os.Stat(localTarget); !os.IsNotExist(statErr) {
		t.Errorf("download directory without -R should not create local target")
	}
}

func TestDirectEmptyDirectoriesNoFilesToTransfer(t *testing.T) {
	env := newTransferEnv(t)
	emptyLocal := t.TempDir()
	status := &statusRecorder{}
	opts := env.opts()
	opts.Recursive = true
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(emptyLocal, filepath.Join(env.root, "empty-up")), opts)
	if err != nil {
		t.Fatalf("empty dir upload: %v", err)
	}
	if got := status.messages(); len(got) != 1 || got[0] != "No files to transfer." {
		t.Errorf("empty upload status = %q", got)
	}
	if summary.Direction != "upload" || summary.Files != 0 || summary.TotalBytes != 0 {
		t.Errorf("empty upload summary = %+v", summary)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("empty upload dir should not connect; dials = %d", got)
	}

	remoteEmpty := filepath.Join(env.root, "empty-remote")
	if err := os.MkdirAll(remoteEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	status = &statusRecorder{}
	opts = env.opts()
	opts.Recursive = true
	opts.Status = status.add
	summary, err = env.directDownload(context.Background(), downloadSpec(remoteEmpty, filepath.Join(t.TempDir(), "out")), opts)
	if err != nil {
		t.Fatalf("empty dir download: %v", err)
	}
	if got := status.messages(); len(got) != 1 || got[0] != "No files to transfer." {
		t.Errorf("empty download status = %q", got)
	}
	if summary.Direction != "download" || summary.Files != 0 {
		t.Errorf("empty download summary = %+v", summary)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("empty remote dir download needs a connection; dials = %d", got)
	}
}

func TestDirectMissingPaths(t *testing.T) {
	env := newTransferEnv(t)
	localMissing := filepath.Join(t.TempDir(), "nope.bin")
	_, err := env.directUpload(context.Background(), uploadSpec(localMissing, filepath.Join(env.root, "x.bin")), env.opts())
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrLocalIO) {
		t.Errorf("missing local error = %v, want ErrNotFound+ErrLocalIO", err)
	}
	if !strings.Contains(err.Error(), "local path not found") {
		t.Errorf("missing local message = %v", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("missing local source should fail before connecting; dials = %d", got)
	}

	remoteMissing := filepath.Join(env.root, "no-such-file.bin")
	_, err = env.directDownload(context.Background(), downloadSpec(remoteMissing, filepath.Join(t.TempDir(), "out.bin")), env.opts())
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrSFTP) {
		t.Errorf("missing remote error = %v, want ErrNotFound+ErrSFTP", err)
	}
	if !strings.Contains(err.Error(), "remote path not found") {
		t.Errorf("missing remote message = %v", err)
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("missing remote needs a connection; dials = %d", got)
	}
}

func TestDirectNoVerifySkipsMD5(t *testing.T) {
	env := newTransferEnv(t)
	content := testContent(1024)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "f.bin")
	status := &statusRecorder{}
	opts := env.opts()
	opts.NoVerify = true
	opts.Status = status.add
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("no-verify upload: %v", err)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Errorf("content mismatch")
	}
	want := []string{"[OK] Upload complete: 1024 bytes (1 file(s), 4 workers)."}
	if got := status.messages(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("no-verify status = %q, want %q", got, want)
	}
	if summary.TotalBytes != 1024 {
		t.Errorf("summary = %+v", summary)
	}
	stats := env.srv.stats()
	if stats.ExecSessions != 0 {
		t.Errorf("no-verify should run no remote commands, got %d: %v", stats.ExecSessions, stats.Commands)
	}
}
