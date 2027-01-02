package cli

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
)

func newCacheCommand(deps Deps) *cobra.Command {
	cacheCmd := &cobra.Command{
		Use:   "cache",
		Short: "Inspect or clear cached JumpServer Web authentication",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown cache subcommand %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cacheCmd.AddCommand(
		&cobra.Command{
			Use:   "status [server]",
			Short: "List cached authentication metadata without revealing credentials",
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				filter := ""
				if len(args) == 1 {
					filter = args[0]
				}
				return runCacheStatus(deps, filter)
			},
		},
		&cobra.Command{
			Use:   "clear [server]",
			Short: "Delete cached authentication state for all servers or one alias",
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				alias := ""
				if len(args) == 1 {
					alias = args[0]
				}
				return runCacheClear(deps, alias)
			},
		},
	)
	return cacheCmd
}

func runCacheStatus(deps Deps, filter string) error {
	dir, err := authcache.DefaultDir()
	if err != nil {
		return err
	}
	statuses, err := authcache.StatusList(dir)
	if err != nil {
		return fmt.Errorf("inspect authentication cache: %w", err)
	}
	filtered := statuses[:0]
	for _, status := range statuses {
		if filter == "" || status.Server == filter {
			filtered = append(filtered, status)
		}
	}
	statuses = filtered
	sort.Slice(statuses, func(i, j int) bool {
		if statuses[i].Server != statuses[j].Server {
			return statuses[i].Server < statuses[j].Server
		}
		if statuses[i].BaseURL != statuses[j].BaseURL {
			return statuses[i].BaseURL < statuses[j].BaseURL
		}
		return statuses[i].Username < statuses[j].Username
	})
	if len(statuses) == 0 {
		_, err := fmt.Fprintln(deps.Stdout, "No cached authentication state.")
		return err
	}
	w := tabwriter.NewWriter(deps.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SERVER\tBASE URL\tUSERNAME\tSTATE")
	for _, status := range statuses {
		var states []string
		if status.Session {
			states = append(states, "cookie")
		}
		if status.Bearer && !status.BearerUntil.IsZero() {
			states = append(states, "api (expires "+status.BearerUntil.UTC().Format("2006-01-02T15:04:05Z")+")")
		} else if status.Bearer {
			states = append(states, "api")
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			status.Server, status.BaseURL, status.Username, strings.Join(states, ", "))
	}
	return w.Flush()
}

func runCacheClear(deps Deps, alias string) error {
	dir, err := authcache.DefaultDir()
	if err != nil {
		return err
	}
	removed, err := authcache.ClearDir(dir, alias)
	if err != nil {
		return fmt.Errorf("clear authentication cache: %w", err)
	}
	scope := "all servers"
	if alias != "" {
		scope = "server " + alias
	}
	_, err = fmt.Fprintf(deps.Stdout, "Cleared %d cached authentication record(s) for %s.\n", removed, scope)
	return err
}
