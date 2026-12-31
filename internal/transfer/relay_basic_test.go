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

func TestRelaySingleFileAbsolute(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(4096)
	srcRemote := filepath.Join(env.srcSrv.root, "data", "in.bin")
	writeTestFile(t, srcRemote, content)
	// Destination parent does not exist yet: the destination endpoint creates it.
	dstRemote := filepath.Join(env.dstSrv.root, "out", "in.bin")

	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("Relay single file: %v", err)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("relayed destination content mismatch: got %d bytes want %d", len(got), len(content))
	}
	if got := readTestFile(t, srcRemote); !bytes.Equal(got, content) {
		t.Errorf("source file must remain intact")
	}
	wantSummary := Summary{Direction: "relay", Files: 1, Tasks: 1, Workers: DefaultWorkers, TotalBytes: int64(len(content))}
	if summary != wantSummary {
		t.Errorf("summary = %+v, want %+v", summary, wantSummary)
	}
	wantStatus := []string{
		"[verify] round 1: computing md5sum on both sides ...",
		"[OK] md5 match: " + dstRemote + " (" + md5Hex(content) + ")",
		"[OK] Relay complete: 4096 bytes (1 file(s), 4 workers).",
	}
	if got := status.messages(); len(got) != len(wantStatus) {
		t.Fatalf("status = %q, want %q", got, wantStatus)
	} else {
		for i := range wantStatus {
			if got[i] != wantStatus[i] {
				t.Errorf("status[%d] = %q, want %q", i, got[i], wantStatus[i])
			}
		}
	}

	// Exactly one connector dial per endpoint, each with its own session/asset.
	if got := env.conn.roles(); len(got) != 2 || got[0] != "src" || got[1] != "dst" {
		t.Errorf("connector roles = %v, want [src dst]", got)
	}
	calls := env.conn.callsSnapshot()
	if calls[0].AssetID != "src-asset" || calls[1].AssetID != "dst-asset" {
		t.Errorf("connector assets = %+v, want src-asset then dst-asset", calls)
	}

	// One token/SSH connection per endpoint; SFTP workers and md5sum share it.
	srcStats := env.srcSrv.stats()
	if srcStats.Connections != 1 || srcStats.SFTPSessions != 2 || srcStats.ExecSessions != 1 {
		t.Errorf("source stats = %+v, want 1 connection, 2 SFTP sessions, 1 exec", srcStats)
	}
	requireCommandWith(t, srcStats.Commands, "md5sum "+shellQuote(srcRemote))
	dstStats := env.dstSrv.stats()
	if dstStats.Connections != 1 || dstStats.SFTPSessions != 2 || dstStats.ExecSessions != 1 {
		t.Errorf("destination stats = %+v, want 1 connection, 2 SFTP sessions, 1 exec", dstStats)
	}
	requireCommandWith(t, dstStats.Commands, "md5sum "+shellQuote(dstRemote))
	// No dd range hashing happened on a clean relay.
	for _, cmd := range srcStats.Commands {
		if strings.Contains(cmd, "dd if=") {
			t.Errorf("clean relay should not hash ranges on source: %q", cmd)
		}
	}
	env.assertEndpointsClosed(t)
}

