package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	transportssh "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
)

// sshPipeRequest is the parsed invocation of `jms ssh-pipe`.
type sshPipeRequest struct {
	// Asset is the JumpServer asset name.
	Asset string
	// Server is the config.yaml server alias.
	Server string
	// RemoteCommand is the remote command line: the remote command tokens
	// joined with single spaces, exactly as received.
	RemoteCommand string
	// ConfigPath is the explicit config path; empty selects the platform
	// default.
	ConfigPath string
	// Via selects an explicitly requested transport route. Empty is the
	// normal direct KoKo SSH connection; "tunnel" reuses a persistent tunnel.
	Via string
	// Help requests usage output instead of running the bridge.
	Help bool
	// logLevel is an optional --log-level given after `ssh-pipe`.
	logLevel    string
	hasLogLevel bool
}

// sshPipeUsageTemplate is Cobra's default usage template without the inherited
// "Global Flags" section. ssh-pipe parses its own options (DisableFlagParsing):
// after the subcommand -l is rsync's asset flag, not the root log-level
// shorthand, so advertising the inherited flag here would contradict the Long
// help. The jms options are documented explicitly in Long instead.
const sshPipeUsageTemplate = `Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}
`

// newSSHPipeCommand builds `jms ssh-pipe`.
//
// Flag parsing is deliberately manual (DisableFlagParsing): rsync/scp pass the
// remote command as trailing arguments that carry their own flags, and the
// bridge must not let Cobra interpret or print anything. stdout is the
// protocol stream and must stay byte-exact.
func newSSHPipeCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ssh-pipe [--config PATH] [-l <asset>] <args...>",
		Short: "Stdio bridge used as rsync/scp's -e transport",
		Long: `Stdio bridge used as rsync/scp's -e transport.

rsync invokes it in one of two forms:

  classic rsync:  jms ssh-pipe -l <asset> <server> <remote command...>
  openrsync:      jms ssh-pipe <asset>[@<server>] <remote command...>

In the openrsync form, omitting @<server> uses the configured default
JumpServer alias, just like "jms login <asset>". The optional @<server> form
selects another configured alias.

jms options (--config PATH, -l <asset>, --log-level LEVEL) are only parsed
before the first positional token; everything from the target onward is passed
to the remote command verbatim, with tokens joined by single spaces. "--"
before the target ends jms option parsing; "-h"/"--help" before the target
prints this help. Unknown jms options before the target are usage errors
(exit 2).

Use --via tunnel before the target to run the remote rsync command through a
live tunnel. stdin is never read for an MFA prompt on this path; when no tunnel
exists, authentication must be non-interactive (for example a configured OTP
secret), or create the tunnel first with "jms tunnel up".

stdout carries only the remote command's stdout bytes (the rsync/scp protocol);
diagnostics and the remote command's stderr go to stderr. No prompt is ever
shown: stdin is forwarded as the protocol input. A configured OTP secret is
used automatically; if the server demands interactive MFA the command fails
cleanly instead of reading stdin.

The exit status is the remote command's exit status. Bridge or setup failures
print a single "jms ssh-pipe: fatal: ..." line to stderr and exit 1.

Note: after "ssh-pipe", "-l" is rsync's asset flag. The global log level may be
given before "ssh-pipe" (jms -l debug ssh-pipe ...) or as --log-level LEVEL
after "ssh-pipe".

Examples:
  rsync -avz -e 'jms ssh-pipe' ./local/ my-asset@my-server:/data/
  rsync -avz -e 'jms ssh-pipe --via tunnel' ./local/ my-asset:/data/
  rsync -avz -e 'jms ssh-pipe --via tunnel' ./local/ my-asset@my-server:/data/
  jms ssh-pipe -l my-asset my-server rsync --server --sender -logDtpre.iLsfx .

On Windows, do not use Windows rsync (including cwRsync/Cygwin) as the local -e
transport; use "jms sftp" or --via tunnel for file transfers instead.`,
		// Remote command arguments carry their own flags (rsync --server ...);
		// parsing is done manually in parseSSHPipeArgs so nothing is consumed
		// or printed by Cobra.
		DisableFlagParsing: true,
		// The usage line should not advertise a Cobra [flags] suffix: jms
		// options are documented explicitly above and parsed manually.
		DisableFlagsInUseLine: true,
		Args:                  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := parseSSHPipeArgs(args, rootOpts.configPath)
			if err != nil {
				return err
			}
			if req.Help {
				return cmd.Help()
			}
			return runSSHPipe(cmd.Context(), deps, req)
		},
	}
	cmd.SetUsageTemplate(sshPipeUsageTemplate)
	return cmd
}

