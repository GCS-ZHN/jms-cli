package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// openStore opens the config store for one invocation. An empty path selects
// the platform default resolved by the config package.
func openStore(deps Deps, path string) (*config.Store, error) {
	store, err := deps.OpenStore(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	if store == nil {
		return nil, errors.New("open config: no store available")
	}
	return store, nil
}

// resolveServer returns the target server with its credentials. An empty alias
// selects the configured default. Only the selected server's secrets are
// resolved; the metadata needed to find the default is read with Store.Load,
// which never touches the keyring.
func resolveServer(store *config.Store, alias string) (config.Server, error) {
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
	return server, nil
}

// unknownServerError lists the configured aliases (metadata only, never
// secrets) so a mistyped @server is easy to correct.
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

// authenticate logs in to server, wiring the interactive MFA prompt callback.
// Only the server alias is logged; credentials and session material never are.
func authenticate(ctx context.Context, deps Deps, server config.Server, p *prompter) (jumpserver.Session, error) {
	slog.Info("Authenticating to JumpServer", "server", server.Name)
	session, err := deps.Login(ctx, server, jumpserver.LoginOptions{MFA: p.mfaProvider()})
	if err != nil {
		return nil, fmt.Errorf("authenticate to server %q: %w", server.Name, err)
	}
	return session, nil
}

// noArgs returns an argument validator that rejects any positional argument.
func noArgs(what string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return usagef("%s does not accept positional arguments (got %q)", what, args[0])
		}
		return nil
	}
}

// printWarnings writes non-fatal warnings from config mutations to stderr.
func printWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "Warning: %s\n", warning)
	}
}
