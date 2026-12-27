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
			if h.loginCalls != 0 || len(h.directCalls) != 0 || h.openCalls != 0 {
				t.Errorf("invalid sftp invocation contacted the network: login=%d direct=%d open=%d",
					h.loginCalls, len(h.directCalls), h.openCalls)
			}
		})
	}
}

func TestSFTPRelayNotImplemented(t *testing.T) {
	cases := []struct {
		name string
		src  string
		dst  string
	}{
		{name: "same_server", src: "web-01@fake:/a", dst: "db-01@fake:/b"},
		{name: "different_servers", src: "src@one:/a", dst: "dst@two:/b"},
		{name: "default_server", src: "web-01:/a", dst: "db-01:/b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			// Deliberately no config file: relay rejection must happen before
			// any config or network access.
			code := h.run("sftp", "--config", h.configPath, tc.src, tc.dst)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("relay error wrote to stdout: %q", h.out())
			}
			low := strings.ToLower(h.errOut())
			requireContains(t, "stderr", low, "error:")
			requireContains(t, "stderr", low, "relay")
			requireContains(t, "stderr", low, "not implemented")
			requireNotContains(t, "stderr", low, "config file not found")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || len(h.directCalls) != 0 {
				t.Errorf("relay spec triggered auth or a direct transfer: login=%d direct=%d",
					h.loginCalls, len(h.directCalls))
			}
			if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
				t.Error("relay rejection created the config file")
			}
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
