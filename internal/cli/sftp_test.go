package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

// sftpUploadArgs returns the standard upload invocation used by several tests.
func sftpUploadArgs(configPath string, extra ...string) []string {
	args := append([]string{"sftp", "--config", configPath}, extra...)
	return append(args, "local.bin", "web-01@fake:/remote/local.bin")
}

func TestSFTPUploadDefaults(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()

	code := h.run(sftpUploadArgs(h.configPath)...)
	h.requireExit(code, 0)

	if h.loginCalls != 1 || h.loginServers[0].Name != "fake" {
		t.Errorf("login calls = %d servers=%+v, want one login to the default server", h.loginCalls, h.loginServers)
	}
	if h.lastLoginOpts.MFA == nil {
		t.Error("sftp login was not given the normal MFA prompt callback")
	}
	wantResolve := resolveCall{name: "web-01"}
	if len(h.session.resolveCalls) != 1 || h.session.resolveCalls[0] != wantResolve {
		t.Errorf("resolve calls = %+v, want %+v (no account/protocol override)", h.session.resolveCalls, wantResolve)
	}
	if len(h.directCalls) != 1 {
		t.Fatalf("direct transfer calls = %d, want 1", len(h.directCalls))
	}
	call := h.directCalls[0]
	if call.session != h.session {
		t.Error("RunDirect did not receive the authenticated session")
	}
	if call.asset.Name != "web-01" || call.asset.Account != "@USER" || call.asset.Protocol != "ssh" {
		t.Errorf("asset passed to RunDirect = %+v, want the resolved asset", call.asset)
	}
	wantSpec := transfer.TransferSpec{
		Asset:      "web-01",
		Server:     "fake",
		RemotePath: "/remote/local.bin",
		LocalPath:  "local.bin",
		IsUpload:   true,
	}
	if call.spec != wantSpec {
		t.Errorf("transfer spec = %+v, want %+v", call.spec, wantSpec)
	}
	opts := call.opts
	if opts.Workers != 4 {
		t.Errorf("Workers = %d, want default 4", opts.Workers)
	}
	if opts.Policy != transfer.ChunkPolicyFull {
		t.Errorf("Policy = %q, want full (engine default)", opts.Policy)
	}
	if opts.SplitPolicy != transfer.ChunkSplitSeek {
		t.Errorf("SplitPolicy = %q, want seek", opts.SplitPolicy)
	}
	if opts.Chroot != "./" {
		t.Errorf("Chroot = %q, want ./ (CLI default)", opts.Chroot)
	}
	if opts.NoVerify || opts.Recursive || opts.SkipHidden {
		t.Errorf("boolean options = NoVerify:%v Recursive:%v SkipHidden:%v, want all false by default",
			opts.NoVerify, opts.Recursive, opts.SkipHidden)
	}
	if opts.Connector != nil {
		t.Error("Connector must stay nil so the engine uses its production SSHConnector")
	}
	if opts.Progress != nil {
		t.Error("Progress must stay nil; status lines are the CLI's stderr progress")
	}
	if opts.MaxRetries != 0 || opts.ChunkThreshold != 0 || opts.MinChunkSize != 0 {
		t.Errorf("engine defaults overridden: MaxRetries=%d ChunkThreshold=%d MinChunkSize=%d",
			opts.MaxRetries, opts.ChunkThreshold, opts.MinChunkSize)
	}
	if opts.Status == nil {
		t.Fatal("Status callback is nil; status lines would not reach stderr")
	}

	// The CLI wires the engine's status callback to stderr, never stdout.
	opts.Status("status-marker-from-engine")
	requireContains(t, "stderr", h.errOut(), "status-marker-from-engine\n")
	requireNotContains(t, "stdout", h.out(), "status-marker-from-engine")

	wantSummary := "Transfer complete: upload, 1 file(s), 42 bytes (1 task(s), 4 worker(s))\n"
	if h.out() != wantSummary {
		t.Errorf("stdout = %q, want %q", h.out(), wantSummary)
	}
	requireNotContains(t, "stdout", h.out(), "level=")
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
	requireNotContains(t, "stderr", h.errOut(), "Error:")
	if h.openCalls != 0 {
		t.Error("sftp opened a terminal backend")
	}
}

