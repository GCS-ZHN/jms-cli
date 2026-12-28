// Package cli implements the jms command-line interface. It is a thin layer
// over internal/config, internal/jumpserver and internal/transport: commands
// translate flags and arguments, render output, and map failures to exit
// codes. Nothing in this package calls os.Exit; Run returns the exit code so
// cmd/jms can decide what to do with it.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	xssh "golang.org/x/crypto/ssh"

	jms "github.com/GCS-ZHN/jms-cli"
	"github.com/GCS-ZHN/jms-cli/internal/bridge"
	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
	transportssh "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

// Exit codes returned by Run.
const (
	// ExitOK is successful completion (including help output).
	ExitOK = 0
	// ExitRuntime is a configuration, authentication, connection, transport or
	// other runtime failure.
	ExitRuntime = 1
	// ExitUsage is invalid command-line usage: unknown command, unknown flag,
	// bad flag value, or missing/invalid arguments.
	ExitUsage = 2
)

// Deps holds the process-level dependencies of the CLI. Production code uses
// DefaultDeps; tests inject fakes so no real server, config file or OS keyring
// is touched.
type Deps struct {
	// Stdin, Stdout and Stderr are the standard streams. Stdin is only read
	// for interactive prompts and confirmations.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// StdinFile is the terminal-capable handle behind Stdin. When it refers to
	// a terminal, hidden prompts use term.ReadPassword and never echo input.
	// When nil, hidden prompts fall back to reading Stdin without echo.
	StdinFile *os.File
	// Login authenticates against a JumpServer. Defaults to jumpserver.Login.
	Login func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error)
	// OpenBackend opens a terminal through the transport backend registry.
	// backend is the normalized backend name ("auto", "ssh", or "ws"); "auto"
	// selection and fallback are the registry's responsibility, not the CLI's.
	// Defaults to transport.OpenBackend.
	OpenBackend func(ctx context.Context, backend string, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error)
	// OpenStore opens the config store at path; an empty path selects the
	// platform default. Defaults to config.Open.
	OpenStore func(path string) (*config.Store, error)
	// NotifySignals registers the termination signals that gracefully cancel an
	// interactive login session and returns the receiving channel plus a stop
	// function that unregisters them. Nil selects the default os/signal based
	// implementation. Tests inject a channel so they never install real signal
	// handlers.
	NotifySignals func() (<-chan os.Signal, func())
	// RunDirect executes a direct local<->remote SFTP transfer for the sftp
	// command. Defaults to transfer.Direct (production SSHConnector).
	RunDirect func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error)
	// RunRelay executes a remote-to-remote SFTP relay between two resolved
	// endpoints for the sftp command. Defaults to transfer.Relay.
	RunRelay func(ctx context.Context, srcSession jumpserver.Session, srcAsset jumpserver.Asset, dstSession jumpserver.Session, dstAsset jumpserver.Asset, spec transfer.RelaySpec, opts transfer.Options) (transfer.Summary, error)
	// Dial opens the raw authenticated SSH connection used by ssh-pipe.
	// Defaults to dialSSH, which calls internal/transport/ssh.Dial and adapts
	// *ssh.Conn to SSHConn. Tests inject a fake to observe Close.
	Dial func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts transportssh.DialOptions) (SSHConn, error)
	// RelayBridge relays ssh-pipe's stdio to the remote command and returns
	// its exit status. Defaults to bridge.Relay.
	RelayBridge func(ctx context.Context, client *xssh.Client, remoteCommand string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// RunMCP serves the local MCP stdio protocol until ctx is cancelled or the
	// client disconnects. configPath has already been resolved with the
	// mcp-only precedence (explicit --config > nonempty JMS_CONFIG > platform
	// default) and version is the build version. Defaults to serveMCP, which
	// calls mcp.Serve with production dependencies.
	RunMCP func(ctx context.Context, configPath, version string) error
	// Now returns the current time for commands that capture a snapshot
	// bound. Defaults to time.Now. Tests inject a deterministic clock.
	Now func() time.Time
}

// DefaultDeps returns the production dependencies.
func DefaultDeps() Deps {
	return Deps{
		Stdin:         os.Stdin,
		Stdout:        os.Stdout,
		Stderr:        os.Stderr,
		StdinFile:     os.Stdin,
		Login:         jumpserver.Login,
		OpenBackend:   transport.OpenBackend,
		OpenStore:     config.Open,
		NotifySignals: notifyTerminationSignals,
		RunDirect:     transfer.Direct,
		RunRelay:      transfer.Relay,
		Dial:          dialSSH,
		RelayBridge:   bridge.Relay,
		RunMCP:        serveMCP,
		Now:           time.Now,
	}
}

