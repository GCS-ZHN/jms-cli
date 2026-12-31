//go:build linux || darwin

package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
)

func newSFTPTestClient(t *testing.T, srv *testSSHServer) *sftp.Client {
	t.Helper()
	sshClient := newTestSSHClient(t, srv)
	client, err := sftp.NewClient(sshClient)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestListRemoteFiles(t *testing.T) {
	env := newTransferEnv(t)
	dataDir := filepath.Join(env.root, "data")
	writeTestFile(t, filepath.Join(dataDir, "a.txt"), []byte("aaa"))
	writeTestFile(t, filepath.Join(dataDir, ".h"), []byte("x"))
	writeTestFile(t, filepath.Join(dataDir, "sub", "b.txt"), []byte("bbbbb"))
	writeTestFile(t, filepath.Join(dataDir, "sub", ".h2"), []byte("y"))
	if err := os.MkdirAll(filepath.Join(dataDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	client := newSFTPTestClient(t, env.srv)
	ctx := context.Background()

	// Single file.
	files, err := ListRemoteFiles(ctx, client, filepath.Join(dataDir, "a.txt"), false, false)
	if err != nil || len(files) != 1 || files[0].Size != 3 || files[0].SrcPath != filepath.Join(dataDir, "a.txt") {
		t.Errorf("single remote file = %+v, %v", files, err)
	}

	// Non-recursive: top-level files only (directories are skipped entirely).
	files, err = ListRemoteFiles(ctx, client, dataDir, false, false)
	if err != nil {
		t.Fatalf("non-recursive list: %v", err)
	}
	names := map[string]int64{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = f.Size
	}
	if len(names) != 2 || names["a.txt"] != 3 || names[".h"] != 1 {
		t.Errorf("non-recursive remote names = %v", names)
	}

	// Recursive includes hidden entries and files in subdirectories; empty
	// directories produce no FileInfo.
	files, err = ListRemoteFiles(ctx, client, dataDir, true, false)
	if err != nil {
		t.Fatalf("recursive list: %v", err)
	}
	names = map[string]int64{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = f.Size
	}
	if len(names) != 4 || names["a.txt"] != 3 || names[".h"] != 1 || names["b.txt"] != 5 || names[".h2"] != 1 {
		t.Errorf("recursive remote names = %v", names)
	}

	// skipHidden applies at every level.
	files, err = ListRemoteFiles(ctx, client, dataDir, true, true)
	if err != nil {
		t.Fatalf("recursive skip hidden: %v", err)
	}
	names = map[string]int64{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = f.Size
	}
	if len(names) != 2 || names["a.txt"] != 3 || names["b.txt"] != 5 {
		t.Errorf("visible remote names = %v", names)
	}

	// Relative path resolves against the SFTP server working directory.
	files, err = ListRemoteFiles(ctx, client, "data", false, false)
	if err != nil || len(files) != 2 {
		t.Fatalf("relative list = %+v, %v", files, err)
	}
	for _, f := range files {
		if f.SrcPath == "" || f.SrcPath[:5] != "data/" {
			t.Errorf("relative src path = %q, want data/...", f.SrcPath)
		}
	}

	// Missing path is a typed not-found/SFTP error.
	if _, err := ListRemoteFiles(ctx, client, filepath.Join(dataDir, "nope"), false, false); !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrSFTP) {
		t.Errorf("missing remote error = %v, want ErrNotFound+ErrSFTP", err)
	}
}

func TestResolveRemoteDst(t *testing.T) {
	env := newTransferEnv(t)
	dir := filepath.Join(env.root, "dir")
	writeTestFile(t, filepath.Join(dir, "existing.txt"), []byte("x"))
	client := newSFTPTestClient(t, env.srv)

	if got := ResolveRemoteDst(client, dir, "f.bin"); got != filepath.Join(dir, "f.bin") {
		t.Errorf("existing dir = %q", got)
	}
	if got := ResolveRemoteDst(client, dir+"/", "f.bin"); got != filepath.Join(dir, "f.bin") {
		t.Errorf("trailing slash dir = %q", got)
	}
	existingFile := filepath.Join(dir, "existing.txt")
	if got := ResolveRemoteDst(client, existingFile, "f.bin"); got != existingFile {
		t.Errorf("existing file = %q, want verbatim %q", got, existingFile)
	}
	missing := filepath.Join(env.root, "new.bin")
	if got := ResolveRemoteDst(client, missing, "f.bin"); got != missing {
		t.Errorf("missing dst = %q, want verbatim %q", got, missing)
	}
	// Root directory: trailing slashes stripped and basename appended.
	if got := ResolveRemoteDst(client, "/", "f.bin"); got != "/f.bin" {
		t.Errorf("root dst = %q, want /f.bin", got)
	}
}
