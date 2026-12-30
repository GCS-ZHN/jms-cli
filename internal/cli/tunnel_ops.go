package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/GCS-ZHN/jms-cli/internal/bridge"
	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/terminaltransfer"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

// validateVia enforces the explicit transport selection. A tunnel owns its
// SSH transport, so combining it with an explicitly selected backend is a
// usage error rather than a silent preference.
func validateVia(via string, backendChanged bool) error {
	if via == "" {
		return nil
	}
	if via != viaTunnel {
		return usagef("unsupported --via %q: only \"tunnel\" is supported", via)
	}
	if backendChanged {
		return usagef("--via tunnel cannot be combined with --backend; the tunnel owns the transport")
	}
	return nil
}

func tunnelTargetSpec(target Target) string {
	if target.Server == "" {
		return target.Asset
	}
	return target.Asset + "@" + target.Server
}

// newTunnelUsageID groups all channels of one user-visible CLI operation so
// the owner counts it once.
func newTunnelUsageID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("fallback-%d-%d", os.Getpid(), time.Now().UnixNano())
}

func runExecTunnel(
	ctx context.Context,
	deps Deps,
	configPath string,
	target Target,
	commandArgs []string,
	opts *execOptions,
) error {
	client, err := findOrStartTunnel(ctx, deps, configPath, tunnelTargetSpec(target), tunnelStart{
		Account: opts.account, Protocol: opts.protocol,
		ServeCommand: defaultServeCommand,
		Required:     []string{rpc.CapExec}, Interactive: true,
	})
	if err != nil {
		return err
	}
	command := strings.Join(commandArgs, " ")
	op, err := client.Open(ctx, runtime.OperationSpec{
		Kind: runtime.OpExec, Command: command, LoginShell: false, CountUsage: true,
	})
	if err != nil {
		return fmt.Errorf("open tunnel command on %q: %w", target.Asset, err)
	}
	defer func() { _ = op.Close() }()

	type output struct {
		data []byte
		err  error
	}
	stdoutCh := make(chan output, 1)
	stderrCh := make(chan output, 1)
	go func() {
		data, err := io.ReadAll(op.Stdout())
		stdoutCh <- output{data: data, err: err}
	}()
	go func() {
		data, err := io.ReadAll(op.Stderr())
		stderrCh <- output{data: data, err: err}
	}()

	timeout := time.Duration(opts.timeout) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status, waitErr := op.Wait(execCtx)
	if waitErr != nil {
		// A timeout or cancellation ends this operation only. The runtime
		// never reopens or replays a command after it has started.
		op.Cancel()
		_ = op.Close()
	}
	stdout := <-stdoutCh
	stderr := <-stderrCh
	if waitErr != nil {
		writeCapturedToStderr(deps.Stderr, stdout.data, stderr.data)
		return fmt.Errorf("execute command on %q via tunnel: %w", target.Asset, waitErr)
	}
	if stdout.err != nil {
		return fmt.Errorf("read tunnel stdout for %q: %w", target.Asset, stdout.err)
	}
	if stderr.err != nil {
		return fmt.Errorf("read tunnel stderr for %q: %w", target.Asset, stderr.err)
	}
	if status.Code != 0 {
		writeCapturedToStderr(deps.Stderr, stdout.data, stderr.data)
		return remoteExitError{Code: status.Code}
	}
	fmt.Fprintln(deps.Stdout, strings.TrimSpace(string(stdout.data)))
	if len(stderr.data) > 0 {
		_, _ = deps.Stderr.Write(stderr.data)
		if stderr.data[len(stderr.data)-1] != '\n' {
			_, _ = io.WriteString(deps.Stderr, "\n")
		}
	}
	return nil
}

// terminalEnv builds the per-login terminal description from the real local
// invocation. Only the helper's explicit terminal allowlist is forwarded;
// unrelated local environment variables and credentials never cross.
func terminalEnv(environ []string, cols, rows int) runtime.OperationSpec {
	termName := ""
	dumb := false
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key == "TERM" {
			termName = strings.TrimSpace(value)
			dumb = strings.EqualFold(termName, "dumb")
			break
		}
	}
	if termName == "" || dumb || !validTermName(termName) {
		termName = rpc.DefaultTerm
	}
	env := rpc.CollectTerminalEnv(environ)
	if dumb {
		// A dumb local terminal must not advertise color capabilities after
		// falling back to a usable remote TERM name.
		delete(env, "COLORTERM")
		delete(env, "FORCE_COLOR")
		delete(env, "CLICOLOR_FORCE")
	}
	return runtime.OperationSpec{
		Kind: runtime.OpPTY, Term: termName, Cols: cols, Rows: rows, Env: env,
	}
}

func validTermName(value string) bool {
	if len(value) == 0 || len(value) > rpc.MaxTermLength {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e || value[i] == '=' {
			return false
		}
	}
	return true
}