func TestSFTPDownloadAndDefaultServer(t *testing.T) {
	t.Run("download_named_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("sftp", "--config", h.configPath, "web-01@fake:/data/out.csv", "./out.csv")
		h.requireExit(code, 0)
		if len(h.directCalls) != 1 {
			t.Fatalf("direct transfer calls = %d, want 1", len(h.directCalls))
		}
		wantSpec := transfer.TransferSpec{
			Asset:      "web-01",
			Server:     "fake",
			RemotePath: "/data/out.csv",
			LocalPath:  "./out.csv",
			IsUpload:   false,
		}
		if got := h.directCalls[0].spec; got != wantSpec {
			t.Errorf("transfer spec = %+v, want %+v", got, wantSpec)
		}
		if want := "Transfer complete: download, 1 file(s), 42 bytes (1 task(s), 4 worker(s))\n"; h.out() != want {
			t.Errorf("stdout = %q, want %q", h.out(), want)
		}
		requireNotContains(t, "combined", h.combined(), "secret-password-value")
	})

	t.Run("empty_server_uses_default", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("sftp", "--config", h.configPath, "web-01:/data/out.csv", "./out.csv")
		h.requireExit(code, 0)
		if len(h.directCalls) != 1 {
			t.Fatalf("direct transfer calls = %d, want 1", len(h.directCalls))
		}
		if got := h.directCalls[0].spec.Server; got != "" {
			t.Errorf("spec.Server = %q, want empty (default server)", got)
		}
		if got := h.directCalls[0].spec.Asset; got != "web-01" {
			t.Errorf("spec.Asset = %q, want web-01", got)
		}
		if h.loginCalls != 1 || h.loginServers[0].Name != "fake" {
			t.Errorf("login servers = %+v, want the default server fake", h.loginServers)
		}
		if h.directCalls[0].spec.IsUpload {
			t.Error("download spec marked as upload")
		}
	})

	t.Run("default_server_missing", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(`version: 1.0
default: ""
servers:
  fake:
    host: fake.invalid
    username: alice
    password: secret-password-value
    otp_secret: ""
`)
		code := h.run("sftp", "--config", h.configPath, "web-01:/data/out.csv", "./out.csv")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("no-default error wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "no default server")
		if h.loginCalls != 0 || len(h.directCalls) != 0 {
			t.Error("no-default error triggered a login or transfer")
		}
	})
}

func TestSFTPFlagsMapping(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()

	code := h.run(
		"sftp", "--config", h.configPath,
		"--account", "root", "-j", "2", "-p", "files_only",
		"--split-policy", "split-files", "--chroot", "/tmp",
		"--no-verify", "-R", "--skip-hidden",
		"local.bin", "web-01@fake:/remote/local.bin",
	)
	h.requireExit(code, 0)

	if len(h.session.resolveCalls) != 1 {
		t.Fatalf("resolve calls = %d, want 1", len(h.session.resolveCalls))
	}
	if got := (resolveCall{name: "web-01", account: "root"}); h.session.resolveCalls[0] != got {
		t.Errorf("resolve call = %+v, want %+v (account respected, protocol not overridden)", h.session.resolveCalls[0], got)
	}
	if len(h.directCalls) != 1 {
		t.Fatalf("direct transfer calls = %d, want 1", len(h.directCalls))
	}
	opts := h.directCalls[0].opts
	if opts.Workers != 2 {
		t.Errorf("Workers = %d, want 2", opts.Workers)
	}
	if opts.Policy != transfer.ChunkPolicyFilesOnly {
		t.Errorf("Policy = %q, want files_only", opts.Policy)
	}
	if opts.SplitPolicy != transfer.ChunkSplitFiles {
		t.Errorf("SplitPolicy = %q, want split-files", opts.SplitPolicy)
	}
	if opts.Chroot != "/tmp" {
		t.Errorf("Chroot = %q, want /tmp", opts.Chroot)
	}
	if !opts.NoVerify || !opts.Recursive || !opts.SkipHidden {
		t.Errorf("boolean options = NoVerify:%v Recursive:%v SkipHidden:%v, want all true",
			opts.NoVerify, opts.Recursive, opts.SkipHidden)
	}
	// --account selects the resolved asset; it is not a transfer option.
	if h.directCalls[0].asset.Account != "root" {
		t.Errorf("asset passed to RunDirect has account %q, want root", h.directCalls[0].asset.Account)
	}
}

