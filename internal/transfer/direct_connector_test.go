//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// TestSSHConnectorUsesWebSFTPToken drives the production SSHConnector (the
// real internal/transport/ssh.Dial) against the in-process SSH+SFTP server.
//
// internal/transport/ssh.Dial always dials port 2222 of the session's host.
// The server binds the IPv6 loopback [::1]:2222 so it cannot collide with a
// fake KoKo on 127.0.0.1:2222 in other packages; if the loopback address or
// port is unavailable the test skips instead of failing.
func TestSSHConnectorUsesWebSFTPToken(t *testing.T) {
	srv := newTestSSHServer(t, withAddr("[::1]:2222", true))
	content := testContent(2000)
	src := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, src, content)
	remote := filepath.Join(srv.root, "out", "big.bin")

	session := &fakeSession{baseURL: "http://[::1]:2222"}
	asset := jumpserver.Asset{ID: "asset-1", Name: "host-1"}
	status := &statusRecorder{}
	// Nil Connector selects the production SSHConnector.
	opts := Options{
		Workers:        2,
		ChunkThreshold: 1000,
		MinChunkSize:   1,
		SplitPolicy:    ChunkSplitFiles,
		Status:         status.add,
	}
	summary, err := Direct(context.Background(), session, asset, TransferSpec{
		Asset: "host-1", RemotePath: remote, LocalPath: src, IsUpload: true,
	}, opts)
	if err != nil {
		t.Fatalf("Direct via production SSHConnector: %v", err)
	}
	if summary.Tasks != 2 || summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Fatalf("merged destination mismatch via production connector")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(remote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("part file leaked: %s", remote+suffix)
		}
	}
	status.requireMessage(t, "[OK] md5 match: "+remote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Upload complete: 2000 bytes (1 file(s), 2 workers).")

	// Exactly one connection token was created, with the SFTP protocol pair
	// Python's connect_sftp uses (protocol ssh, connect_method web_sftp).
	calls := session.tokenCalls()
	if len(calls) != 1 {
		t.Fatalf("token calls = %d, want 1: %+v", len(calls), calls)
	}
	call := calls[0]
	if call.Protocol != "ssh" || call.ConnectMethod != "web_sftp" {
		t.Errorf("token protocol/method = %q/%q, want ssh/web_sftp", call.Protocol, call.ConnectMethod)
	}
	if call.AssetID != "asset-1" || call.AssetName != "host-1" {
		t.Errorf("token asset = %+v, want asset-1/host-1", call)
	}

	stats := srv.stats()
	if stats.Connections != 1 {
		t.Errorf("SSH connections = %d, want 1 (shared by SFTP workers and exec)", stats.Connections)
	}
	if len(stats.AuthUsers) != 1 || stats.AuthUsers[0] != "JMS-tok1" {
		t.Errorf("auth users = %v, want [JMS-tok1]", stats.AuthUsers)
	}
	if stats.SFTPSessions < 4 {
		t.Errorf("SFTP sessions = %d, want multiple independent channels on the shared connection", stats.SFTPSessions)
	}
	// Initial merge + md5sum + cleanup merge all ran as exec channels on the
	// same connection.
	requireCommandWith(t, stats.Commands, "cat ", " && stat -c %s ", " && echo __MERGE_OK__")
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(remote))
}

func TestRunDirectUploadAndRelayRejection(t *testing.T) {
	env := newTransferEnv(t)
	src := filepath.Join(t.TempDir(), "f.bin")
	content := testContent(64)
	writeTestFile(t, src, content)
	remote := filepath.Join(env.root, "f.bin")

	summary, err := RunDirect(context.Background(), nil, jumpserverAssetForTest(), src, "test-asset:"+remote, env.opts())
	if err != nil {
		t.Fatalf("RunDirect upload: %v", err)
	}
	if summary.Direction != "upload" || summary.Files != 1 || summary.TotalBytes != 64 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, remote); !bytes.Equal(got, content) {
		t.Errorf("uploaded content mismatch via RunDirect")
	}

	// Remote-to-remote specs are parsed but rejected as unsupported by the
	// direct engine (relay is a separate follow-up).
	if _, err := RunDirect(context.Background(), nil, jumpserverAssetForTest(), "h1:/a", "h2:/b", env.opts()); err == nil {
		t.Fatal("expected relay rejection")
	}
	if got := env.conn.dialCount(); got != 1 {
		t.Errorf("connector dials = %d, want 1 (relay rejected before dialing)", got)
	}
}

func TestDirectZeroWorkersUsesDefault(t *testing.T) {
	env := newTransferEnv(t)
	src := filepath.Join(t.TempDir(), "f.bin")
	writeTestFile(t, src, testContent(10))
	remote := filepath.Join(env.root, "f.bin")
	// Workers zero selects the default (4).
	opts := env.opts()
	summary, err := env.directUpload(context.Background(), uploadSpec(src, remote), opts)
	if err != nil {
		t.Fatalf("upload with zero workers option: %v", err)
	}
	if summary.Workers != DefaultWorkers {
		t.Errorf("workers = %d, want default %d", summary.Workers, DefaultWorkers)
	}
}
