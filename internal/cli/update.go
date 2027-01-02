package cli

import (
	"context"
	"fmt"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	tunruntime "github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
	"github.com/GCS-ZHN/jms-cli/internal/update"
)

func newUpdateCommand(deps Deps) *cobra.Command {
	var check bool
	var sources []string
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Check for or install a newer signed jms release",
		Long: `Check the configured release source and install the newest stable release.

The manifest and executable must be signed by a P-384 release key embedded in
this build. jms update replaces only the local jms installation; it does not
restart tunnels or update asset-side helpers. Stop local tunnel and forward
owners before applying an update.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := update.Options{
				Current:      buildVersion(),
				Sources:      append([]string(nil), sources...),
				Check:        check,
				ReleaseBuild: update.IsReleaseBuild(),
				CheckActiveOwners: func(ctx context.Context) error {
					m := tunruntime.Manager{BuildInfo: buildinfo.Current(buildVersion())}
					statuses, err := m.List(ctx)
					if err != nil {
						return fmt.Errorf("cannot inspect local tunnel owners: %w", err)
					}
					if len(statuses) > 0 {
						return fmt.Errorf("update refused while %d local tunnel/forward owner(s) are running; stop them with jms tunnel down / jms forward down and retry", len(statuses))
					}
					return nil
				},
			}
			res, err := deps.Update(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if !res.Available {
				if res.Latest != "" && res.Latest != res.Current {
					fmt.Fprintf(cmd.OutOrStdout(), "jms %s is newer than the latest stable release %s; nothing to do.\n", res.Current, res.Latest)
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "jms %s is up to date.\n", res.Current)
				return nil
			}
			if check {
				fmt.Fprintf(cmd.OutOrStdout(), "jms %s is available (current %s); run jms update to install it.\n", res.Latest, res.Current)
				return nil
			}
			if runtime.GOOS == "windows" {
				fmt.Fprintf(cmd.OutOrStdout(), "jms %s verified; the update will finish after this jms process exits. The next jms command waits for it and reports any failure.\n", res.Latest)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Updated jms %s -> %s.\n", res.Current, res.Latest)
			}
			if strings.TrimSpace(res.Source) != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Release source: %s\n", res.Source)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Running processes and existing tunnel owners keep the old build; remote helpers were not updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "check for an update without downloading or replacing jms")
	cmd.Flags().StringArrayVar(&sources, "source", nil, "release origin (HTTPS URL, or github); repeat to set the complete fallback order")
	return cmd
}
