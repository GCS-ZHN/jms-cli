//go:build linux || darwin

package transfer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

func TestRelaySameEndpointUsesTwoConnections(t *testing.T) {
	// Both endpoints resolve to the same in-process server (and the same asset:
	// the caller resolved the same asset for both sides). Relay must still use
	// two distinct sessions/connections, one per endpoint.
	srv := newTestSSHServer(t)
	env := newRelayEnvWith(t, srv, srv)
	sharedAsset := jumpserver.Asset{ID: "shared-asset", Name: "shared-asset"}
	env.srcAsset = sharedAsset
	env.dstAsset = sharedAsset

	content := testContent(2000)
	srcRemote := filepath.Join(srv.root, "src", "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(srv.root, "dst", "big.bin")

	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Workers = 2
		o.ChunkThreshold = 1000
		o.MinChunkSize = 1
		o.SplitPolicy = ChunkSplitFiles
		o.Status = status.add
	})
	if err != nil {
		t.Fatalf("same-endpoint relay: %v", err)
	}
	if summary.Direction != "relay" || summary.Files != 1 || summary.Tasks != 2 || summary.TotalBytes != 2000 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("relayed content mismatch on same endpoint")
	}
	if got := readTestFile(t, srcRemote); !bytes.Equal(got, content) {
		t.Errorf("source file was modified")
	}
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dstRemote + suffix); !os.IsNotExist(statErr) {
			t.Errorf("part file leaked on same-endpoint relay: %s", dstRemote+suffix)
		}
	}
	status.requireMessage(t, "[OK] md5 match: "+dstRemote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Relay complete: 2000 bytes (1 file(s), 2 workers).")

	// Two connector dials (src and dst), both with the same shared asset.
	calls := env.conn.callsSnapshot()
	if len(calls) != 2 || calls[0].Role != "src" || calls[1].Role != "dst" {
		t.Fatalf("connector calls = %+v, want [src dst]", calls)
	}
	if calls[0].AssetID != "shared-asset" || calls[1].AssetID != "shared-asset" {
		t.Errorf("connector assets = %+v, want shared-asset for both", calls)
	}
	stats := srv.stats()
	// Two separate SSH connections (and therefore two tokens in production)
	// even though both endpoints are the same server/asset.
	if stats.Connections != 2 {
		t.Errorf("SSH connections = %d, want 2 (one per endpoint)", stats.Connections)
	}
	if len(stats.AuthUsers) != 2 {
		t.Errorf("auth attempts = %v, want two separate connections", stats.AuthUsers)
	}
	// Source: base + 2 chunk reads; destination: base + parts (2 writes + 2
	// reopens). All on the same server, across the two connections.
	if stats.SFTPSessions != 8 {
		t.Errorf("SFTP sessions = %d, want 8", stats.SFTPSessions)
	}
	// src md5 + dst md5 + initial merge + cleanup merge.
	if stats.ExecSessions != 4 {
		t.Errorf("exec sessions = %d, want 4: %q", stats.ExecSessions, stats.Commands)
	}
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(srcRemote))
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(dstRemote))
	wantNoCleanup, wantCleanup := splitMergeCommands(dstRemote, 2, "/")
	if got := countCommandsWith(stats.Commands, wantNoCleanup); got != 1 {
		t.Errorf("same-endpoint initial merge count = %d, want 1", got)
	}
	if got := countCommandsWith(stats.Commands, wantCleanup); got != 1 {
		t.Errorf("same-endpoint cleanup merge count = %d, want 1", got)
	}
	env.assertEndpointsClosed(t)
}

// TestRelayProductionConnectorSameEndpoint drives Relay with the production
// SSHConnector (nil Connector => SSHConnector => internal/transport/ssh.Dial)
// against a real in-process SSH+SFTP server. Both endpoints are the same
// session/asset, so the fake session must hand out two separate tokens and the
// server must see two SSH connections.
//
// internal/transport/ssh.Dial always dials port 2222 of the session host, so
// the server binds [::1]:2222 and the test skips if that loopback endpoint is
// unavailable.
func TestRelayProductionConnectorSameEndpoint(t *testing.T) {
	srv := newTestSSHServer(t, withAddr("[::1]:2222", true))
	content := testContent(500)
	srcRemote := filepath.Join(srv.root, "src", "f.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(srv.root, "dst", "f.bin")

	session := &fakeSession{baseURL: "http://[::1]:2222"}
	asset := jumpserver.Asset{ID: "asset-1", Name: "host-1"}
	status := &statusRecorder{}
	spec := relaySpecOf(srcRemote, dstRemote)
	summary, err := Relay(
		context.Background(),
		session, asset,
		session, asset,
		spec,
		Options{Status: status.add},
	)
	if err != nil {
		t.Fatalf("Relay via production SSHConnector: %v", err)
	}
	if summary.Direction != "relay" || summary.Files != 1 || summary.TotalBytes != 500 {
		t.Errorf("summary = %+v", summary)
	}
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("relayed content mismatch via production connector")
	}
	status.requireMessage(t, "[OK] md5 match: "+dstRemote+" ("+md5Hex(content)+")")
	status.requireMessage(t, "[OK] Relay complete: 500 bytes (1 file(s), 4 workers).")

	// One token and one SSH connection per endpoint: two tokens, both ssh /
	// web_sftp, and two server-side connections (JMS-tok1 and JMS-tok2).
	calls := session.tokenCalls()
	if len(calls) != 2 {
		t.Fatalf("token calls = %d, want 2 (one per endpoint): %+v", len(calls), calls)
	}
	for i, call := range calls {
		if call.Protocol != "ssh" || call.ConnectMethod != "web_sftp" {
			t.Errorf("token[%d] protocol/method = %q/%q, want ssh/web_sftp", i, call.Protocol, call.ConnectMethod)
		}
		if call.AssetID != "asset-1" || call.AssetName != "host-1" {
			t.Errorf("token[%d] asset = %+v, want asset-1/host-1", i, call)
		}
	}
	stats := srv.stats()
	if stats.Connections != 2 {
		t.Errorf("SSH connections = %d, want 2 (one per endpoint)", stats.Connections)
	}
	if len(stats.AuthUsers) != 2 || stats.AuthUsers[0] != "JMS-tok1" || stats.AuthUsers[1] != "JMS-tok2" {
		t.Errorf("auth users = %v, want [JMS-tok1 JMS-tok2]", stats.AuthUsers)
	}
	// Both md5sums ran as exec channels on the two connections.
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(srcRemote))
	requireCommandWith(t, stats.Commands, "md5sum "+shellQuote(dstRemote))
	if stats.SFTPSessions != 4 {
		t.Errorf("SFTP sessions = %d, want 4 (base+worker per endpoint)", stats.SFTPSessions)
	}
	waitFor(t, 5*time.Second, "server connections to close", func() bool { return srv.openConns() == 0 })
}