func TestSFTPPolicyParsing(t *testing.T) {
	cases := []struct {
		name            string
		args            []string
		wantPolicy      transfer.ChunkPolicy
		wantSplitPolicy transfer.ChunkSplitPolicy
	}{
		{name: "defaults", args: nil, wantPolicy: transfer.ChunkPolicyFull, wantSplitPolicy: transfer.ChunkSplitSeek},
		{name: "full_and_seek", args: []string{"-p", "full", "--split-policy", "seek"}, wantPolicy: transfer.ChunkPolicyFull, wantSplitPolicy: transfer.ChunkSplitSeek},
		{name: "files_only", args: []string{"-p", "files_only"}, wantPolicy: transfer.ChunkPolicyFilesOnly, wantSplitPolicy: transfer.ChunkSplitSeek},
		{name: "policy_uppercase", args: []string{"-p", "FILES_ONLY"}, wantPolicy: transfer.ChunkPolicyFilesOnly, wantSplitPolicy: transfer.ChunkSplitSeek},
		{name: "split_uppercase", args: []string{"--split-policy", "SPLIT-FILES"}, wantPolicy: transfer.ChunkPolicyFull, wantSplitPolicy: transfer.ChunkSplitFiles},
		{name: "empty_policy_is_full", args: []string{"-p", ""}, wantPolicy: transfer.ChunkPolicyFull, wantSplitPolicy: transfer.ChunkSplitSeek},
		{name: "empty_split_is_seek", args: []string{"--split-policy", ""}, wantPolicy: transfer.ChunkPolicyFull, wantSplitPolicy: transfer.ChunkSplitSeek},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			code := h.run(sftpUploadArgs(h.configPath, tc.args...)...)
			h.requireExit(code, 0)
			if len(h.directCalls) != 1 {
				t.Fatalf("direct transfer calls = %d, want 1", len(h.directCalls))
			}
			got := h.directCalls[0].opts
			if got.Policy != tc.wantPolicy {
				t.Errorf("Policy = %q, want %q", got.Policy, tc.wantPolicy)
			}
			if got.SplitPolicy != tc.wantSplitPolicy {
				t.Errorf("SplitPolicy = %q, want %q", got.SplitPolicy, tc.wantSplitPolicy)
			}
		})
	}
}

func TestSFTPValidationBeforeNetwork(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "parallel_zero", args: []string{"-j", "0", "local.bin", "web-01@fake:/r"}, wantErr: "--parallel"},
		{name: "parallel_negative", args: []string{"--parallel=-1", "local.bin", "web-01@fake:/r"}, wantErr: "--parallel"},
		{name: "parallel_not_a_number", args: []string{"-j", "lots", "local.bin", "web-01@fake:/r"}, wantErr: "invalid argument"},
		{name: "policy_bogus", args: []string{"-p", "bogus", "local.bin", "web-01@fake:/r"}, wantErr: "chunk policy"},
		{name: "split_policy_bogus", args: []string{"--split-policy", "bogus", "local.bin", "web-01@fake:/r"}, wantErr: "split policy"},
		{name: "missing_both_args", args: []string{}, wantErr: "exactly two arguments"},
		{name: "missing_dst", args: []string{"local.bin"}, wantErr: "exactly two arguments"},
		{name: "extra_arg", args: []string{"a", "b", "c"}, wantErr: "exactly two arguments"},
		{name: "both_local", args: []string{"local.bin", "other.bin"}, wantErr: "remote"},
		{name: "empty_remote_path", args: []string{"local.bin", "web-01@fake:"}, wantErr: "remote path is empty"},
		{name: "empty_remote_asset", args: []string{"local.bin", ":path"}, wantErr: "asset name is empty"},
		{name: "unknown_flag", args: []string{"--nope", "local.bin", "web-01@fake:/r"}, wantErr: "unknown flag"},
		// Relay specs go through the same up-front flag/spec validation
		// before any config or network access.
		{name: "relay_parallel_zero", args: []string{"-j", "0", "src@one:/a", "dst@two:/b"}, wantErr: "--parallel"},
		{name: "relay_bad_policy", args: []string{"-p", "bogus", "src@one:/a", "dst@two:/b"}, wantErr: "chunk policy"},
		{name: "relay_bad_split_policy", args: []string{"--split-policy", "bogus", "src@one:/a", "dst@two:/b"}, wantErr: "split policy"},
		{name: "relay_malformed_source", args: []string{"src@one:", "dst@two:/b"}, wantErr: "remote path is empty"},
		{name: "relay_malformed_destination", args: []string{"src@one:/a", "dst@two:"}, wantErr: "remote path is empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			args := append([]string{"sftp", "--config", h.configPath}, tc.args...)
			code := h.run(args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || len(h.directCalls) != 0 || len(h.relayTransferCalls) != 0 || h.openCalls != 0 {
				t.Errorf("invalid sftp invocation contacted the network: login=%d direct=%d relay=%d open=%d",
					h.loginCalls, len(h.directCalls), len(h.relayTransferCalls), h.openCalls)
			}
		})
	}
}

