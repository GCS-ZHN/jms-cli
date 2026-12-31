package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// remoteExitError carries a remote command's non-zero exit status through
// Cobra so Run can propagate it as the process exit code without printing a
// generic error line.
type remoteExitError struct {
	// Code is the remote command's exit status (1-255).
	Code int
}

// Error implements error.
func (e remoteExitError) Error() string {
	return fmt.Sprintf("remote command exited with status %d", e.Code)
}

// execOptions holds the flags of `exec`. Only flags before the target are
// interpreted; pflag stops at the first positional argument.
type execOptions struct {
	backend  string
	timeout  int
	account  string
	protocol string
	via      string
}

// newExecCommand builds `jms exec [flags] <target> [command...]`.
func newExecCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &execOptions{}
	cmd := &cobra.Command{
		Use:   "exec [flags] <target> [command...]",
		Short: "Execute a command on a remote asset",
		Long: `Execute a command on a remote asset over an SSH exec channel.

The target is <asset> or <asset>@<server>; the last "@" splits the asset from
the server alias, and an omitted server uses the default server.

Flags for exec must appear before the target. Every token after the target is
part of the remote command, verbatim — including tokens that start with "-"
and "--". Use "--" before the target to end exec's own flags explicitly.

Backends:
  -b ssh        KoKo SSH terminal (separate stdout and stderr streams)
  -b ws         KoKo WebSocket terminal ("websocket" is accepted as an alias)
  -b auto       SSH first; WebSocket only if SSH setup fails (default)

Use --via tunnel to reuse a live SSH tunnel instead of opening a direct
connection. --via tunnel cannot be combined with an explicit --backend:
the tunnel owns the transport.

The transport registry selects the backend and the CLI logs the backend that
was actually opened. With -b ws, KoKo's WebSocket terminal merges remote stdout
and stderr into one stream: that output is returned as stdout and written to
stdout on success (or to stderr when the remote command exits non-zero, like
all captured output). WebSocket output cannot be split into separate streams.

Exit status:
  0    the remote command succeeded
  1    runtime, authentication, configuration or connection failure
  2    invalid usage (unknown flag/command, missing command, bad backend)
  N    the remote command exited with status N (stdout and stderr are both
       written to stderr in that case)`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usagef("exec requires a target and a command: jms exec [flags] <target> <command...>")
			}
			if len(args) == 1 {
				return usagef("exec requires a command to run on %q: jms exec [flags] <target> <command...>", args[0])
			}
			if args[0] == "" {
				return usagef("exec target must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateVia(opts.via, cmd.Flags().Changed("backend")); err != nil {
				return err
			}
			return runExec(cmd.Context(), deps, rootOpts.configPath, args[0], args[1:], opts)
		},
	}
	cmd.Flags().StringVarP(&opts.backend, "backend", "b", "auto",
		"terminal backend: auto, ssh, or ws (websocket is an alias for ws)")
	cmd.Flags().IntVarP(&opts.timeout, "timeout", "t", 30, "command timeout in seconds")
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias override")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "protocol override")
	cmd.Flags().StringVar(&opts.via, "via", "", "transport route: tunnel (reuse a persistent SSH tunnel)")
	// Remote command tokens must never be consumed as exec flags: parsing
	// stops at the first positional argument (the target).
	cmd.Flags().SetInterspersed(false)
	return cmd
}

// runExec resolves the target, opens the SSH terminal, runs the joined command
// with an overall timeout, and maps the outcome to output and an exit status.
func runExec(
	ctx context.Context,
	deps Deps,
	configPath, targetSpec string,
	commandArgs []string,
	opts *execOptions,
) error {
	backend, err := parseBackend(opts.backend)
	if err != nil {
		return err
	}
	if opts.timeout <= 0 {
		return usagef("invalid timeout %d: must be a positive number of seconds", opts.timeout)
	}
	target := ParseTarget(targetSpec)
	if target.Asset == "" {
		return usagef("exec target must not be empty")
	}
	// A non-interactive exec has no terminal relay to own local signals. Watch
	// termination signals here so the first signal cancels the in-flight
	// command and lets the transport close its remote session/process instead
	// of killing the local client and orphaning the remote command.
	signalCtx, stopSignals := interactiveContext(ctx, deps.NotifySignals)
	defer stopSignals()
	ctx = signalCtx
	if opts.via == viaTunnel {
		return runExecTunnel(ctx, deps, configPath, target, commandArgs, opts)
	}

	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	server, err := resolveServer(store, target.Server)
	if err != nil {
		return err
	}
	session, err := authenticate(ctx, deps, server, newPrompter(deps))
	if err != nil {
		return err
	}

	slog.Info("Resolving asset", "asset", target.Asset, "server", server.Name)
	asset, err := session.ResolveAsset(ctx, target.Asset, opts.account, opts.protocol)
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return fmt.Errorf("asset %q not found on server %q: %w", target.Asset, server.Name, err)
		}
		return fmt.Errorf("resolve asset %q on server %q: %w", target.Asset, server.Name, err)
	}

	terminal, err := deps.OpenBackend(ctx, backend, session, asset)
	if err != nil {
		return fmt.Errorf("open %s terminal for asset %q on server %q: %w", backend, target.Asset, server.Name, err)
	}
	defer func() {
		if closeErr := terminal.Close(); closeErr != nil {
			slog.Debug("closing terminal failed", "error", closeErr)
		}
	}()
	// Log the backend that actually opened (auto may have fallen back), never
	// the requested name. Backend names are not secrets.
	slog.Info("Connected", "asset", asset.Name, "backend", terminal.BackendName())

	command := strings.Join(commandArgs, " ")
	timeout := time.Duration(opts.timeout) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, execErr := terminal.Execute(execCtx, command, transport.ExecOptions{Timeout: timeout})
	if execErr != nil {
		// Surface whatever the remote command already produced, then return
		// the transport/cancellation error for Run to report as "Error: ...".
		writeCapturedToStderr(deps.Stderr, result.Stdout, result.Stderr)
		return fmt.Errorf("execute command on %q: %w", target.Asset, execErr)
	}

	if result.ExitCode != 0 {
		// Propagate the remote exit status exactly, with no generic Error
		// line. Both captured streams go to stderr; stdout stays empty.
		writeCapturedToStderr(deps.Stderr, result.Stdout, result.Stderr)
		return remoteExitError{Code: result.ExitCode}
	}

	// Success: trimmed remote stdout with one trailing newline on stdout;
	// remote stderr (if any) verbatim on stderr, never mixed.
	fmt.Fprintln(deps.Stdout, strings.TrimSpace(string(result.Stdout)))
	if len(result.Stderr) > 0 {
		_, _ = deps.Stderr.Write(result.Stderr)
		if result.Stderr[len(result.Stderr)-1] != '\n' {
			_, _ = io.WriteString(deps.Stderr, "\n")
		}
	}
	return nil
}

// writeCapturedToStderr prints captured remote output to stderr: stdout first
// (trimmed with one trailing newline when non-empty), then stderr verbatim.
// It is used for non-zero remote exits and for output captured before a
// transport error; it never writes to stdout.
func writeCapturedToStderr(w io.Writer, stdout, stderr []byte) {
	if len(stdout) > 0 {
		fmt.Fprintln(w, strings.TrimSpace(string(stdout)))
	}
	if len(stderr) > 0 {
		_, _ = w.Write(stderr)
		if stderr[len(stderr)-1] != '\n' {
			_, _ = io.WriteString(w, "\n")
		}
	}
}
