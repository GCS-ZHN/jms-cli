package cli

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/helper"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// newServeCommand builds the asset-side `jms serve` helper. Tunnel owners
// start this command inside KoKo's registered shell; it is also documented so
// an operator can install and probe the matching binary on an asset.
func newServeCommand(deps Deps) *cobra.Command {
	var (
		listen         string
		protocol       int
		sftpPath       string
		maxConnections int
		stdinWindow    string
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the internal asset-side helper used by jms tunnel",
		Long: `Run the asset-side helper inside a tunnel's registered shell.

This command is started automatically by a local tunnel owner. It is not a
general network service: it binds only a loopback address, announces its build
and protocol before accepting a private token on stdin, and exits when the
tunnel shell or token input closes. The client, local tunnel process and this
helper must come from the same jms build.

The stdout stream is the startup handshake and must remain free of diagnostics.
The asset-side helper requires Linux or macOS.`,
		Args: noArgs("serve"),
		RunE: func(cmd *cobra.Command, args []string) error {
			window, err := rpc.ParseStdinWindow(stdinWindow)
			if err != nil {
				return fmt.Errorf("invalid --stdin-window: %w", err)
			}
			// The asset-side helper is genuinely Unix-only: it manages Unix
			// process groups and PTYs on the remote asset. Local Windows clients
			// still drive a Linux/macOS helper through the tunnel owner.
			if runtime.GOOS == "windows" {
				return errors.New("serve: the asset-side helper is only supported on Linux and macOS")
			}
			cfg := helper.Config{
				Listen:         listen,
				Protocol:       protocol,
				Build:          buildinfo.Current(buildVersion()),
				SFTPPath:       sftpPath,
				StdinWindow:    window,
				MaxConnections: maxConnections,
				Stdin:          deps.Stdin,
				Stdout:         deps.Stdout,
				Stderr:         deps.Stderr,
			}
			return helper.Serve(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", helper.DefaultListen, "loopback host:port to bind")
	cmd.Flags().IntVar(&protocol, "protocol", rpc.ProtocolVersion, "tunnel RPC protocol version")
	cmd.Flags().StringVar(&sftpPath, "sftp-server", "", "absolute path to the asset sftp-server executable")
	cmd.Flags().StringVar(&stdinWindow, "stdin-window", "1MiB",
		"helper stdin byte-credit window (e.g. 512KiB, 4MiB; 32KiB..64MiB)")
	cmd.Flags().IntVar(&maxConnections, "max-connections", 16, "maximum concurrent helper RPC connections")
	return cmd
}
