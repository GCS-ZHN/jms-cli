package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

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
}

// newSFTPCommand builds `jms sftp [flags] <src> <dst>`.
func newSFTPCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &sftpOptions{}
	cmd := &cobra.Command{
		Use:   "sftp [flags] <src> <dst>",
		Short: "Transfer files between local and remote over SFTP",
		Long: `Transfer files between the local filesystem and a JumpServer asset over SFTP.

One side must be remote: <asset>[@<server>]:<path> (the server alias defaults
to the configured default server). The other side is a local path. The
direction is detected automatically:

  Download (remote -> local):  jms sftp my-host@prod:/tmp/data.csv ./data.csv
  Upload (local -> remote):    jms sftp ./report.pdf my-host:/reports/report.pdf
  Recursive upload:            jms sftp -R --skip-hidden ./project/ host:/tmp/project/

Remote-to-remote relay is not implemented in this build: a spec with two
remote sides fails cleanly with exit code 1. Copy through a local intermediate
instead.

Status lines and verification progress are written to stderr. On success a
one-line completion summary from the transfer engine is written to stdout and
the exit code is 0. Runtime failures are reported on stderr with exit code 1;
invalid flags or transfer specs are usage errors (exit code 2) reported before
any network access.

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
	return cmd
}

// relayEndpoint renders a remote transfer spec endpoint for diagnostics.
func relayEndpoint(asset, server, path string) string {
	if server == "" {
		return asset + ":" + path
	}
	return asset + "@" + server + ":" + path
}

// runSFTP validates the flags and transfer spec, authenticates, resolves the
// remote asset and runs a direct transfer. Remote-to-remote relay specs are
// rejected before any config or network access.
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
	if parsed.Relay != nil {
		relay := parsed.Relay
		return fmt.Errorf(
			"remote-to-remote relay not implemented: relay is not yet implemented in this build (%s -> %s); copy via a local intermediate or transfer one side at a time: %w",
			relayEndpoint(relay.SrcAsset, relay.SrcServer, relay.SrcPath),
			relayEndpoint(relay.DstAsset, relay.DstServer, relay.DstPath),
			transfer.ErrUnsupported)
	}
	spec := parsed.Direct
	if spec == nil {
		return fmt.Errorf("could not determine transfer direction for %q -> %q", src, dst)
	}

	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	// An empty server alias selects the configured default server.
	server, err := resolveServer(store, spec.Server)
	if err != nil {
		return err
	}
	// SFTP may use the normal interactive MFA prompt; the transfer engine
	// itself never touches stdin.
	session, err := authenticate(ctx, deps, server, newPrompter(deps))
	if err != nil {
		return err
	}

	slog.Info("Resolving asset", "asset", spec.Asset, "server", server.Name)
	// Respect --account; no protocol override, matching the Python CLI. The
	// resolved asset already carries the selected account, so it does not need
	// to be passed to transfer.Direct separately.
	asset, err := session.ResolveAsset(ctx, spec.Asset, opts.account, "")
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return fmt.Errorf("asset %q not found on server %q: %w", spec.Asset, server.Name, err)
		}
		return fmt.Errorf("resolve asset %q on server %q: %w", spec.Asset, server.Name, err)
	}

	direction := "download"
	if spec.IsUpload {
		direction = "upload"
	}
	slog.Debug("starting direct transfer",
		"direction", direction, "asset", asset.Name, "server", server.Name,
		"workers", opts.parallel, "policy", policy, "split_policy", splitPolicy)

	xferOpts := transfer.Options{
		Workers:     opts.parallel,
		Policy:      policy,
		SplitPolicy: splitPolicy,
		Chroot:      opts.chroot,
		NoVerify:    opts.noVerify,
		Recursive:   opts.recursive,
		SkipHidden:  opts.skipHidden,
		// Human status lines (verification rounds, retries, final completion)
		// go to stderr; stdout is reserved for the completion summary.
		Status: func(message string) {
			fmt.Fprintln(deps.Stderr, message)
		},
	}

	summary, err := deps.RunDirect(ctx, session, asset, *spec, xferOpts)
	if err != nil {
		// %w keeps the engine's typed sentinel errors discoverable; the
		// library's error text is already secret-free.
		return fmt.Errorf("sftp: %w", err)
	}
	fmt.Fprintf(deps.Stdout, "Transfer complete: %s, %d file(s), %d bytes (%d task(s), %d worker(s))\n",
		summary.Direction, summary.Files, summary.TotalBytes, summary.Tasks, summary.Workers)
	return nil
}