// parseSSHPipeArgs parses the leading jms options of ssh-pipe and the rsync
// invocation forms. Parsing stops at the first positional token (or "--"), so
// all remote command tokens are preserved verbatim, including leading dashes.
//
//	defaultConfigPath is used when no --config is given before the remote
//	command; a --config in args overrides it.
func parseSSHPipeArgs(args []string, defaultConfigPath string) (sshPipeRequest, error) {
	req := sshPipeRequest{ConfigPath: defaultConfigPath}
	var (
		assetFromL string
		haveL      bool
		positional []string
	)
	for i := 0; i < len(args); {
		tok := args[i]
		switch {
		case tok == "--":
			// End of jms option parsing; everything after is positional.
			positional = append(positional, args[i+1:]...)
			i = len(args)
		case tok == "--help" || tok == "-h":
			req.Help = true
			return req, nil
		case tok == "--log-level":
			if i+1 >= len(args) {
				return req, usagef("ssh-pipe: --log-level requires a value")
			}
			req.logLevel = args[i+1]
			req.hasLogLevel = true
			i += 2
		case strings.HasPrefix(tok, "--log-level="):
			req.logLevel = strings.TrimPrefix(tok, "--log-level=")
			req.hasLogLevel = true
			i++
		case tok == "--via":
			if i+1 >= len(args) {
				return req, usagef("ssh-pipe: --via requires a value")
			}
			req.Via = args[i+1]
			i += 2
		case strings.HasPrefix(tok, "--via="):
			req.Via = strings.TrimPrefix(tok, "--via=")
			i++
		case tok == "--config":
			if i+1 >= len(args) {
				return req, usagef("ssh-pipe: --config requires a path argument")
			}
			req.ConfigPath = args[i+1]
			i += 2
		case strings.HasPrefix(tok, "--config="):
			req.ConfigPath = strings.TrimPrefix(tok, "--config=")
			i++
		case tok == "-l":
			// Classic rsync passes the asset name as -l <asset>.
			if i+1 >= len(args) {
				return req, usagef("ssh-pipe: -l requires an asset name")
			}
			assetFromL = args[i+1]
			haveL = true
			i += 2
		case strings.HasPrefix(tok, "-l") && len(tok) > 2:
			// Attached form: -l<asset> (or -l=<asset>).
			assetFromL = strings.TrimPrefix(tok[2:], "=")
			haveL = true
			i++
		case strings.HasPrefix(tok, "-"):
			// Unknown jms option before the first positional token.
			return req, usagef(
				"ssh-pipe: unknown option %q; options must precede the target (use -- to end option parsing)",
				tok)
		default:
			// First positional token: the target. Everything from here on is
			// positional verbatim (remote command flags, "--", etc.).
			positional = append(positional, args[i:]...)
			i = len(args)
		}
	}

	if len(positional) == 0 {
		if haveL {
			return req, usagef("ssh-pipe: missing <server> after -l <asset>")
		}
		return req, usagef(
			"ssh-pipe: expected '-l <asset> <server> <remote command...>' or '<asset>@<server> <remote command...>' from rsync")
	}
	if haveL {
		// Classic rsync form: -l <asset> <server> <remote command...>.
		if assetFromL == "" {
			return req, usagef("ssh-pipe: -l requires a non-empty asset name")
		}
		if len(positional) < 2 {
			if positional[0] == "" {
				return req, usagef("ssh-pipe: missing <server> after -l <asset>")
			}
			return req, usagef("ssh-pipe: no remote command in args")
		}
		if positional[0] == "" {
			return req, usagef("ssh-pipe: server alias after -l <asset> must not be empty")
		}
		req.Asset = assetFromL
		req.Server = positional[0]
		req.RemoteCommand = strings.Join(positional[1:], " ")
		if req.RemoteCommand == "" {
			return req, usagef("ssh-pipe: no remote command in args")
		}
		return req, nil
	}

	// Openrsync form: <asset>[@<server>] <remote command...>. The last "@"
	// splits an explicit server alias; without "@" the asset uses the
	// configured default server alias, matching login's target syntax.
	target := positional[0]
	if target == "" {
		return req, usagef(
			"ssh-pipe: expected '-l <asset> <server> <remote command...>' or '<asset>[@<server>] <remote command...>' from rsync (got an empty target)")
	}
	at := strings.LastIndex(target, "@")
	if (at == 0 || at == len(target)-1) && at >= 0 {
		return req, usagef(
			"ssh-pipe: expected '-l <asset> <server> <remote command...>' or '<asset>[@<server>] <remote command...>' from rsync (got target %q)",
			target)
	}
	if len(positional) < 2 {
		return req, usagef("ssh-pipe: no remote command in args")
	}
	if at < 0 {
		req.Asset = target
		req.Server = ""
	} else {
		req.Asset = target[:at]
		req.Server = target[at+1:]
	}
	req.RemoteCommand = strings.Join(positional[1:], " ")
	if req.RemoteCommand == "" {
		return req, usagef("ssh-pipe: no remote command in args")
	}
	return req, nil
}