func TestSFTPHelpDocumentsWindowsLocalPaths(t *testing.T) {
	h := newHarness(t)
	code := h.run("sftp", "--help")
	h.requireExit(code, 0)
	for _, want := range []string{
		"Windows",
		`C:\data\report.pdf`,
		`\\server\share\report.pdf`,
		"C@server:/path",
		"C@:/path",
		"local sides",
	} {
		requireContains(t, "sftp help", h.out(), want)
	}
	if h.errOut() != "" {
		t.Errorf("sftp --help wrote to stderr: %q", h.errOut())
	}
	if h.loginCalls != 0 {
		t.Error("sftp --help contacted the server")
	}
}

// newRelayHarness returns a harness with a two-server config ("one" is the
// default, "two" is the second server) and a distinct fake session per server,
// so relay tests can verify that each endpoint is authenticated and resolved
// independently.
func newRelayHarness(t *testing.T) (*testHarness, *fakeSession, *fakeSession) {
	t.Helper()
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	sOne := &fakeSession{baseURL: "https://one.invalid", sessionID: "session-one"}
	sTwo := &fakeSession{baseURL: "https://two.invalid", sessionID: "session-two"}
	h.sessionByServer = map[string]*fakeSession{"one": sOne, "two": sTwo}
	return h, sOne, sTwo
}

