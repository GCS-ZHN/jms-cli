package mcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

const (
	// defaultListLimit is the asset cap used by jms_ls when keyword is empty.
	// A non-empty keyword searches every page and ignores this limit.
	defaultListLimit = 50
	// autoBackend lets the transport registry try SSH and then WebSocket.
	autoBackend = "auto"
	// defaultExecTimeoutSeconds is the overall jms_exec timeout when omitted.
	defaultExecTimeoutSeconds = 30
	// relayBothRemoteMessage is the exact error text required by the relay
	// tool contract when both sides are not remote specs.
	relayBothRemoteMessage = "both src_spec and dst_spec must be remote <asset>[@server]:<path>"
)

// toolset holds the immutable per-server configuration shared by all tool
// handlers. It holds no sessions, tokens or mutable per-call state, so the
// handlers may run concurrently.
type toolset struct {
	defaultConfigPath string
	deps              Deps
}

// configPath resolves the configuration file for one tool call.
//
// Like the Python reference's _cfg helper, an explicitly supplied config_path
// (even the empty string) overrides the server default; only an omitted
// argument falls back to the server's config path. An empty result selects
// the platform default inside config.Open.
func (t *toolset) configPath(explicit *string) string {
	if explicit != nil {
		return *explicit
	}
	return t.defaultConfigPath
}

// optionalString returns the pointed-to string, or "" when omitted/null.
func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// textResult wraps plain text as the single text content item of a successful
// tool call. Python returns strings, so errors are normal results whose text
// starts with "ERROR: " rather than protocol errors.
func textResult(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

// fail formats a tool failure as Python-compatible "ERROR: ..." text and
// scrubs any credential known to this call from the message.
func (t *toolset) fail(scrub *secretScrubber, err error) (*sdk.CallToolResult, any, error) {
	return textResult("ERROR: " + scrub.clean(err.Error())), nil, nil
}

// openStore opens the config store for one tool call. Every call opens a
// fresh store; no config state is shared between calls.
func (t *toolset) openStore(path string) (*config.Store, error) {
	store, err := t.deps.OpenConfig(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	if store == nil {
		return nil, errors.New("open config: no store available")
	}
	return store, nil
}

// endpoint is one resolved JumpServer endpoint: the selected server, its fresh
// authenticated session and the asset resolved on that server.
type endpoint struct {
	server  config.Server
	session jumpserver.Session
	asset   jumpserver.Asset
}

// resolveServer selects and resolves the target server.
//
// An empty alias selects the configured default server, mirroring the Python
// reference's _get_server. Only the selected server's credentials are
// resolved; finding the default reads metadata via Store.Load and never
// touches the keyring.
func (t *toolset) resolveServer(store *config.Store, alias string, scrub *secretScrubber) (config.Server, error) {
	if alias == "" {
		cfg, err := store.Load()
		if err != nil {
			return config.Server{}, err
		}
		if cfg.Default == "" {
			return config.Server{}, fmt.Errorf(
				"no default server is configured in %s; add one with 'jms config add <alias>'",
				store.Path())
		}
		alias = cfg.Default
	}
	server, err := store.Resolve(alias)
	if err != nil {
		if errors.Is(err, config.ErrServerNotFound) {
			return config.Server{}, unknownServerError(store, alias)
		}
		return config.Server{}, fmt.Errorf("load server %q: %w", alias, err)
	}
	// Register credentials before any operation that can fail so every error
	// path through this call is scrubbed defensively.
	scrub.add(server.Password, server.OTPSecret)
	return server, nil
}

// unknownServerError lists configured aliases (metadata only, never secrets)
// so a mistyped server argument is easy to correct.
func unknownServerError(store *config.Store, alias string) error {
	var available []string
	if cfg, err := store.Load(); err == nil && cfg != nil {
		for name := range cfg.Servers {
			available = append(available, name)
		}
		sort.Strings(available)
	}
	if len(available) == 0 {
		return fmt.Errorf("server %q not found in %s; add one with 'jms config add %s'",
			alias, store.Path(), alias)
	}
	return fmt.Errorf("server %q not found in %s (available: %s)",
		alias, store.Path(), strings.Join(available, ", "))
}

// authenticate logs in once for this tool call.
//
// LoginOptions intentionally carries no MFA provider: MCP stdio is the
// protocol stream and must never be used for interactive prompts. A configured
// OTP secret still works automatically; otherwise Login reports that MFA is
// required, matching the Python reference's session without otp_prompt.
func (t *toolset) authenticate(ctx context.Context, server config.Server, scrub *secretScrubber) (jumpserver.Session, error) {
	session, err := t.deps.Login(ctx, server, jumpserver.LoginOptions{})
	if err != nil {
		return nil, fmt.Errorf("authenticate to server %q: %w", server.Name, err)
	}
	if session == nil {
		return nil, fmt.Errorf("authenticate to server %q: login returned no session", server.Name)
	}
	scrub.add(session.SessionID())
	return session, nil
}

// resolveEndpoint selects a server, logs in and resolves one asset on it.
//
// side is "" for single-endpoint tools and "source"/"destination" for the
// relay tool, so relay failures identify the failing endpoint. The caller
// chooses the asset's account and protocol by leaving them empty (the
// server-side selection then applies, as in the Python tools).
func (t *toolset) resolveEndpoint(
	ctx context.Context,
	store *config.Store,
	serverAlias, assetName string,
	scrub *secretScrubber,
	side string,
) (endpoint, error) {
	wrap := func(err error) (endpoint, error) {
		if side == "" {
			return endpoint{}, err
		}
		return endpoint{}, fmt.Errorf("relay %s: %w", side, err)
	}

	server, err := t.resolveServer(store, serverAlias, scrub)
	if err != nil {
		return wrap(err)
	}
	session, err := t.authenticate(ctx, server, scrub)
	if err != nil {
		return wrap(err)
	}
	asset, err := session.ResolveAsset(ctx, assetName, "", "")
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return wrap(fmt.Errorf("asset %q not found on server %q: %w", assetName, server.Name, err))
		}
		return wrap(fmt.Errorf("resolve asset %q on server %q: %w", assetName, server.Name, err))
	}
	return endpoint{server: server, session: session, asset: asset}, nil
}

// formatConfigList renders server metadata exactly like the Python tool:
//
//	{name:<16} {host:<32} {username:<16} *
//
// with the star only on the default server. Lines without a star have trailing
// padding removed. Aliases are sorted for deterministic output (Go maps do
// not preserve YAML order).
func formatConfigList(cfg *config.Config) string {
	if cfg == nil || len(cfg.Servers) == 0 {
		return "No servers configured."
	}
	names := make([]string, 0, len(cfg.Servers))
	for name := range cfg.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	lines := make([]string, 0, len(names))
	for _, name := range names {
		server := cfg.Servers[name]
		line := fmt.Sprintf("%-16s %-32s %-16s", name, server.Host, server.Username)
		if name == cfg.Default {
			line += " *"
		} else {
			line = strings.TrimRight(line, " ")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