// SSHConn is the raw authenticated SSH connection ssh-pipe relays over: an
// x/crypto/ssh client plus Close. Production connections come from
// internal/transport/ssh.Dial adapted by dialSSH; tests inject fakes so they
// can observe Close without a real server.
type SSHConn interface {
	// Client returns the authenticated SSH client. It is valid until Close.
	Client() *xssh.Client
	// Close releases the connection. It must be safe to call more than once.
	Close() error
}

// sshConnAdapter adapts *transportssh.Conn (which exposes Client as a field)
// to SSHConn.
type sshConnAdapter struct {
	conn *transportssh.Conn
}

func (a sshConnAdapter) Client() *xssh.Client { return a.conn.Client }
func (a sshConnAdapter) Close() error         { return a.conn.Close() }

// dialSSH is the production Dial dependency for ssh-pipe. It calls
// internal/transport/ssh.Dial with the given options (ssh-pipe passes
// DialOptions{}: protocol ssh and connect_method web_cli). The returned
// connection owns keepalive and must be closed by the caller.
func dialSSH(
	ctx context.Context,
	session jumpserver.Session,
	asset jumpserver.Asset,
	opts transportssh.DialOptions,
) (SSHConn, error) {
	conn, err := transportssh.Dial(ctx, session, asset, opts)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("ssh: dial returned no connection")
	}
	return sshConnAdapter{conn: conn}, nil
}

// reportedError marks a runtime failure whose diagnostic has already been
// written to stderr (ssh-pipe's "jms ssh-pipe: fatal: ..." line). Run maps it
// to ExitRuntime without printing a second, generic Error line.
type reportedError struct {
	Err error
}

// Error implements error.
func (e *reportedError) Error() string {
	if e == nil || e.Err == nil {
		return "reported error"
	}
	return e.Err.Error()
}

// Unwrap returns the underlying cause.
func (e *reportedError) Unwrap() error { return e.Err }

// collapseLines turns multi-line error text into one line so the bridge's
// diagnostic stays a single short "fatal:" line.
func collapseLines(value string) string {
	replacer := strings.NewReplacer("\r\n", "; ", "\n", "; ", "\r", "; ")
	return strings.TrimSpace(replacer.Replace(value))
}

