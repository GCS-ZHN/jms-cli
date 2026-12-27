package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/mcp"
)

// mcpConfigEnv is the environment variable consulted by `jms mcp` (and only
// by that command) when no nonempty --config flag is given.
const mcpConfigEnv = "JMS_CONFIG"

// resolveMCPConfigPath applies the mcp-only configuration precedence:
//
//	explicit nonempty --config  >  nonempty JMS_CONFIG  >  "" (platform default)
//
// An empty result means the platform default path is resolved later per tool
// through config.Open. Other commands never call this helper, so they do not
// honor JMS_CONFIG.
func resolveMCPConfigPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if env := os.Getenv(mcpConfigEnv); env != "" {
		return env
	}
	return ""
}

// serveMCP is the production RunMCP dependency: it serves MCP over stdio with
// production dependencies. The MCP package owns the transport (os.Stdin and
// os.Stdout) and logs to stderr, so the CLI wrapper writes nothing to stdout
// itself; stdout stays reserved for MCP protocol messages.
func serveMCP(ctx context.Context, configPath, version string) error {
	return mcp.Serve(ctx, mcp.Options{ConfigPath: configPath, Version: version})
}

// newMCPCommand builds `jms mcp`.
func newMCPCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Start a local MCP (Model Context Protocol) stdio server",
		Long: `Start a local MCP (Model Context Protocol) server on stdin/stdout.

The server exposes tools for listing configuration and assets, resolving
assets, running commands and transferring files over SFTP. It speaks MCP over
stdin/stdout until the client disconnects (EOF) or the context is cancelled.
stdout carries only MCP protocol messages; diagnostics and logs go to stderr.

Configuration defaults to the platform config path. A nonempty JMS_CONFIG
environment variable overrides that default, and an explicit --config PATH
takes precedence over JMS_CONFIG. Only this command honors JMS_CONFIG.

Example MCP client configuration:
  command: jms
  args: ["mcp"]`,
		Args: noArgs("mcp"),
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath := resolveMCPConfigPath(rootOpts.configPath)
			// Pass the ldflags-injectable build version (the same value
			// --version prints) as the MCP implementation version.
			err := deps.RunMCP(cmd.Context(), configPath, buildVersion())
			if err != nil {
				// A cancelled context or a client EOF is a normal shutdown for
				// the stdio server (Serve already reports EOF as nil; this
				// also tolerates wrapped EOF/cancel from the transport).
				if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
					return nil
				}
				return fmt.Errorf("mcp server: %w", err)
			}
			return nil
		},
	}
}
