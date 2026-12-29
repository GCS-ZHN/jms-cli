//go:build windows

package cli

import (
	"context"
	"errors"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

var errTunnelUnsupported = errors.New("tunnel is not supported on Windows")

func newTunnelCommand(_ Deps, _ *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "tunnel",
		Short: "Manage reusable SSH tunnels (not supported on Windows)",
		Args:  noArgs("tunnel"),
		RunE: func(*cobra.Command, []string) error {
			return errTunnelUnsupported
		},
	}
}

func runExecTunnel(context.Context, Deps, string, Target, []string, *execOptions) error {
	return errTunnelUnsupported
}

func runLoginTunnel(context.Context, Deps, string, Target, *loginOptions) error {
	return errTunnelUnsupported
}

func runSFTPTunnel(context.Context, Deps, string, transfer.ParsedSpec, *sftpOptions, transfer.ChunkPolicy, transfer.ChunkSplitPolicy) error {
	return errTunnelUnsupported
}

func runSSHPipeTunnel(context.Context, Deps, sshPipeRequest) error {
	return errTunnelUnsupported
}