// sshPipeFatal writes the bridge's single fatal diagnostic to stderr and
// returns a reportedError so Run does not add a generic Error line. Nothing is
// ever written to stdout on a failure path.
func sshPipeFatal(deps Deps, err error) error {
	fmt.Fprintf(deps.Stderr, "jms ssh-pipe: fatal: %s\n", collapseLines(err.Error()))
	return &reportedError{Err: err}
}

// runSSHPipe loads config, authenticates without an MFA prompt (stdin is the
// protocol stream), resolves the asset, dials SSH and relays stdio through the
// bridge. The connection is always closed before the command returns.
//
// The remote command's exit status is returned as remoteExitError so Run
// propagates it without printing anything extra. Bridge/setup errors print one
// fatal line on stderr and exit 1.
func runSSHPipe(ctx context.Context, deps Deps, req sshPipeRequest) error {
	if req.hasLogLevel {
		level, err := parseLogLevel(req.logLevel)
		if err != nil {
			return &UsageError{Err: err}
		}
		setupLogger(deps.Stderr, level)
	}
	if req.Via != "" && req.Via != viaTunnel {
		return &UsageError{Err: fmt.Errorf("ssh-pipe: unsupported --via %q: only \"tunnel\" is supported", req.Via)}
	}
	if err := checkStandardStreams(); err != nil {
		return sshPipeFatal(deps, err)
	}
	if req.Via == viaTunnel {
		return runSSHPipeTunnel(ctx, deps, req)
	}

	store, err := openStore(deps, req.ConfigPath)
	if err != nil {
		return sshPipeFatal(deps, err)
	}
	server, err := resolveServer(store, req.Server)
	if err != nil {
		return sshPipeFatal(deps, err)
	}

	// No MFA callback: stdin belongs to the rsync/scp protocol. A configured
	// OTP secret is still used automatically by jumpserver.Login; a server
	// demanding interactive MFA fails cleanly instead of prompting.
	session, err := deps.Login(ctx, server, jumpserver.LoginOptions{AuthObserver: authLog(server.Name)})
	if err != nil {
		return sshPipeFatal(deps, fmt.Errorf("authenticate to server %q: %w", server.Name, err))
	}

	slog.Debug("ssh-pipe: resolving asset", "asset", req.Asset, "server", server.Name)
	// Protocol "ssh" mirrors the Python bridge; no account override.
	asset, err := session.ResolveAsset(ctx, req.Asset, "", "ssh")
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return sshPipeFatal(deps, fmt.Errorf("asset %q not found on server %q: %w", req.Asset, server.Name, err))
		}
		return sshPipeFatal(deps, fmt.Errorf("resolve asset %q on server %q: %w", req.Asset, server.Name, err))
	}

	// DialOptions{} selects the bridge defaults: protocol "ssh" and
	// connect_method "web_cli", keepalive enabled, one retry on setup failure.
	conn, err := deps.Dial(ctx, session, asset, transportssh.DialOptions{})
	if err != nil {
		return sshPipeFatal(deps, fmt.Errorf("connect to asset %q on server %q: %w", req.Asset, server.Name, err))
	}
	if conn == nil {
		return sshPipeFatal(deps, fmt.Errorf("connect to asset %q on server %q: dial returned no connection", req.Asset, server.Name))
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			slog.Debug("ssh-pipe: closing connection failed", "error", closeErr)
		}
	}()

	code, err := deps.RelayBridge(ctx, conn.Client(), req.RemoteCommand, deps.Stdin, deps.Stdout, deps.Stderr)
	if err != nil {
		// The bridge has already returned code 1 with the error; report one
		// fatal line and exit 1. Close runs via defer on the way out.
		return sshPipeFatal(deps, explainStandardStreamError(err))
	}
	if code != 0 {
		// Remote exit status: propagated unchanged by Run; no generic Error
		// line and nothing added to stdout.
		return remoteExitError{Code: code}
	}
	return nil
}