// requireRelayError asserts a clean relay endpoint failure: nothing on stdout,
// an Error line on stderr carrying the expected relay side and cause, no call
// to the relay (or direct) engine, and no leaked credentials.
func requireRelayError(t *testing.T, h *testHarness, wants ...string) {
	t.Helper()
	if h.out() != "" {
		t.Errorf("relay failure wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	for _, want := range wants {
		requireContains(t, "stderr", h.errOut(), want)
	}
	requireNotContains(t, "stderr", h.errOut(), "panic:")
	requireNotContains(t, "stderr", h.errOut(), "Transfer complete")
	if len(h.relayTransferCalls) != 0 {
		t.Errorf("relay engine was called %d time(s) despite an endpoint failure", len(h.relayTransferCalls))
	}
	if len(h.directCalls) != 0 {
		t.Error("relay failure invoked the direct transfer engine")
	}
	requireNotContains(t, "combined", h.combined(), "pass-one-secret")
	requireNotContains(t, "combined", h.combined(), "pass-two-secret")
}

func TestSFTPRelayRoutesBothEndpoints(t *testing.T) {
	cases := []struct {
		name             string
		src              string
		dst              string
		wantSrcSession   string
		wantDstSession   string
		wantLoginServers []string
	}{
		{
			name: "distinct_servers", src: "src@one:/data/a.bin", dst: "dst@two:/backup/a.bin",
			wantSrcSession: "one", wantDstSession: "two", wantLoginServers: []string{"one", "two"},
		},
		{
			name: "source_uses_default_server", src: "src:/data/a.bin", dst: "dst@two:/backup/a.bin",
			wantSrcSession: "one", wantDstSession: "two", wantLoginServers: []string{"one", "two"},
		},
		{
			name: "destination_uses_default_server", src: "src@two:/data/a.bin", dst: "dst:/backup/a.bin",
			wantSrcSession: "two", wantDstSession: "one", wantLoginServers: []string{"two", "one"},
		},
		{
			name: "both_use_default_server", src: "src:/data/a.bin", dst: "dst:/backup/a.bin",
			wantSrcSession: "one", wantDstSession: "one", wantLoginServers: []string{"one", "one"},
		},
		{
			name: "same_explicit_server", src: "src@two:/data/a.bin", dst: "dst@two:/backup/a.bin",
			wantSrcSession: "two", wantDstSession: "two", wantLoginServers: []string{"two", "two"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, sOne, sTwo := newRelayHarness(t)
			sessions := map[string]*fakeSession{"one": sOne, "two": sTwo}
			wantSrc := sessions[tc.wantSrcSession]
			wantDst := sessions[tc.wantDstSession]

			code := h.run("sftp", "--config", h.configPath, tc.src, tc.dst)
			h.requireExit(code, 0)

			if len(h.loginServers) != len(tc.wantLoginServers) {
				t.Fatalf("login servers = %+v, want %v", h.loginServers, tc.wantLoginServers)
			}
			for i, want := range tc.wantLoginServers {
				if h.loginServers[i].Name != want {
					t.Errorf("login %d server = %q, want %q", i, h.loginServers[i].Name, want)
				}
			}
			if h.loginCalls != len(tc.wantLoginServers) {
				t.Errorf("login calls = %d, want %d (one per relay endpoint)", h.loginCalls, len(tc.wantLoginServers))
			}
			if h.lastLoginOpts.MFA == nil {
				t.Error("relay login was not given the normal MFA prompt callback")
			}

			// Each endpoint's resolution happens on its own authenticated
			// session, with no account or protocol override.
			wantResolves := map[*fakeSession][]resolveCall{}
			wantResolves[wantSrc] = append(wantResolves[wantSrc], resolveCall{name: "src"})
			wantResolves[wantDst] = append(wantResolves[wantDst], resolveCall{name: "dst"})
			for name, session := range sessions {
				want := wantResolves[session]
				if len(session.resolveCalls) != len(want) {
					t.Errorf("session %s resolve calls = %+v, want %+v", name, session.resolveCalls, want)
					continue
				}
				for i := range want {
					if session.resolveCalls[i] != want[i] {
						t.Errorf("session %s resolve call %d = %+v, want %+v", name, i, session.resolveCalls[i], want[i])
					}
				}
			}

			if len(h.relayTransferCalls) != 1 {
				t.Fatalf("relay calls = %d, want 1", len(h.relayTransferCalls))
			}
			if len(h.directCalls) != 0 {
				t.Error("relay spec invoked the direct transfer engine")
			}
			call := h.relayTransferCalls[0]
			if call.srcSession != wantSrc {
				t.Errorf("relay source session was not the session authenticated to %q", tc.wantSrcSession)
			}
			if call.dstSession != wantDst {
				t.Errorf("relay destination session was not the session authenticated to %q", tc.wantDstSession)
			}
			if call.srcAsset.Name != "src" || call.srcAsset.Account != "@USER" || call.srcAsset.Protocol != "ssh" {
				t.Errorf("relay source asset = %+v, want resolved src asset", call.srcAsset)
			}
			if call.dstAsset.Name != "dst" || call.dstAsset.Account != "@USER" || call.dstAsset.Protocol != "ssh" {
				t.Errorf("relay destination asset = %+v, want resolved dst asset", call.dstAsset)
			}

			// The parsed relay spec reaches the engine unchanged (its
			// asset/server fields are informational; the resolved
			// sessions/assets above carry the real endpoints).
			parsed, err := transfer.ParseTransferSpec(tc.src, tc.dst)
			if err != nil || parsed.Relay == nil {
				t.Fatalf("ParseTransferSpec(%q, %q) = %+v, %v", tc.src, tc.dst, parsed, err)
			}
			if call.spec != *parsed.Relay {
				t.Errorf("relay spec = %+v, want %+v", call.spec, *parsed.Relay)
			}

			opts := call.opts
			if opts.Workers != 4 || opts.Policy != transfer.ChunkPolicyFull ||
				opts.SplitPolicy != transfer.ChunkSplitSeek || opts.Chroot != "./" {
				t.Errorf("relay options = Workers:%d Policy:%q SplitPolicy:%q Chroot:%q, want defaults",
					opts.Workers, opts.Policy, opts.SplitPolicy, opts.Chroot)
			}
			if opts.Connector != nil || opts.Progress != nil {
				t.Error("relay options must leave Connector and Progress nil")
			}
			if opts.Status == nil {
				t.Fatal("relay Status callback is nil")
			}
			opts.Status("relay-status-marker")
			requireContains(t, "stderr", h.errOut(), "relay-status-marker\n")
			requireNotContains(t, "stdout", h.out(), "relay-status-marker")

			wantSummary := "Transfer complete: relay, 1 file(s), 77 bytes (1 task(s), 4 worker(s))\n"
			if h.out() != wantSummary {
				t.Errorf("stdout = %q, want %q", h.out(), wantSummary)
			}
			requireNotContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "combined", h.combined(), "pass-one-secret")
			requireNotContains(t, "combined", h.combined(), "pass-two-secret")
		})
	}
}

