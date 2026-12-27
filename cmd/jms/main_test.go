package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	jms "github.com/GCS-ZHN/jms-cli"
	"github.com/GCS-ZHN/jms-cli/internal/cli"
	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// tokenRefusingSession is a minimal session used to prove that the production
// binary wires exec/login through the real transport registry: both real
// backends need a connection token before they dial, and this session refuses
// to create one. That exercises the registered backends without any network
// access, credentials or real JumpServer.
type tokenRefusingSession struct {
	tokenCalls int
}

func (s *tokenRefusingSession) BaseURL() string   { return "http://127.0.0.1:1" }
func (s *tokenRefusingSession) SessionID() string { return "test-session-id" }

func (s *tokenRefusingSession) ListAssets(context.Context, string, int) ([]jumpserver.Asset, error) {
	return nil, nil
}

func (s *tokenRefusingSession) ResolveAsset(_ context.Context, name, _, _ string) (jumpserver.Asset, error) {
	return jumpserver.Asset{ID: "asset-id", Name: name, Account: "@USER", Protocol: "ssh"}, nil
}

func (s *tokenRefusingSession) CreateConnectionToken(context.Context, jumpserver.Asset, string, string) (jumpserver.Token, error) {
	s.tokenCalls++
	return jumpserver.Token{}, errors.New("token creation refused by test session")
}

// TestBackendsLinkedInBinary verifies that the production entry point links
// both backend packages, so their init registration populates the registry.
func TestBackendsLinkedInBinary(t *testing.T) {
	names := transport.ListBackends()
	for _, want := range []string{"ssh", "ws"} {
		found := false
		for _, name := range names {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("registered backends = %v, missing %q (is the backend package imported for init?)", names, want)
			continue
		}
		caps := transport.BackendCapabilities(want)
		for _, wantCap := range []transport.Capability{
			transport.CapabilityExec,
			transport.CapabilityInteractive,
		} {
			got := false
			for _, capability := range caps {
				if capability == wantCap {
					got = true
					break
				}
			}
			if !got {
				t.Errorf("backend %q capabilities = %v, missing %q", want, caps, wantCap)
			}
		}
	}
}