func runLoginTunnel(ctx context.Context, deps Deps, configPath string, target Target, opts *loginOptions) error {
	var fd int
	if deps.StdinFile != nil {
		fd = int(deps.StdinFile.Fd())
	}
	if deps.StdinFile == nil || !term.IsTerminal(fd) {
		return fmt.Errorf("open tunnel terminal for %q: %w", target.Asset, console.ErrNotTerminal)
	}
	client, err := findOrStartTunnel(ctx, deps, configPath, tunnelTargetSpec(target), tunnelStart{
		Account: opts.account, Protocol: opts.protocol,
		ServeCommand: defaultServeCommand,
		Required:     []string{rpc.CapPTY}, Interactive: true,
	})
	if err != nil {
		return err
	}
	cols, rows := console.LocalSize(deps.StdinFile)
	spec := terminalEnv(os.Environ(), cols, rows)
	spec.CountUsage = true
	op, err := client.Open(ctx, spec)
	if err != nil {
		return fmt.Errorf("open tunnel terminal for %q: %w", target.Asset, err)
	}
	defer func() { _ = op.Close() }()
	interactiveCtx, stopSignals := interactiveContext(ctx, deps.NotifySignals)
	defer stopSignals()
	remote := &tunnelPTYRemote{op: op}
	var relayRemote console.Remote = remote
	if opts.trzsz {
		relayRemote, err = terminaltransfer.Trzsz(remote, terminaltransfer.Options{
			Columns:      int32(cols),
			DownloadPath: opts.downloadPath,
		})
		if err != nil {
			return fmt.Errorf("interactive tunnel session on %q: %w", target.Asset, err)
		}
	}
	if err := console.Relay(interactiveCtx, relayRemote, console.Options{
		In: deps.StdinFile, Out: deps.Stdout,
	}); err != nil {
		return fmt.Errorf("interactive tunnel session on %q: %w", target.Asset, err)
	}
	return nil
}

// tunnelPTYRemote adapts one runtime PTY operation to console.Remote.
type tunnelPTYRemote struct {
	op *runtime.Operation
}

func (t *tunnelPTYRemote) Read(p []byte) (int, error)  { return t.op.Stdout().Read(p) }
func (t *tunnelPTYRemote) Write(p []byte) (int, error) { return t.op.Stdin().Write(p) }
func (t *tunnelPTYRemote) Resize(cols, rows int) error { return t.op.Resize(cols, rows) }
func (t *tunnelPTYRemote) Close() error                { return t.op.Close() }

// tunnelBridgeProcess adapts one runtime stdio operation to bridge.RemoteProcess.
type tunnelBridgeProcess struct {
	op *runtime.Operation
}

func (p *tunnelBridgeProcess) Stdin() io.WriteCloser { return p.op.Stdin() }
func (p *tunnelBridgeProcess) Stdout() io.Reader     { return p.op.Stdout() }
func (p *tunnelBridgeProcess) Stderr() io.Reader     { return p.op.Stderr() }
func (p *tunnelBridgeProcess) Close() error          { return p.op.Close() }
func (p *tunnelBridgeProcess) Wait() error {
	status, err := p.op.Wait(context.Background())
	if err != nil {
		return err
	}
	if status.Code != 0 {
		return &bridge.ExitError{Code: status.Code}
	}
	return nil
}

func relayTunnelSSHPipe(ctx context.Context, client *runtime.Client, command string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	opener := bridge.ProcessOpenerFunc(func(ctx context.Context, remoteCommand string) (bridge.RemoteProcess, error) {
		op, err := client.Open(ctx, runtime.OperationSpec{
			Kind: runtime.OpStdio, Command: remoteCommand, LoginShell: false, CountUsage: true,
		})
		if err != nil {
			return nil, fmt.Errorf("open tunnel stdio operation: %w", err)
		}
		return &tunnelBridgeProcess{op: op}, nil
	})
	return bridge.RelayWith(ctx, opener, command, stdin, stdout, stderr)
}

func runSSHPipeTunnel(ctx context.Context, deps Deps, req sshPipeRequest) error {
	target := Target{Asset: req.Asset, Server: req.Server}
	client, err := findOrStartTunnel(ctx, deps, req.ConfigPath, tunnelTargetSpec(target), tunnelStart{
		Protocol: "ssh",
		Required: []string{rpc.CapStdio},
		// stdin is rsync's protocol stream and must never be read for MFA.
		Interactive: false,
	})
	if err != nil {
		return sshPipeFatal(deps, err)
	}
	code, err := relayTunnelSSHPipe(ctx, client, req.RemoteCommand, deps.Stdin, deps.Stdout, deps.Stderr)
	if err != nil {
		return sshPipeFatal(deps, err)
	}
	if code != 0 {
		return remoteExitError{Code: code}
	}
	return nil
}