func TestSFTPRelayOptionsAccountAndStatus(t *testing.T) {
	h, sOne, sTwo := newRelayHarness(t)
	h.runRelay = func(
		_ context.Context,
		srcSession jumpserver.Session, srcAsset jumpserver.Asset,
		dstSession jumpserver.Session, dstAsset jumpserver.Asset,
		spec transfer.RelaySpec, opts transfer.Options,
	) (transfer.Summary, error) {
		if srcSession != sOne || dstSession != sTwo {
			t.Errorf("RunRelay sessions = %v/%v, want the source/destination sessions", srcSession, dstSession)
		}
		opts.Status("[verify] round 1: computing md5sum on both sides ...")
		opts.Status("[OK] Relay complete: 2048 bytes (2 file(s), 2 workers).")
		return transfer.Summary{Direction: "relay", Files: 2, Tasks: 4, Workers: 2, TotalBytes: 2048}, nil
	}

	code := h.run(
		"sftp", "--config", h.configPath,
		"--account", "root", "-j", "2", "-p", "files_only",
		"--split-policy", "split-files", "--chroot", "/data",
		"--no-verify", "-R", "--skip-hidden",
		"src@one:/tree/", "dst@two:/backup/",
	)
	h.requireExit(code, 0)

	// --account applies to both relay endpoints; there is no protocol override.
	wantOne := resolveCall{name: "src", account: "root"}
	if len(sOne.resolveCalls) != 1 || sOne.resolveCalls[0] != wantOne {
		t.Errorf("source resolve calls = %+v, want %+v", sOne.resolveCalls, wantOne)
	}
	wantTwo := resolveCall{name: "dst", account: "root"}
	if len(sTwo.resolveCalls) != 1 || sTwo.resolveCalls[0] != wantTwo {
		t.Errorf("destination resolve calls = %+v, want %+v", sTwo.resolveCalls, wantTwo)
	}
	if len(h.relayTransferCalls) != 1 {
		t.Fatalf("relay calls = %d, want 1", len(h.relayTransferCalls))
	}
	if len(h.directCalls) != 0 {
		t.Error("relay spec invoked the direct transfer engine")
	}
	call := h.relayTransferCalls[0]
	if call.srcAsset.Account != "root" || call.dstAsset.Account != "root" {
		t.Errorf("relay assets accounts = %q/%q, want root on both sides",
			call.srcAsset.Account, call.dstAsset.Account)
	}
	wantSpec := transfer.RelaySpec{
		SrcAsset: "src", SrcServer: "one", SrcPath: "/tree/",
		DstAsset: "dst", DstServer: "two", DstPath: "/backup/",
	}
	if call.spec != wantSpec {
		t.Errorf("relay spec = %+v, want %+v", call.spec, wantSpec)
	}
	opts := call.opts
	if opts.Workers != 2 || opts.Policy != transfer.ChunkPolicyFilesOnly ||
		opts.SplitPolicy != transfer.ChunkSplitFiles || opts.Chroot != "/data" {
		t.Errorf("relay options = Workers:%d Policy:%q SplitPolicy:%q Chroot:%q",
			opts.Workers, opts.Policy, opts.SplitPolicy, opts.Chroot)
	}
	if !opts.NoVerify || !opts.Recursive || !opts.SkipHidden {
		t.Errorf("relay boolean options = NoVerify:%v Recursive:%v SkipHidden:%v, want all true",
			opts.NoVerify, opts.Recursive, opts.SkipHidden)
	}
	if opts.Connector != nil || opts.Progress != nil {
		t.Error("relay options must leave Connector and Progress nil")
	}

	wantStdout := "Transfer complete: relay, 2 file(s), 2048 bytes (4 task(s), 2 worker(s))\n"
	if h.out() != wantStdout {
		t.Errorf("stdout = %q, want exactly %q", h.out(), wantStdout)
	}
	requireContains(t, "stderr", h.errOut(), "[verify] round 1: computing md5sum on both sides ...")
	requireContains(t, "stderr", h.errOut(), "[OK] Relay complete: 2048 bytes (2 file(s), 2 workers).")
	requireNotContains(t, "stdout", h.out(), "[verify]")
	requireNotContains(t, "stderr", h.errOut(), "Transfer complete:")
	requireNotContains(t, "combined", h.combined(), "pass-one-secret")
	requireNotContains(t, "combined", h.combined(), "pass-two-secret")
}