// withDefaults fills unset dependencies. StdinFile is deliberately left alone:
// a test that only sets Stdin must not accidentally treat the real os.Stdin
// as its terminal.
func (d Deps) withDefaults() Deps {
	if d.Stdin == nil {
		d.Stdin = os.Stdin
	}
	if d.Stdout == nil {
		d.Stdout = os.Stdout
	}
	if d.Stderr == nil {
		d.Stderr = os.Stderr
	}
	if d.Login == nil {
		d.Login = jumpserver.Login
	}
	if d.OpenBackend == nil {
		d.OpenBackend = transport.OpenBackend
	}
	if d.OpenStore == nil {
		d.OpenStore = config.Open
	}
	if d.NotifySignals == nil {
		d.NotifySignals = notifyTerminationSignals
	}
	if d.RunDirect == nil {
		d.RunDirect = transfer.Direct
	}
	if d.RunRelay == nil {
		d.RunRelay = transfer.Relay
	}
	if d.Dial == nil {
		d.Dial = dialSSH
	}
	if d.RelayBridge == nil {
		d.RelayBridge = bridge.Relay
	}
	if d.RunMCP == nil {
		d.RunMCP = serveMCP
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return d
}

// buildVersion returns the build version reported by --version and passed to
// the MCP server implementation. It reads the ldflags-injectable
// github.com/GCS-ZHN/jms-cli.Version at call time so tests can inject a value.
func buildVersion() string {
	return jms.Version
}

// UsageError marks a failure caused by invalid command-line usage. Run maps it
// to ExitUsage; every other error maps to ExitRuntime.
type UsageError struct {
	// Err is the underlying cause, usually a pflag or argument error.
	Err error
}

// Error implements error.
func (e *UsageError) Error() string {
	if e == nil || e.Err == nil {
		return "invalid usage"
	}
	return e.Err.Error()
}

// Unwrap returns the underlying cause.
func (e *UsageError) Unwrap() error { return e.Err }

// usagef builds a UsageError from a format string.
func usagef(format string, args ...any) error {
	return &UsageError{Err: fmt.Errorf(format, args...)}
}

// rootOptions holds the root persistent flag values shared by every command.
type rootOptions struct {
	logLevel   string
	configPath string
}

// rootFlagPresets carries root persistent flags found before the subcommand by
// splitLeadingRootFlags.
type rootFlagPresets struct {
	logLevel      string
	hasLogLevel   bool
	configPath    string
	hasConfigPath bool
}

// apply sets any pre-scanned root flag values on the root options.
func (o *rootOptions) apply(p rootFlagPresets) {
	if p.hasLogLevel {
		o.logLevel = p.logLevel
	}
	if p.hasConfigPath {
		o.configPath = p.configPath
	}
}

// splitLeadingRootFlags extracts root persistent flags that appear before the
// subcommand and returns the remaining arguments.
//
// Cobra hands flags that precede a DisableFlagParsing command (ssh-pipe)
// through to that command's argument list and never parses them on the root,
// so the CLI consumes them up front. This makes `jms -l debug ssh-pipe ...`
// work while `-l` after `ssh-pipe` still means rsync's asset flag. For every
// other command the result is equivalent to Cobra's normal parsing: flags
// after the subcommand are left untouched. Unknown flags and -h/--help are
// left for Cobra to handle; parsing also stops at "--" and at the first
// non-flag token (the subcommand).
func splitLeadingRootFlags(args []string) ([]string, rootFlagPresets) {
	var presets rootFlagPresets
	for i := 0; i < len(args); {
		tok := args[i]
		switch {
		case tok == "--":
			return args[i:], presets
		case tok == "-l" || tok == "--log-level":
			if i+1 >= len(args) {
				// Missing value: leave it for Cobra to report as a usage
				// error on the root command.
				return args[i:], presets
			}
			presets.logLevel = args[i+1]
			presets.hasLogLevel = true
			i += 2
		case strings.HasPrefix(tok, "--log-level="):
			presets.logLevel = strings.TrimPrefix(tok, "--log-level=")
			presets.hasLogLevel = true
			i++
		case strings.HasPrefix(tok, "-l") && len(tok) > 2:
			// pflag-style attached value: -ldebug or -l=debug.
			presets.logLevel = strings.TrimPrefix(tok[2:], "=")
			presets.hasLogLevel = true
			i++
		case tok == "--config":
			if i+1 >= len(args) {
				return args[i:], presets
			}
			presets.configPath = args[i+1]
			presets.hasConfigPath = true
			i += 2
		case strings.HasPrefix(tok, "--config="):
			presets.configPath = strings.TrimPrefix(tok, "--config=")
			presets.hasConfigPath = true
			i++
		case strings.HasPrefix(tok, "-"):
			// -h/--help or an unknown root flag: let Cobra decide.
			return args[i:], presets
		default:
			// First non-flag token is the subcommand.
			return args[i:], presets
		}
	}
	return nil, presets
}

// Run executes the jms CLI with args (the arguments after the program name)
// and returns the process exit code. Usage errors return ExitUsage, runtime
// failures return ExitRuntime, and a remote exec exit status is propagated
// unchanged. Run never calls os.Exit.
func Run(ctx context.Context, args []string, deps Deps) int {
	if ctx == nil {
		ctx = context.Background()
	}
	deps = deps.withDefaults()
	if args == nil {
		args = []string{}
	}
	// The local tunnel owner re-executes this binary with a single internal
	// daemon argument. It reads secret startup state only from inherited
	// stdin and reports readiness on inherited fd 3; it must not be parsed as
	// a normal CLI invocation or write to stdout.
	if len(args) == 1 && args[0] == runtime.HiddenDaemonCommand {
		if err := runtime.RunDaemon(buildVersion()); err != nil {
			fmt.Fprintf(deps.Stderr, "Error: tunnel daemon: %v\n", err)
			return ExitRuntime
		}
		return ExitOK
	}

	remaining, presets := splitLeadingRootFlags(args)
	root, opts := newRoot(deps)
	opts.apply(presets)
	root.SetArgs(remaining)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return ExitOK
	}

	// A non-zero remote exit status is not an error to report: the captured
	// remote output has already been written, and the status must survive as
	// the process exit code.
	var remote remoteExitError
	if errors.As(err, &remote) {
		if remote.Code > 0 && remote.Code <= 255 {
			return remote.Code
		}
		return ExitRuntime
	}
	// A command may already have written its own diagnostic (for example
	// ssh-pipe's "jms ssh-pipe: fatal: ..." line). Do not print it twice.
	var reported *reportedError
	if errors.As(err, &reported) {
		return ExitRuntime
	}

	usage := false
	var usageErr *UsageError
	switch {
	case errors.As(err, &usageErr):
		usage = true
	case isUnknownCommandError(err):
		// Cobra reports an unknown command from command lookup rather than
		// from a flag or argument validator.
		usage = true
	}

	fmt.Fprintf(deps.Stderr, "Error: %v\n", err)
	if usage {
		path := "jms"
		if cmd != nil && cmd.CommandPath() != "" {
			path = cmd.CommandPath()
		}
		fmt.Fprintf(deps.Stderr, "Run '%s --help' for usage.\n", path)
		return ExitUsage
	}
	return ExitRuntime
}

