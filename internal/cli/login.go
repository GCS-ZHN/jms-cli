package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// loginOptions holds the flags of `login`.
type loginOptions struct {
	backend      string
	account      string
	protocol     string
	via          string
	trzsz        bool
	noTrzsz      bool
	downloadPath string
}

// newLoginCommand builds `jms login [flags] <target>`.
func newLoginCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &loginOptions{}
	cmd := &cobra.Command{
		Use:   "login [flags] <target>",
		Short: "Open an interactive terminal session on an asset (Ctrl+] to exit)",
		Long: `Open an interactive terminal session on an asset.

The target is <asset> or <asset>@<server>; the last "@" splits the asset from
the server alias, and an omitted server uses the default server. login takes
exactly one target and no remote command arguments.

The session runs until you press Ctrl+] or the remote shell closes. Ctrl+C is
forwarded to the remote shell; use Ctrl+] to disconnect. The console relay owns
raw mode/console input, resize handling and Ctrl+] and restores the local
terminal state before the command exits. On Windows, Ctrl+Break is a console
control event, not key input: it cannot be forwarded to the remote shell and
instead requests local cancellation like an external interrupt. External
termination signals (SIGTERM and SIGHUP, or an external SIGINT, on Linux and
macOS; an external interrupt or console close on Windows) cancel the session
gracefully so that restoration still happens; a second interrupt forces exit.

Backends:
  -b ssh        KoKo SSH terminal
  -b ws         KoKo WebSocket terminal ("websocket" is accepted as an alias)
  -b auto       SSH first; WebSocket only if SSH setup fails (default)

Use --via tunnel to reuse a live SSH tunnel and its real PTY. The terminal
type, color capabilities and initial size come from this invocation, not from
the daemon's startup environment. --via tunnel cannot be combined with an
explicit --backend.

Interactive SSH and tunnel sessions enable native trzsz support by default.
Remote trz/tsz commands then use a local file chooser and progress display
while file bytes travel through the existing session. The remote shell must
provide trz/tsz. WebSocket sessions do not support byte-transparent transfers
and continue without it. Use --no-trzsz to disable the integration.

The transport registry selects the backend; the CLI logs the backend that was
actually opened. Interactive login requires a real terminal on stdin (and, on
Windows, a real console on stdout as well); a non-TTY stdin fails cleanly with
exit code 1.

Examples:
  jms login web-01@prod
  jms login -b ws my-host
  jms login -b ssh --account root my-host@prod`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usagef("login requires a target: jms login [flags] <target>")
			}
			if len(args) > 1 {
				return usagef("login accepts exactly one target and no remote command, got %d arguments", len(args))
			}
			if args[0] == "" {
				return usagef("login target must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateVia(opts.via, cmd.Flags().Changed("backend")); err != nil {
				return err
			}
			if opts.noTrzsz {
				opts.trzsz = false
			}
			return runLogin(cmd.Context(), deps, rootOpts.configPath, args[0], opts)
		},
	}
	cmd.Flags().StringVarP(&opts.backend, "backend", "b", backendAuto,
		"terminal backend: auto, ssh, or ws (websocket is an alias for ws)")
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias override")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "protocol override")
	cmd.Flags().StringVar(&opts.via, "via", "", "transport route: tunnel (reuse a persistent SSH tunnel)")
	cmd.Flags().BoolVar(&opts.trzsz, "trzsz", true, "enable local trzsz integration (trz/tsz) in interactive SSH and tunnel sessions")
	cmd.Flags().BoolVar(&opts.noTrzsz, "no-trzsz", false, "disable local trzsz integration")
	cmd.Flags().StringVar(&opts.downloadPath, "download-path", "", "save trzsz downloads to this local directory instead of using the file chooser")
	return cmd
}

// runLogin resolves the target, opens a terminal through the registry and
// hands control to its interactive relay.
//
// The terminal is closed on every path. Error values are returned only after
// Interactive has restored local terminal state and Close has run, so Run
// prints the error on a sane terminal. Signal notification is stopped when the
// command returns.
func runLogin(ctx context.Context, deps Deps, configPath, targetSpec string, opts *loginOptions) error {
	backend, err := parseBackend(opts.backend)
	if err != nil {
		return err
	}
	target := ParseTarget(targetSpec)
	if target.Asset == "" {
		return usagef("login target must not be empty")
	}
	if opts.via == viaTunnel {
		return runLoginTunnel(ctx, deps, configPath, target, opts)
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

	// Watch termination signals from terminal setup through the interactive
	// session, so the console relay can restore local terminal state before
	// the process exits. stop is deferred so notification is always released.
	interactiveCtx, stopSignals := interactiveContext(ctx, deps.NotifySignals)
	defer stopSignals()

	terminal, err := deps.OpenBackend(interactiveCtx, backend, session, asset)
	if err != nil {
		return fmt.Errorf("open %s terminal for asset %q on server %q: %w", backend, target.Asset, server.Name, err)
	}
	defer func() {
		if closeErr := terminal.Close(); closeErr != nil {
			slog.Debug("closing terminal failed", "error", closeErr)
		}
	}()
	// Log the backend that actually opened (relevant for auto), never the
	// requested name. Backend names are not secrets.
	slog.Info("Connected", "asset", asset.Name, "backend", terminal.BackendName())

	interactive, ok := terminal.(transport.InteractiveTerminal)
	if !ok {
		return fmt.Errorf("backend %q does not support interactive sessions", terminal.BackendName())
	}
	slog.Info("Starting interactive session; press Ctrl+] to exit")

	var interactiveErr error
	if opts.trzsz {
		if withOptions, ok := terminal.(transport.InteractiveTerminalWithOptions); ok {
			interactiveErr = withOptions.InteractiveWithOptions(interactiveCtx, transport.InteractiveOptions{
				EnableTrzsz:       true,
				TrzszDownloadPath: opts.downloadPath,
			})
		} else {
			slog.Warn("trzsz is not available for this backend; continuing without terminal file transfers",
				"backend", terminal.BackendName())
			interactiveErr = interactive.Interactive(interactiveCtx)
		}
	} else {
		interactiveErr = interactive.Interactive(interactiveCtx)
	}
	if interactiveErr != nil {
		return fmt.Errorf("interactive session on %q: %w", target.Asset, interactiveErr)
	}
	slog.Info("Interactive session ended")
	return nil
}
