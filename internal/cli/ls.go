package cli

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
)

// lsOptions holds the flags of `ls`.
type lsOptions struct {
	search string
	limit  int
}

// newLSCommand builds `jms ls [server]`.
func newLSCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &lsOptions{}
	cmd := &cobra.Command{
		Use:   "ls [server]",
		Short: "List available assets on a JumpServer",
		Long: `List available assets on a JumpServer.

The optional server argument may be written with or without a leading "@";
omitting it uses the default server. --search ignores --limit and searches all
pages, matching the library's asset-listing contract.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usagef("ls accepts at most one server argument, got %d", len(args))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLS(cmd.Context(), deps, rootOpts.configPath, args, opts)
		},
	}
	cmd.Flags().StringVarP(&opts.search, "search", "q", "", "search keyword")
	cmd.Flags().IntVarP(&opts.limit, "limit", "n", 50,
		"maximum number of assets to list (ignored with --search)")
	return cmd
}

// runLS authenticates, lists assets and prints the table. Failures never write
// to stdout.
func runLS(ctx context.Context, deps Deps, configPath string, args []string, opts *lsOptions) error {
	serverArg := ""
	if len(args) == 1 {
		serverArg = parseServerArg(args[0])
	}
	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	slog.Debug("config store resolved", "path", store.Path())
	server, err := resolveServer(store, serverArg)
	if err != nil {
		return err
	}
	session, err := authenticate(ctx, deps, server, newPrompter(deps))
	if err != nil {
		return err
	}

	slog.Debug("listing assets", "server", server.Name, "limit", opts.limit, "search", opts.search != "")
	assets, err := session.ListAssets(ctx, opts.search, opts.limit)
	if err != nil {
		return fmt.Errorf("list assets on server %q: %w", server.Name, err)
	}
	printAssets(deps.Stdout, assets)
	return nil
}