// isUnknownCommandError reports whether err is Cobra's unknown-command error.
func isUnknownCommandError(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "unknown command ")
}

// newRoot builds the full command tree for one invocation. The returned
// options are the values bound to the root persistent flags.
func newRoot(deps Deps) (*cobra.Command, *rootOptions) {
	opts := &rootOptions{}
	root := &cobra.Command{
		Use:   "jms",
		Short: "SSH-style access to JumpServer v4 bastion assets",
		// Version backs `jms --version`; it comes from the public root package
		// so -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=x.y.z" controls
		// both the CLI and the MCP server version.
		Version: buildVersion(),
		Long: `jms — SSH-style access to JumpServer v4 bastion assets.

Target syntax:
  <asset>@<server>   the asset on a named server
  <asset>            the asset on the default server

Commands:
  config add|list|remove|set-default|migrate   manage server configurations
  ls [server]                                  list available assets
  exec [flags] <target> <command...>           run a command on an asset
  login [flags] <target>                       open an interactive terminal
  sftp [flags] <src> <dst>                     transfer files over SFTP
  ssh-pipe ...                                 rsync/scp stdio bridge (rsync -e)
  mcp                                          start a local MCP stdio server
  stat [server]                                snapshot this account's audits
  tunnel up|status|down                        manage reused SSH tunnels
  cache status|clear [server]                  inspect or clear cached login state

Examples:
  jms config add prod
  jms ls @prod
  jms exec -b ssh web-01@prod 'uname -a'
  jms login -b ssh web-01@prod
  jms sftp ./report.pdf web-01@prod:/reports/report.pdf
  rsync -avz -e 'jms ssh-pipe' ./project/ web-01@prod:/data/
  jms stat @prod --since 2026-01-01 --json`,
		SilenceUsage:      true,
		SilenceErrors:     true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			level, err := parseLogLevel(opts.logLevel)
			if err != nil {
				return &UsageError{Err: err}
			}
			setupLogger(deps.Stderr, level)
			return nil
		},
	}
	root.SetOut(deps.Stdout)
	root.SetErr(deps.Stderr)
	// Exact --version output: "jms version <value>\n" on stdout, exit 0.
	root.SetVersionTemplate("{{with .Name}}{{printf \"%s \" .}}{{end}}{{printf \"version %s\" .Version}}\n")

	root.PersistentFlags().StringVarP(&opts.logLevel, "log-level", "l", "info",
		"log level: debug, info, warning, or error")
	root.PersistentFlags().StringVar(&opts.configPath, "config", "",
		"path to the configuration file")
	_ = root.PersistentFlags().MarkHidden("config")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return &UsageError{Err: err}
	})

	root.AddCommand(
		newConfigCommand(deps, opts),
		newLSCommand(deps, opts),
		newExecCommand(deps, opts),
		newLoginCommand(deps, opts),
		newSFTPCommand(deps, opts),
		newSSHPipeCommand(deps, opts),
		newMCPCommand(deps, opts),
		newCacheCommand(deps),
		newStatCommand(deps, opts),
		newTunnelCommand(deps, opts),
		newServeCommand(deps),
	)
	return root, opts
}

// parseLogLevel parses the case-insensitive --log-level value.
func parseLogLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warning", "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid log level %q: must be debug, info, warning, or error", value)
	}
}

// setupLogger routes structured logs to stderr at the requested level.
func setupLogger(w io.Writer, level slog.Level) {
	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}
