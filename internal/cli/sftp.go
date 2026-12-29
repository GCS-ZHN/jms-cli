package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

// sftpOptions holds the flags of `sftp`.
type sftpOptions struct {
	account     string
	parallel    int
	policy      string
	splitPolicy string
	chroot      string
	noVerify    bool
	recursive   bool
	skipHidden  bool
	via         string
}

// newSFTPCommand builds `jms sftp [flags] <src> <dst>`.
func newSFTPCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &sftpOptions{}
	cmd := &cobra.Command{
		Use:   "sftp [flags] <src> <dst>",
		Short: "Transfer files between local and remote over SFTP",
		Long: `Transfer files between local and remote, or between two remote assets, over SFTP.

Remote sides use <asset>[@<server>]:<path>; the server alias defaults to the
configured default server. The transfer form is detected automatically:

  Download (remote -> local):  jms sftp my-host@prod:/tmp/data.csv ./data.csv
  Upload (local -> remote):    jms sftp ./report.pdf my-host:/reports/report.pdf
  Remote-to-remote relay:      jms sftp src@one:/data/out.bin dst@two:/backup/out.bin
  Recursive upload:            jms sftp -R --skip-hidden ./project/ host:/tmp/project/

A remote-to-remote relay streams the data directly between the two assets
through the bastion without touching local disk. Both sides are resolved and
authenticated independently: each side may name its own server alias or use the
default server, --account applies to both sides, and --recursive/--skip-hidden
apply to the relayed tree. Destination paths follow cp-style semantics.

On Windows, drive-qualified paths such as C:\data\report.pdf (absolute or
relative) and UNC paths such as \\server\share\report.pdf are local sides, never
remote specs. A one-letter asset name cannot be written as C:/path because that
is the local drive path; use an explicit server alias for the remote form, for
example C@server:/path (C@:/path selects the default server).

Status lines and verification progress are written to stderr. On success a
one-line completion summary from the transfer engine is written to stdout
(direction is upload, download, or relay) and the exit code is 0. Runtime
failures are reported on stderr with exit code 1; invalid flags or transfer
specs are usage errors (exit code 2) reported before any network access.

The remote side uses the asset account selected by the server unless --account
overrides it. Credentials are validated with the normal login flow, including
an interactive MFA prompt when the server requires one.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 2 {
				return usagef("sftp requires exactly two arguments: <src> <dst> (got %d)", len(args))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSFTP(cmd.Context(), deps, rootOpts.configPath, args[0], args[1], opts)
		},
	}
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias override")
	cmd.Flags().IntVarP(&opts.parallel, "parallel", "j", transfer.DefaultWorkers,
		"number of parallel workers")
	cmd.Flags().StringVarP(&opts.policy, "policy", "p", "",
		`chunk policy: full or files_only (default "full")`)
	cmd.Flags().StringVar(&opts.splitPolicy, "split-policy", "seek",
		"how chunks are written to a remote destination: seek or split-files")
	cmd.Flags().StringVar(&opts.chroot, "chroot", "./",
		"SFTP chroot in SSH-exec terms ('./' = HOME, '/' disables translation)")
	cmd.Flags().BoolVar(&opts.noVerify, "no-verify", false,
		"skip post-transfer md5 verification and chunk-level retry")
	cmd.Flags().BoolVarP(&opts.recursive, "recursive", "R", false,
		"recurse into directories")
	cmd.Flags().BoolVar(&opts.skipHidden, "skip-hidden", false,
		"skip hidden files and directories (names starting with '.')")
	cmd.Flags().StringVar(&opts.via, "via", "", "transport route: tunnel (reuse persistent SSH tunnels for both remote endpoints)")
	return cmd
}

// transferEndpoint is one resolved remote endpoint of a transfer: the
// authenticated session and the resolved asset (carrying the selected account
// and protocol used by the transfer engine).
type transferEndpoint struct {
	session jumpserver.Session
	asset   jumpserver.Asset
}

// endpointError labels relay endpoint failures with their side. Direct
// transfers pass side == "" and keep their original messages.
func endpointError(side string, err error) error {
	if side == "" {
		return err
	}
	return fmt.Errorf("relay %s: %w", side, err)
}

// resolveTransferEndpoint resolves and authenticates one remote endpoint of a
// transfer.
//
// An empty serverAlias selects the configured default server. account is the
// shared --account override (empty lets the asset's server-side selection
// stand); the protocol is never overridden, matching the Python CLI. side
// labels relay errors ("source" or "destination"); direct transfers pass "".
//
// Each call authenticates independently (one session per endpoint, even when
// both sides name the same server), so MFA prompts, injection and failures
// behave the same as for a direct transfer.
func resolveTransferEndpoint(
	ctx context.Context,
	deps Deps,
	store *config.Store,
	serverAlias, assetName, account, side string,
) (transferEndpoint, error) {
	server, err := resolveServer(store, serverAlias)
	if err != nil {
		return transferEndpoint{}, endpointError(side, err)
	}
	session, err := authenticate(ctx, deps, server, newPrompter(deps))
	if err != nil {
		return transferEndpoint{}, endpointError(side, err)
	}
	if side != "" {
		slog.Info("Resolving asset", "asset", assetName, "server", server.Name, "side", side)
	} else {
		slog.Info("Resolving asset", "asset", assetName, "server", server.Name)
	}
	// Respect --account; no protocol override, matching the Python CLI. The
	// resolved asset already carries the selected account, so no account is
	// passed to the transfer engine separately.
	asset, err := session.ResolveAsset(ctx, assetName, account, "")
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return transferEndpoint{}, endpointError(side,
				fmt.Errorf("asset %q not found on server %q: %w", assetName, server.Name, err))
		}
		return transferEndpoint{}, endpointError(side,
			fmt.Errorf("resolve asset %q on server %q: %w", assetName, server.Name, err))
	}
	return transferEndpoint{session: session, asset: asset}, nil
}

// sftpTransferOptions maps the CLI flags to transfer engine options. Direct
// transfers and relays share this mapping.
//
// Status lines (verification rounds, retries, final completion) are written to
// stderr; stdout is reserved for the completion summary. Progress is left nil
// because the engine's status callbacks already provide human progress and a
// per-buffer progress bar would flood stderr.
func sftpTransferOptions(
	deps Deps,
	opts *sftpOptions,
	policy transfer.ChunkPolicy,
	splitPolicy transfer.ChunkSplitPolicy,
) transfer.Options {
	return transfer.Options{
		Workers:     opts.parallel,
		Policy:      policy,
		SplitPolicy: splitPolicy,
		Chroot:      opts.chroot,
		NoVerify:    opts.noVerify,
		Recursive:   opts.recursive,
		SkipHidden:  opts.skipHidden,
		Status: func(message string) {
			fmt.Fprintln(deps.Stderr, message)
		},
	}
}

// printTransferSummary writes the engine's one-line completion summary to
// stdout. The direction is upload, download, or relay as reported by Summary.
func printTransferSummary(w io.Writer, summary transfer.Summary) {
	fmt.Fprintf(w, "Transfer complete: %s, %d file(s), %d bytes (%d task(s), %d worker(s))\n",
		summary.Direction, summary.Files, summary.TotalBytes, summary.Tasks, summary.Workers)
}

// runSFTP validates the flags and transfer spec, then runs either a direct
// local<->remote transfer or a remote-to-remote relay. Flags and the spec are
// validated before any config or network access.
func runSFTP(ctx context.Context, deps Deps, configPath, src, dst string, opts *sftpOptions) error {
	if opts.parallel <= 0 {
		return usagef("invalid --parallel %d: must be a positive number of workers", opts.parallel)
	}
	policy, err := transfer.ParseChunkPolicy(opts.policy)
	if err != nil {
		return &UsageError{Err: fmt.Errorf("invalid --policy: %w", err)}
	}
	splitPolicy, err := transfer.ParseSplitPolicy(opts.splitPolicy)
	if err != nil {
		return &UsageError{Err: fmt.Errorf("invalid --split-policy: %w", err)}
	}

	parsed, err := transfer.ParseTransferSpec(src, dst)
	if err != nil {
		// Neither side is remote, or a remote spec is malformed: this is an
		// invalid invocation (exit 2), not a runtime transfer failure.
		return &UsageError{Err: err}
	}
	if parsed.Direct == nil && parsed.Relay == nil {
		return fmt.Errorf("could not determine transfer direction for %q -> %q", src, dst)
	}
	if opts.via != "" && opts.via != viaTunnel {
		return usagef("sftp: unsupported --via %q: only \"tunnel\" is supported", opts.via)
	}
	if opts.via == viaTunnel {
		return runSFTPTunnel(ctx, deps, configPath, parsed, opts, policy, splitPolicy)
	}

	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	xferOpts := sftpTransferOptions(deps, opts, policy, splitPolicy)

	if relay := parsed.Relay; relay != nil {
		// Resolve and authenticate both endpoints independently. SrcServer or
		// DstServer empty selects the configured default server; --account
		// applies to both sides. Nothing is transferred unless both succeed,
		// so a source or destination failure cannot leave a partial relay.
		srcEndpoint, err := resolveTransferEndpoint(
			ctx, deps, store, relay.SrcServer, relay.SrcAsset, opts.account, "source")
		if err != nil {
			return err
		}
		dstEndpoint, err := resolveTransferEndpoint(
			ctx, deps, store, relay.DstServer, relay.DstAsset, opts.account, "destination")
		if err != nil {
			return err
		}
		slog.Debug("starting remote-to-remote relay",
			"source_asset", srcEndpoint.asset.Name, "destination_asset", dstEndpoint.asset.Name,
			"workers", opts.parallel, "policy", policy, "split_policy", splitPolicy)

		// Relay uses the two resolved sessions/assets plus the two paths; the
		// asset/server fields in RelaySpec are informational for the caller and
		// are not used by the engine to resolve anything.
		summary, err := deps.RunRelay(
			ctx,
			srcEndpoint.session, srcEndpoint.asset,
			dstEndpoint.session, dstEndpoint.asset,
			*relay, xferOpts,
		)
		if err != nil {
			return fmt.Errorf("sftp relay: %w", err)
		}
		printTransferSummary(deps.Stdout, summary)
		return nil
	}

	// Direct transfer: exactly one remote side, resolved the same way as a
	// relay endpoint (empty server alias selects the default server).
	spec := parsed.Direct
	direction := "download"
	if spec.IsUpload {
		direction = "upload"
	}
	endpoint, err := resolveTransferEndpoint(ctx, deps, store, spec.Server, spec.Asset, opts.account, "")
	if err != nil {
		return err
	}
	slog.Debug("starting direct transfer",
		"direction", direction, "asset", endpoint.asset.Name,
		"workers", opts.parallel, "policy", policy, "split_policy", splitPolicy)

	summary, err := deps.RunDirect(ctx, endpoint.session, endpoint.asset, *spec, xferOpts)
	if err != nil {
		// %w keeps the engine's typed sentinel errors discoverable; the
		// library's error text is already secret-free.
		return fmt.Errorf("sftp: %w", err)
	}
	printTransferSummary(deps.Stdout, summary)
	return nil
}