func TestRelaySingleFileRelativeChrootCP(t *testing.T) {
	// Both servers use their temp root as SFTP working directory and exec cwd,
	// so relative SFTP paths and chroot "./" exercise translation on both sides.
	env := newRelayEnv(t)
	content := testContent(777)
	writeTestFile(t, filepath.Join(env.srcSrv.root, "data", "in.bin"), content)
	if err := os.MkdirAll(filepath.Join(env.dstSrv.root, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf("data/in.bin", "existing/"), func(o *Options) {
		o.Chroot = "./"
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("Relay relative/chroot: %v", err)
	}
	// cp semantics: existing destination directory gets the source basename.
	dstRel := "existing/in.bin"
	if got := readTestFile(t, filepath.Join(env.dstSrv.root, dstRel)); !bytes.Equal(got, content) {
		t.Fatalf("relayed content mismatch at %s", dstRel)
	}
	if summary.TotalBytes != int64(len(content)) || summary.Files != 1 {
		t.Errorf("summary = %+v", summary)
	}
	status.requireMessage(t, "[OK] md5 match: "+dstRel+" ("+md5Hex(content)+")")
	srcStats := env.srcSrv.stats()
	dstStats := env.dstSrv.stats()
	requireCommandWith(t, srcStats.Commands, "md5sum ./data/in.bin")
	requireCommandWith(t, dstStats.Commands, "md5sum ./existing/in.bin")
	env.assertEndpointsClosed(t)
}

func TestRelayDestinationResolution(t *testing.T) {
	env := newRelayEnv(t)
	srcRemote := filepath.Join(env.srcSrv.root, "src.bin")
	content := testContent(321)
	writeTestFile(t, srcRemote, content)

	// 1. Existing destination directory (no trailing slash): basename inside.
	dstDir := filepath.Join(env.dstSrv.root, "existing")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstDir), nil); err != nil {
		t.Fatalf("relay into existing dir: %v", err)
	}
	if got := readTestFile(t, filepath.Join(dstDir, "src.bin")); !bytes.Equal(got, content) {
		t.Errorf("file not placed inside existing destination dir")
	}

	// 2. Existing destination directory with trailing slash, overwriting.
	content2 := testContent(654)
	writeTestFile(t, srcRemote, content2)
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstDir+"/"), nil); err != nil {
		t.Fatalf("relay into existing dir with slash: %v", err)
	}
	if got := readTestFile(t, filepath.Join(dstDir, "src.bin")); !bytes.Equal(got, content2) {
		t.Errorf("trailing-slash dir did not overwrite basename inside")
	}

	// 3. Existing destination file path: overwritten verbatim.
	existingFile := filepath.Join(env.dstSrv.root, "existing.txt")
	writeTestFile(t, existingFile, []byte("old"))
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, existingFile), nil); err != nil {
		t.Fatalf("relay onto existing file: %v", err)
	}
	if got := readTestFile(t, existingFile); !bytes.Equal(got, content2) {
		t.Errorf("existing destination file not overwritten verbatim")
	}

	// 4. Missing destination path: created verbatim (with parents).
	content3 := testContent(987)
	writeTestFile(t, srcRemote, content3)
	newDst := filepath.Join(env.dstSrv.root, "newdir", "renamed.bin")
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, newDst), nil); err != nil {
		t.Fatalf("relay to new destination path: %v", err)
	}
	if got := readTestFile(t, newDst); !bytes.Equal(got, content3) {
		t.Errorf("new destination content mismatch")
	}

	if got := env.conn.dialCount(); got != 8 {
		t.Errorf("connector dials = %d, want 8 (2 per relay x 4 relays)", got)
	}
	if got := env.conn.countRole("src"); got != 4 {
		t.Errorf("source dials = %d, want 4", got)
	}
	if got := env.conn.countRole("dst"); got != 4 {
		t.Errorf("destination dials = %d, want 4", got)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayRecursiveAndSkipHidden(t *testing.T) {
	env := newRelayEnv(t)
	srcTree := filepath.Join(env.srcSrv.root, "tree")
	makeLocalTree(t, srcTree)

	remoteBase := filepath.Join(env.dstSrv.root, "relay-out")
	summary, err := env.relay(context.Background(), relaySpecOf(srcTree, remoteBase+"/"), func(o *Options) {
		o.Recursive = true
	})
	if err != nil {
		t.Fatalf("recursive relay: %v", err)
	}
	if summary.Files != 5 || summary.Tasks != 5 {
		t.Errorf("summary = %+v, want 5 files/tasks", summary)
	}
	for rel, want := range map[string]string{
		"a.txt": "aaa", ".hidden": "h", "sub/b.txt": "bbbbb", "sub/.h2": "x", ".hdir/c.txt": "cc",
	} {
		if got := readTestFile(t, filepath.Join(remoteBase, filepath.FromSlash(rel))); string(got) != want {
			t.Errorf("relayed %s = %q, want %q", rel, got, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(remoteBase, "emptydir")); !os.IsNotExist(statErr) {
		t.Errorf("empty source directory should not create a destination directory")
	}
	if srcStats := env.srcSrv.stats(); srcStats.Connections != 1 || env.conn.countRole("src") != 1 {
		t.Errorf("recursive relay should use one source connection: stats=%+v calls=%v", srcStats, env.conn.roles())
	}

	// skipHidden skips hidden files and directories at every level.
	visibleBase := filepath.Join(env.dstSrv.root, "relay-visible")
	summary, err = env.relay(context.Background(), relaySpecOf(srcTree, visibleBase), func(o *Options) {
		o.Recursive = true
		o.SkipHidden = true
	})
	if err != nil {
		t.Fatalf("recursive relay skip hidden: %v", err)
	}
	if summary.Files != 2 {
		t.Errorf("visible files = %d, want 2", summary.Files)
	}
	for _, rel := range []string{"a.txt", "sub/b.txt"} {
		if _, statErr := os.Stat(filepath.Join(visibleBase, filepath.FromSlash(rel))); statErr != nil {
			t.Errorf("expected visible relayed file %s: %v", rel, statErr)
		}
	}
	for _, rel := range []string{".hidden", "sub/.h2", ".hdir/c.txt", ".hdir"} {
		if _, statErr := os.Stat(filepath.Join(visibleBase, filepath.FromSlash(rel))); !os.IsNotExist(statErr) {
			t.Errorf("hidden path %s should not be relayed", rel)
		}
	}
	if got := env.conn.dialCount(); got != 4 {
		t.Errorf("connector dials = %d, want 4 (2 per relay x 2)", got)
	}
	if srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats(); srcStats.Connections != 2 || dstStats.Connections != 2 {
		t.Errorf("connections: src=%+v dst=%+v, want 2 each (one per relay)", srcStats, dstStats)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayDirectoryWithoutRecursive(t *testing.T) {
	env := newRelayEnv(t)
	srcTree := filepath.Join(env.srcSrv.root, "tree")
	writeTestFile(t, filepath.Join(srcTree, "a.txt"), []byte("aaa"))
	dstPath := filepath.Join(env.dstSrv.root, "out")

	_, err := env.relay(context.Background(), relaySpecOf(srcTree, dstPath), nil)
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("directory without -R error = %v, want ErrInvalidOption", err)
	}
	if err == nil || !strings.Contains(err.Error(), "is a directory. Use -R to transfer recursively") {
		t.Errorf("directory without -R message = %v", err)
	}
	// Source is connected and stat'ed/listed (or rejected) before the
	// destination endpoint is dialed, like Python.
	if roles := env.conn.roles(); len(roles) != 1 || roles[0] != "src" {
		t.Errorf("connector roles = %v, want [src] only", roles)
	}
	if got := env.dstSrv.stats().Connections; got != 0 {
		t.Errorf("destination server connections = %d, want 0", got)
	}
	if _, statErr := os.Stat(dstPath); !os.IsNotExist(statErr) {
		t.Errorf("destination should not be created")
	}
	env.assertEndpointsClosed(t)
}

func TestRelayNoVerifySingleFile(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(1024)
	srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "f.bin")

	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.NoVerify = true
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("no-verify relay: %v", err)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Errorf("relayed content mismatch")
	}
	want := []string{"[OK] Relay complete: 1024 bytes (1 file(s), 4 workers)."}
	if got := status.messages(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("no-verify status = %q, want %q", got, want)
	}
	if summary.Direction != "relay" || summary.TotalBytes != 1024 {
		t.Errorf("summary = %+v", summary)
	}
	srcStats, dstStats := env.srcSrv.stats(), env.dstSrv.stats()
	if srcStats.ExecSessions != 0 || dstStats.ExecSessions != 0 {
		t.Errorf("no-verify relay should run no remote commands: src=%q dst=%q", srcStats.Commands, dstStats.Commands)
	}
	env.assertEndpointsClosed(t)
}

func TestRelaySourceNotFound(t *testing.T) {
	env := newRelayEnv(t)
	missing := filepath.Join(env.srcSrv.root, "nope.bin")
	_, err := env.relay(context.Background(), relaySpecOf(missing, filepath.Join(env.dstSrv.root, "out.bin")), nil)
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrSFTP) {
		t.Errorf("missing source error = %v, want ErrNotFound+ErrSFTP", err)
	}
	if err == nil || !strings.Contains(err.Error(), "Source path not found: "+missing) {
		t.Errorf("missing source message = %v, want Source path not found", err)
	}
	if roles := env.conn.roles(); len(roles) != 1 || roles[0] != "src" {
		t.Errorf("connector roles = %v, want [src] only", roles)
	}
	if got := env.dstSrv.stats().Connections; got != 0 {
		t.Errorf("destination server connections = %d, want 0", got)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayDestinationOpenFailure(t *testing.T) {
	env := newRelayEnv(t)
	content := testContent(256)
	srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, content)
	// A regular file occupies the destination directory component, so the
	// destination SFTP open must fail with a typed SFTP error.
	blocker := filepath.Join(env.dstSrv.root, "blocker")
	writeTestFile(t, blocker, []byte("not a directory"))
	dstRemote := filepath.Join(blocker, "out.bin")

	status := &statusRecorder{}
	_, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Status = status.add
	})
	if err == nil {
		t.Fatal("expected destination open failure")
	}
	if !errors.Is(err, ErrSFTP) {
		t.Errorf("destination failure error = %v, want ErrSFTP", err)
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("failed relay must not report completion: %q", status.messages())
	}
	if got := readTestFile(t, blocker); string(got) != "not a directory" {
		t.Errorf("blocking destination file was modified")
	}
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want both endpoints dialed", roles)
	}
	env.assertEndpointsClosed(t)
}