func TestSFTPRelayEndpointErrors(t *testing.T) {
	t.Run("source_login_failure", func(t *testing.T) {
		h, _, _ := newRelayHarness(t)
		h.loginErrByServer = map[string]error{
			"one": &jumpserver.AuthError{Op: "API login", Message: "API login failed: source credentials rejected"},
		}
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay source:", "source credentials rejected")
		if h.loginCalls != 1 || len(h.loginServers) != 1 || h.loginServers[0].Name != "one" {
			t.Errorf("login servers = %+v, want only the source server", h.loginServers)
		}
	})

	t.Run("destination_login_failure", func(t *testing.T) {
		h, _, _ := newRelayHarness(t)
		h.loginErrByServer = map[string]error{
			"two": &jumpserver.AuthError{Op: "API login", Message: "API login failed: destination credentials rejected"},
		}
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay destination:", "destination credentials rejected")
		if h.loginCalls != 2 || len(h.loginServers) != 2 || h.loginServers[0].Name != "one" || h.loginServers[1].Name != "two" {
			t.Errorf("login servers = %+v, want source then destination", h.loginServers)
		}
	})

	t.Run("source_asset_not_found", func(t *testing.T) {
		h, sOne, _ := newRelayHarness(t)
		sOne.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("sftp", "--config", h.configPath, "ghost@one:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay source:", "not found", "ghost")
		if h.loginCalls != 1 {
			t.Errorf("login calls = %d, want 1 (destination must not be attempted)", h.loginCalls)
		}
	})

	t.Run("destination_asset_not_found", func(t *testing.T) {
		h, _, sTwo := newRelayHarness(t)
		sTwo.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "ghost@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay destination:", "not found", "ghost")
		if h.loginCalls != 2 {
			t.Errorf("login calls = %d, want 2 (source then destination)", h.loginCalls)
		}
	})

	t.Run("source_resolve_error", func(t *testing.T) {
		h, sOne, _ := newRelayHarness(t)
		sOne.resolveErr = errFake
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay source:", "injected fake failure")
		if h.loginCalls != 1 {
			t.Errorf("login calls = %d, want 1", h.loginCalls)
		}
	})

	t.Run("destination_resolve_error", func(t *testing.T) {
		h, _, sTwo := newRelayHarness(t)
		sTwo.resolveErr = errFake
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay destination:", "injected fake failure")
		if h.loginCalls != 2 {
			t.Errorf("login calls = %d, want 2", h.loginCalls)
		}
	})

	t.Run("unknown_source_server", func(t *testing.T) {
		h, _, _ := newRelayHarness(t)
		code := h.run("sftp", "--config", h.configPath, "src@nosuch:/a", "dst@two:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay source:", "not found", "available: one, two")
		if h.loginCalls != 0 {
			t.Errorf("login calls = %d, want 0", h.loginCalls)
		}
	})

	t.Run("unknown_destination_server", func(t *testing.T) {
		h, _, _ := newRelayHarness(t)
		code := h.run("sftp", "--config", h.configPath, "src@one:/a", "dst@nosuch:/b")
		h.requireExit(code, 1)
		requireRelayError(t, h, "relay destination:", "not found", "available: one, two")
		if h.loginCalls != 1 || len(h.loginServers) != 1 || h.loginServers[0].Name != "one" {
			t.Errorf("login servers = %+v, want only the source server", h.loginServers)
		}
	})

	for _, side := range []string{"source", "destination"} {
		t.Run("default_server_missing_for_"+side, func(t *testing.T) {
			h, _, _ := newRelayHarness(t)
			h.writeConfig(`version: 1.0
default: ""
servers:
  one:
    host: one.invalid
    username: u1
    password: pass-one-secret
    otp_secret: ""
  two:
    host: two.invalid
    username: u2
    password: pass-two-secret
    otp_secret: ""
`)
			src, dst := "src:/a", "dst@two:/b"
			wantLogins := 0
			if side == "destination" {
				src, dst = "src@one:/a", "dst:/b"
				wantLogins = 1
			}
			code := h.run("sftp", "--config", h.configPath, src, dst)
			h.requireExit(code, 1)
			requireRelayError(t, h, "relay "+side+":", "no default server")
			if h.loginCalls != wantLogins {
				t.Errorf("login calls = %d, want %d", h.loginCalls, wantLogins)
			}
		})
	}

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("sftp", "--config", h.configPath, "src@fake:/a", "dst@fake:/b")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("missing config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		if h.loginCalls != 0 || len(h.relayTransferCalls) != 0 || len(h.directCalls) != 0 {
			t.Errorf("missing config triggered work: login=%d relay=%d direct=%d",
				h.loginCalls, len(h.relayTransferCalls), len(h.directCalls))
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("relay created the missing config file")
		}
	})
}

