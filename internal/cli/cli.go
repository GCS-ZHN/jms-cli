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

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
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
	return d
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

	root := newRoot(deps)
	root.SetArgs(args)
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

// newRoot builds the full command tree for one invocation.
func newRoot(deps Deps) *cobra.Command {
	opts := &rootOptions{}
	root := &cobra.Command{
		Use:   "jms",
		Short: "SSH-style access to JumpServer v4 bastion assets",
		Long: `jms — SSH-style access to JumpServer v4 bastion assets.

Target syntax:
  <asset>@<server>   the asset on a named server
  <asset>            the asset on the default server

Commands:
  config add|list|remove|set-default|migrate   manage server configurations
  ls [server]                                  list available assets
  exec [flags] <target> <command...>           run a command on an asset
  login [flags] <target>                       open an interactive terminal

Examples:
  jms config add prod
  jms ls @prod
  jms exec -b ssh web-01@prod 'uname -a'
  jms login -b ssh web-01@prod`,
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
	)
	return root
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
