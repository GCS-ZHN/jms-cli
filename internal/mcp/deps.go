package mcp

import (
	"context"
	"log/slog"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// Deps holds the side-effecting dependencies of the MCP adapter.
//
// The zero value selects the production implementations. Package tests inject
// fakes so no real JumpServer, config file or operating-system keyring is
// touched; production callers should leave every field nil.
type Deps struct {
	// OpenConfig opens the config store at path; an empty path selects the
	// platform default. Defaults to config.Open.
	OpenConfig func(path string) (*config.Store, error)
	// Login authenticates to one JumpServer and returns a fresh session. A
	// nil MFA provider is used, so login never reads stdin. Defaults to
	// jumpserver.Login.
	Login func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error)
	// OpenBackend opens a terminal through the transport registry. Defaults
	// to transport.OpenBackend.
	OpenBackend func(ctx context.Context, backend string, session jumpserver.Session, asset jumpserver.Asset) (transport.Terminal, error)
	// Direct executes a direct (local <-> remote) transfer. Defaults to
	// transfer.Direct.
	Direct func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec transfer.TransferSpec, opts transfer.Options) (transfer.Summary, error)
	// Relay executes a remote-to-remote transfer. Defaults to transfer.Relay.
	Relay func(ctx context.Context, srcSession jumpserver.Session, srcAsset jumpserver.Asset, dstSession jumpserver.Session, dstAsset jumpserver.Asset, spec transfer.RelaySpec, opts transfer.Options) (transfer.Summary, error)
}

// DefaultDeps returns the production dependencies.
func DefaultDeps() Deps {
	return Deps{
		OpenConfig:  config.Open,
		Login:       jumpserver.Login,
		OpenBackend: transport.OpenBackend,
		Direct:      transfer.Direct,
		Relay:       transfer.Relay,
	}
}

// withDefaults fills unset dependencies without mutating the caller's value.
func (d Deps) withDefaults() Deps {
	defaults := DefaultDeps()
	if d.OpenConfig == nil {
		d.OpenConfig = defaults.OpenConfig
	}
	if d.Login == nil {
		d.Login = defaults.Login
	}
	if d.OpenBackend == nil {
		d.OpenBackend = defaults.OpenBackend
	}
	if d.Direct == nil {
		d.Direct = defaults.Direct
	}
	if d.Relay == nil {
		d.Relay = defaults.Relay
	}
	return d
}

// Options configures a server built by NewServer or served by Serve.
type Options struct {
	// ConfigPath is the default configuration file for tool calls that omit
	// config_path. An empty value selects the platform default through
	// config.Open. A tool's explicit config_path argument, including an empty
	// string, overrides this default for that call.
	ConfigPath string
	// Version is the MCP implementation version reported to clients. Empty
	// selects "dev"; release wiring can pass the build version here.
	Version string
	// Deps overrides production dependencies. The zero value uses
	// DefaultDeps; only tests should inject fakes.
	Deps Deps
	// Logger receives SDK server logs (session lifecycle and protocol
	// errors). Nil selects a text logger on os.Stderr; logs never use stdout
	// because the stdio transport reserves it for MCP protocol messages. Pass
	// slog.New(slog.DiscardHandler) to silence logs in tests.
	Logger *slog.Logger
}