func TestSFTPRelayEngineError(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantErr string
	}{
		{
			name:    "typed_not_found",
			err:     fmt.Errorf("%w: source path does not exist", transfer.ErrNotFound),
			wantErr: "source path does not exist",
		},
		{
			name:    "generic_error",
			err:     errors.New("destination connection refused"),
			wantErr: "destination connection refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newRelayHarness(t)
			h.runRelay = func(
				context.Context,
				jumpserver.Session, jumpserver.Asset,
				jumpserver.Session, jumpserver.Asset,
				transfer.RelaySpec, transfer.Options,
			) (transfer.Summary, error) {
				return transfer.Summary{}, tc.err
			}
			code := h.run("sftp", "--config", h.configPath, "src@one:/missing", "dst@two:/backup/")
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("relay engine failure wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireContains(t, "stderr", h.errOut(), "sftp relay:")
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "Transfer complete")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if len(h.relayTransferCalls) != 1 {
				t.Errorf("relay calls = %d, want 1", len(h.relayTransferCalls))
			}
			if len(h.directCalls) != 0 {
				t.Error("relay engine failure invoked the direct transfer engine")
			}
			requireNotContains(t, "combined", h.combined(), "pass-one-secret")
			requireNotContains(t, "combined", h.combined(), "pass-two-secret")
		})
	}
}

func TestSFTPErrors(t *testing.T) {
	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("sftp", "--config", h.configPath, "local.bin", "web-01@nosuch:/r")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown server wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "available: fake")
		if h.loginCalls != 0 || len(h.directCalls) != 0 {
			t.Error("unknown server triggered a login or transfer")
		}
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("sftp", "--config", h.configPath, "local.bin", "web-01@fake:/r")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("missing config wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		if h.loginCalls != 0 || len(h.directCalls) != 0 {
			t.Error("missing config triggered a login or transfer")
		}
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("sftp created the missing config file")
		}
	})

	t.Run("login_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		code := h.run(sftpUploadArgs(h.configPath)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("login failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "bad credentials")
		if len(h.directCalls) != 0 {
			t.Error("login failure still ran the transfer")
		}
		requireNotContains(t, "combined", h.combined(), "secret-password-value")
	})

	t.Run("unknown_asset", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = &jumpserver.AssetNotFoundError{Name: "ghost"}
		code := h.run("sftp", "--config", h.configPath, "local.bin", "ghost@fake:/r")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown asset wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireContains(t, "stderr", h.errOut(), "ghost")
		if len(h.directCalls) != 0 {
			t.Error("unknown asset still ran the transfer")
		}
	})

	t.Run("resolve_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.resolveErr = errFake
		code := h.run(sftpUploadArgs(h.configPath)...)
		h.requireExit(code, 1)
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "injected fake failure")
		if len(h.directCalls) != 0 {
			t.Error("resolve error still ran the transfer")
		}
	})

	t.Run("transfer_typed_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.runDirect = func(context.Context, jumpserver.Session, jumpserver.Asset, transfer.TransferSpec, transfer.Options) (transfer.Summary, error) {
			return transfer.Summary{}, fmt.Errorf("%w: disk full", transfer.ErrLocalIO)
		}
		code := h.run(sftpUploadArgs(h.configPath)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("transfer failure wrote to stdout (summary must be suppressed): %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "disk full")
		requireContains(t, "stderr", h.errOut(), "sftp:")
		requireNotContains(t, "stderr", h.errOut(), "Transfer complete")
	})

	t.Run("transfer_generic_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.runDirect = func(context.Context, jumpserver.Session, jumpserver.Asset, transfer.TransferSpec, transfer.Options) (transfer.Summary, error) {
			return transfer.Summary{}, errors.New("remote md5 command failed")
		}
		code := h.run(sftpUploadArgs(h.configPath)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("transfer failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "remote md5 command failed")
	})
}

func TestSFTPStatusAndSummaryStreams(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.runDirect = func(_ context.Context, _ jumpserver.Session, _ jumpserver.Asset, _ transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error) {
		opts.Status("[verify] round 1: computing md5sum on both sides ...")
		opts.Status("[OK] Upload complete: 1024 bytes (2 file(s), 2 workers).")
		return transfer.Summary{Direction: "upload", Files: 2, Tasks: 3, Workers: 2, TotalBytes: 1024}, nil
	}

	code := h.run(sftpUploadArgs(h.configPath, "-j", "2")...)
	h.requireExit(code, 0)

	wantStdout := "Transfer complete: upload, 2 file(s), 1024 bytes (3 task(s), 2 worker(s))\n"
	if h.out() != wantStdout {
		t.Errorf("stdout = %q, want exactly the completion summary %q", h.out(), wantStdout)
	}
	requireContains(t, "stderr", h.errOut(), "[verify] round 1: computing md5sum on both sides ...")
	requireContains(t, "stderr", h.errOut(), "[OK] Upload complete: 1024 bytes (2 file(s), 2 workers).")
	requireNotContains(t, "stdout", h.out(), "[verify]")
	requireNotContains(t, "stdout", h.out(), "[OK] Upload complete")
	requireNotContains(t, "stderr", h.errOut(), "Transfer complete:")
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
}