func TestRelayConnectorFailures(t *testing.T) {
	for _, failRole := range []string{"src", "dst"} {
		t.Run("fail_"+failRole, func(t *testing.T) {
			env := newRelayEnv(t)
			env.conn.failRole = failRole
			srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
			writeTestFile(t, srcRemote, testContent(64))
			_, err := env.relay(context.Background(), relaySpecOf(srcRemote, filepath.Join(env.dstSrv.root, "out.bin")), nil)
			if !errors.Is(err, ErrSSH) {
				t.Errorf("connector failure error = %v, want ErrSSH", err)
			}
			roles := env.conn.roles()
			if failRole == "src" {
				if len(roles) != 1 || roles[0] != "src" {
					t.Errorf("roles = %v, want [src]", roles)
				}
			} else {
				if len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
					t.Errorf("roles = %v, want [src dst]", roles)
				}
			}
			// Any connection established before the failure must be closed.
			env.assertEndpointsClosed(t)
		})
	}
}

func TestRelayEmptySourceDirectory(t *testing.T) {
	env := newRelayEnv(t)
	empty := filepath.Join(env.srcSrv.root, "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(empty, filepath.Join(env.dstSrv.root, "out")), func(o *Options) {
		o.Recursive = true
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("empty dir relay: %v", err)
	}
	if got := status.messages(); len(got) != 1 || got[0] != "No files to transfer." {
		t.Errorf("status = %q, want No files to transfer.", got)
	}
	if summary.Direction != "relay" || summary.Files != 0 || summary.Tasks != 0 || summary.TotalBytes != 0 || summary.Workers != DefaultWorkers {
		t.Errorf("summary = %+v", summary)
	}
	// Python relay connects both endpoints even when the source directory is
	// empty; the destination connection is then closed without transferring.
	if roles := env.conn.roles(); len(roles) != 2 || roles[0] != "src" || roles[1] != "dst" {
		t.Errorf("connector roles = %v, want [src dst]", roles)
	}
	if srcConn, dstConn := env.srcSrv.stats().Connections, env.dstSrv.stats().Connections; srcConn != 1 || dstConn != 1 {
		t.Errorf("connections = src:%d dst:%d, want 1 each", srcConn, dstConn)
	}
	if _, statErr := os.Stat(filepath.Join(env.dstSrv.root, "out")); !os.IsNotExist(statErr) {
		t.Errorf("empty source relay should not create destination directory")
	}
	env.assertEndpointsClosed(t)
}

func TestRelayValidation(t *testing.T) {
	env := newRelayEnv(t)
	srcRemote := filepath.Join(env.srcSrv.root, "f.bin")
	writeTestFile(t, srcRemote, testContent(10))

	if _, err := env.relay(context.Background(), RelaySpec{DstPath: "/x"}, nil); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("empty source path error = %v, want ErrInvalidSpec", err)
	}
	if _, err := env.relay(context.Background(), RelaySpec{SrcPath: "/x"}, nil); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("empty destination path error = %v, want ErrInvalidSpec", err)
	}
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, "/x"), func(o *Options) { o.Workers = -1 }); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative workers error = %v, want ErrInvalidOption", err)
	}
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, "/x"), func(o *Options) { o.Policy = ChunkPolicy("bogus") }); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("bad policy error = %v, want ErrInvalidOption", err)
	}
	if _, err := env.relay(context.Background(), relaySpecOf(srcRemote, "/x"), func(o *Options) { o.MaxRetries = -1 }); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative max retries error = %v, want ErrInvalidOption", err)
	}
	if got := env.conn.dialCount(); got != 0 {
		t.Errorf("validation failures must not dial; dials = %d", got)
	}
}
