package cli

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/stat"
)

// statOptions holds the flags of `stat`.
type statOptions struct {
	since    string
	until    string
	timezone string
	jsonOut  bool
	pageSize int
	maxPages int
}

// newStatCommand builds `jms stat [server]`.
func newStatCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &statOptions{}
	cmd := &cobra.Command{
		Use:   "stat [server]",
		Short: "Take one snapshot of this account's JumpServer audits",
		Long: `Take one snapshot of this account's audit records in [SINCE, UNTIL).

The optional server argument may be written with or without a leading "@";
omitting it uses the default server. Only the current user's asset sessions
and platform logins are read. No asset session is opened, and authentication
is identical to the other commands.

Dates denote midnight; omitted bounds use today at midnight in --timezone and
the current time. SINCE is inclusive and UNTIL is exclusive, and UNTIL must
not be in the future. The snapshot time is captured before authentication, so
this command's own login is not part of the snapshot.

Pagination reads newest-first pages completely; incomplete, drifting or
overlap-inconsistent audit data fails with an error instead of reporting
zeroes. The JSON snapshot is sanitized to a fixed field whitelist.

Audit sessions are not counts of underlying SSH authentications.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usagef("stat accepts at most one server argument, got %d", len(args))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			serverArg := ""
			if len(args) == 1 {
				serverArg = parseServerArg(args[0])
			}
			return runStat(cmd.Context(), deps, rootOpts.configPath, serverArg, opts)
		},
	}
	cmd.Flags().StringVar(&opts.since, "since", "",
		"inclusive ISO date/time (default: today at midnight in --timezone)")
	cmd.Flags().StringVar(&opts.until, "until", "",
		"exclusive ISO date/time (default: current time)")
	cmd.Flags().StringVar(&opts.timezone, "timezone", stat.DefaultTimezone,
		"timezone for dates or datetimes without an explicit offset")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "emit a sanitized JSON snapshot")
	cmd.Flags().IntVar(&opts.pageSize, "page-size", stat.DefaultPageSize,
		"maximum audit records requested per page (1-1000)")
	cmd.Flags().IntVar(&opts.maxPages, "max-pages", stat.DefaultMaxPages,
		"per-endpoint page budget; incomplete data is an error, not zero (1-10000)")
	return cmd
}

// runStat validates flags, captures the snapshot upper bound before
// authentication, logs in through the normal prompt wiring, reads both
// user-scoped audit endpoints through the optional AuditReader interface and
// prints either the sanitized JSON snapshot or the human summary.
//
// Flag values, timezone, timestamps and the window are validated before any
// config or network access, so usage and window errors have no side effects.
// Nothing is written to stdout unless a complete snapshot was collected.
func runStat(ctx context.Context, deps Deps, configPath, serverArg string, opts *statOptions) error {
	if opts.pageSize < 1 || opts.pageSize > stat.MaxPageSize {
		return usagef("invalid --page-size %d: must be between 1 and %d", opts.pageSize, stat.MaxPageSize)
	}
	if opts.maxPages < 1 || opts.maxPages > stat.MaxPages {
		return usagef("invalid --max-pages %d: must be between 1 and %d", opts.maxPages, stat.MaxPages)
	}
	if strings.TrimSpace(opts.timezone) == "" {
		return usagef("invalid --timezone %q: unknown timezone", opts.timezone)
	}
	loc, err := time.LoadLocation(opts.timezone)
	if err != nil {
		return usagef("invalid --timezone %q: unknown timezone", opts.timezone)
	}

	// Capture the upper bound before authentication so the command's own
	// login (which happens after this point) is always outside [since, until).
	captured := deps.Now().In(loc).Truncate(time.Microsecond)
	begin := stat.Midnight(captured, loc)
	if opts.since != "" {
		begin, err = stat.ParseTimestamp(opts.since, loc)
		if err != nil {
			return err
		}
	}
	end := captured
	if opts.until != "" {
		end, err = stat.ParseTimestamp(opts.until, loc)
		if err != nil {
			return err
		}
	}
	if err := stat.ValidateBounds(begin, end, captured); err != nil {
		return err
	}

	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	server, err := resolveServer(store, serverArg)
	if err != nil {
		return err
	}
	session, err := authenticate(ctx, deps, server, newPrompter(deps))
	if err != nil {
		return err
	}
	reader, ok := session.(jumpserver.AuditReader)
	if !ok {
		return fmt.Errorf("server %q session does not support audit snapshots", server.Name)
	}

	slog.Debug("collecting audit snapshot", "server", server.Name,
		"since", stat.FormatTimestamp(begin), "until", stat.FormatTimestamp(end))
	snapshot, err := stat.CollectSnapshot(ctx, reader,
		stat.ServerInfo{Alias: server.Name, Host: server.Host, Username: server.Username},
		begin, end,
		stat.Options{PageSize: opts.pageSize, MaxPages: opts.maxPages, SnapshotAt: captured})
	if err != nil {
		return err
	}
	if opts.jsonOut {
		return stat.WriteJSON(deps.Stdout, snapshot)
	}
	_, err = fmt.Fprintln(deps.Stdout, stat.FormatSnapshot(snapshot))
	return err
}