// writeTempConfig writes a v1 plaintext config pointing at a local,
// unreachable address. The production OpenStore reads it without touching the
// OS keyring; Login is faked by the test.
func writeTempConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `version: 1.0
default: fake
servers:
  fake:
    host: http://127.0.0.1:1
    username: alice
    password: test-password-not-real
    otp_secret: ""
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

// TestProductionRegistryRoutesExecAndLogin runs the CLI with production
// dependencies (real registry OpenBackend, real config store) except for the
// network-facing Login. It proves that "ssh", "ws" and "auto" reach the real
// registered backends instead of failing with "unknown backend"/"no backend
// available", and that "auto" is forwarded once to the registry (which tries
// ssh, then ws, on setup failure).
func TestProductionRegistryRoutesExecAndLogin(t *testing.T) {
	configPath := writeTempConfig(t)
	session := &tokenRefusingSession{}

	run := func(args ...string) (code int, stdout, stderr string) {
		var outBuf, errBuf bytes.Buffer
		deps := cli.DefaultDeps()
		deps.Stdin = strings.NewReader("")
		deps.StdinFile = nil // never treat the test process stdin as a terminal
		deps.Stdout = &outBuf
		deps.Stderr = &errBuf
		// Only the network login is faked; OpenBackend stays the production
		// transport.OpenBackend over the binary's real registry.
		deps.Login = func(context.Context, config.Server, jumpserver.LoginOptions) (jumpserver.Session, error) {
			return session, nil
		}
		// Do not install process-wide signal handlers in the test binary.
		deps.NotifySignals = func() (<-chan os.Signal, func()) { return nil, func() {} }
		code = cli.Run(context.Background(), args, deps)
		return code, outBuf.String(), errBuf.String()
	}

	cases := []struct {
		name         string
		args         []string
		wantInStderr []string
	}{
		{
			name:         "exec_ssh",
			args:         []string{"exec", "--config", configPath, "-b", "ssh", "web-01@fake", "echo", "hi"},
			wantInStderr: []string{"Error:", "ssh: connection token failed"},
		},
		{
			name:         "exec_ws",
			args:         []string{"exec", "--config", configPath, "-b", "ws", "web-01@fake", "echo", "hi"},
			wantInStderr: []string{"Error:", "ws: connection token failed"},
		},
		{
			name:         "exec_auto",
			args:         []string{"exec", "--config", configPath, "-b", "auto", "web-01@fake", "echo", "hi"},
			wantInStderr: []string{"Error:", "all AUTO backends failed", "ssh:", "ws:"},
		},
		{
			name:         "login_ssh",
			args:         []string{"login", "--config", configPath, "-b", "ssh", "web-01@fake"},
			wantInStderr: []string{"Error:", "ssh: connection token failed"},
		},
		{
			name:         "login_ws",
			args:         []string{"login", "--config", configPath, "-b", "ws", "web-01@fake"},
			wantInStderr: []string{"Error:", "ws: connection token failed"},
		},
		{
			name:         "login_auto",
			args:         []string{"login", "--config", configPath, "-b", "auto", "web-01@fake"},
			wantInStderr: []string{"Error:", "all AUTO backends failed", "ssh:", "ws:"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session.tokenCalls = 0
			code, stdout, stderr := run(tc.args...)
			if code != cli.ExitRuntime {
				t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, cli.ExitRuntime, stdout, stderr)
			}
			if stdout != "" {
				t.Errorf("failed command wrote to stdout: %q", stdout)
			}
			lower := strings.ToLower(stderr)
			if strings.Contains(lower, "unknown backend") || strings.Contains(lower, "no backend available") {
				t.Errorf("production registry did not resolve the backend:\n%s", stderr)
			}
			for _, want := range tc.wantInStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr)
				}
			}
			if session.tokenCalls == 0 {
				t.Error("the registered backend never attempted to create a connection token")
			}
			if strings.Contains(stderr, "test-password-not-real") {
				t.Errorf("password leaked into stderr:\n%s", stderr)
			}
		})
	}
}

// TestProductionSftpAndSSHPipeWiring exercises the real DefaultDeps wiring for
// the two P1 transfer commands with only the network-facing Login faked:
//
//   - sftp: cli -> transfer.Direct -> transfer.SSHConnector -> ssh.Dial
//   - ssh-pipe: cli -> dialSSH -> ssh.Dial
//
// Both real paths stop at connection-token creation against the refusing test
// session, so no network, real server or credentials are involved. Reaching a
// token error proves the production dependencies (not just injected test
// fakes) are wired all the way to the SSH transport stack.
func TestProductionSftpAndSSHPipeWiring(t *testing.T) {
	configPath := writeTempConfig(t)
	localFile := filepath.Join(t.TempDir(), "local.bin")
	if err := os.WriteFile(localFile, []byte("test payload"), 0o600); err != nil {
		t.Fatalf("write local transfer file: %v", err)
	}
	session := &tokenRefusingSession{}

	run := func(args ...string) (code int, stdout, stderr string, mfaProvided bool, loginCount int) {
		var outBuf, errBuf bytes.Buffer
		deps := cli.DefaultDeps()
		deps.Stdin = strings.NewReader("")
		deps.StdinFile = nil
		deps.Stdout = &outBuf
		deps.Stderr = &errBuf
		// Only Login and signals are faked; RunDirect, RunRelay, Dial and
		// RelayBridge keep their production defaults.
		deps.Login = func(_ context.Context, _ config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
			mfaProvided = opts.MFA != nil
			loginCount++
			return session, nil
		}
		deps.NotifySignals = func() (<-chan os.Signal, func()) { return nil, func() {} }
		code = cli.Run(context.Background(), args, deps)
		return code, outBuf.String(), errBuf.String(), mfaProvided, loginCount
	}

	t.Run("sftp_reaches_transfer_engine_and_ssh_dial", func(t *testing.T) {
		session.tokenCalls = 0
		code, stdout, stderr, mfaProvided, loginCount := run(
			"sftp", "--config", configPath, localFile, "web-01@fake:/remote/local.bin")
		if code != cli.ExitRuntime {
			t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, cli.ExitRuntime, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("failed sftp transfer wrote to stdout: %q", stdout)
		}
		if !strings.Contains(stderr, "Error:") {
			t.Errorf("stderr missing the Error line:\n%s", stderr)
		}
		if !strings.Contains(stderr, "connection token failed") {
			t.Errorf("sftp did not reach the real SSH transfer connector (no token failure):\n%s", stderr)
		}
		lower := strings.ToLower(stderr)
		for _, bad := range []string{"unknown backend", "no backend available", "no such file"} {
			if strings.Contains(lower, bad) {
				t.Errorf("unexpected production wiring error %q:\n%s", bad, stderr)
			}
		}
		if !mfaProvided {
			t.Error("sftp login was not given the normal MFA prompt callback")
		}
		if loginCount != 1 {
			t.Errorf("sftp login count = %d, want 1", loginCount)
		}
		if session.tokenCalls == 0 {
			t.Error("sftp never attempted to create a connection token")
		}
	})

	t.Run("sftp_relay_reaches_transfer_relay_and_ssh_dial", func(t *testing.T) {
		session.tokenCalls = 0
		code, stdout, stderr, mfaProvided, loginCount := run(
			"sftp", "--config", configPath, "web-01@fake:/data/src.bin", "web-02@fake:/backup/dst.bin")
		if code != cli.ExitRuntime {
			t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, cli.ExitRuntime, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("failed sftp relay wrote to stdout: %q", stdout)
		}
		if !strings.Contains(stderr, "Error:") {
			t.Errorf("stderr missing the Error line:\n%s", stderr)
		}
		if !strings.Contains(stderr, "sftp relay:") {
			t.Errorf("relay engine failure was not wrapped as an sftp relay error:\n%s", stderr)
		}
		if !strings.Contains(stderr, "connection token failed") {
			t.Errorf("sftp relay did not reach the real relay engine/SSH dial (no token failure):\n%s", stderr)
		}
		lower := strings.ToLower(stderr)
		for _, bad := range []string{"not implemented", "not supported", "unsupported", "unknown backend", "no backend available"} {
			if strings.Contains(lower, bad) {
				t.Errorf("unexpected production relay error %q:\n%s", bad, stderr)
			}
		}
		if !mfaProvided {
			t.Error("sftp relay login was not given the normal MFA prompt callback")
		}
		// Both endpoints are resolved and authenticated independently before the
		// relay engine starts.
		if loginCount != 2 {
			t.Errorf("sftp relay login count = %d, want 2 (source and destination)", loginCount)
		}
		if session.tokenCalls == 0 {
			t.Error("sftp relay never attempted to create a connection token")
		}
	})

	t.Run("ssh_pipe_reaches_ssh_dial_without_mfa_prompt", func(t *testing.T) {
		session.tokenCalls = 0
		code, stdout, stderr, mfaProvided, loginCount := run(
			"ssh-pipe", "--config", configPath, "-l", "web-01", "fake", "echo", "hi")
		if code != cli.ExitRuntime {
			t.Fatalf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, cli.ExitRuntime, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("failed ssh-pipe wrote to stdout: %q", stdout)
		}
		if !strings.HasPrefix(stderr, "jms ssh-pipe: fatal: ") {
			t.Errorf("ssh-pipe setup failure did not use the single fatal line:\n%s", stderr)
		}
		if strings.Contains(stderr, "Error:") {
			t.Errorf("ssh-pipe setup failure printed a generic Error line:\n%s", stderr)
		}
		if !strings.Contains(stderr, "connection token failed") {
			t.Errorf("ssh-pipe did not reach the real SSH dial path (no token failure):\n%s", stderr)
		}
		if mfaProvided {
			t.Error("ssh-pipe login was given an MFA prompt callback; stdin must stay protocol-only")
		}
		if loginCount != 1 {
			t.Errorf("ssh-pipe login count = %d, want 1", loginCount)
		}
		if session.tokenCalls == 0 {
			t.Error("ssh-pipe never attempted to create a connection token")
		}
	})
}

// TestDefaultDepsVersionAndMCPHelp checks the production DefaultDeps wiring
// for the P2 command additions without starting a real MCP server or touching
// any config/keyring: --version comes from the public jms.Version variable and
// `mcp --help` prints usage without invoking RunMCP.
func TestDefaultDepsVersionAndMCPHelp(t *testing.T) {
	if cli.DefaultDeps().RunMCP == nil {
		t.Fatal("DefaultDeps().RunMCP is nil")
	}

	run := func(args ...string) (code int, stdout, stderr string) {
		var outBuf, errBuf bytes.Buffer
		deps := cli.DefaultDeps()
		deps.Stdin = strings.NewReader("")
		deps.StdinFile = nil
		deps.Stdout = &outBuf
		deps.Stderr = &errBuf
		code = cli.Run(context.Background(), args, deps)
		return code, outBuf.String(), errBuf.String()
	}

	t.Run("version_uses_public_jms_version", func(t *testing.T) {
		code, stdout, stderr := run("--version")
		want := "jms version " + jms.Version + "\n"
		if code != cli.ExitOK || stdout != want || stderr != "" {
			t.Errorf("--version = exit %d stdout %q stderr %q, want exit 0 stdout %q and empty stderr",
				code, stdout, stderr, want)
		}
	})

	t.Run("mcp_help_does_not_start_server", func(t *testing.T) {
		code, stdout, stderr := run("mcp", "--help")
		if code != cli.ExitOK {
			t.Fatalf("mcp --help exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		for _, want := range []string{"Model Context Protocol", "stdin/stdout", "JMS_CONFIG", "Usage:"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("mcp --help stdout missing %q:\n%s", want, stdout)
			}
		}
		if stderr != "" {
			t.Errorf("mcp --help wrote to stderr: %q", stderr)
		}
	})
}
