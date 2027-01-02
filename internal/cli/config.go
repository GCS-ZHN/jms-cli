package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/config"
)

// newConfigCommand builds the `jms config` command group.
func newConfigCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage JumpServer server configurations",
		Long: `Manage JumpServer server configurations.

Without a subcommand, 'jms config' prints this help.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown config subcommand %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newConfigAddCommand(deps, rootOpts),
		newConfigUpdateCommand(deps, rootOpts),
		newConfigListCommand(deps, rootOpts),
		newConfigRemoveCommand(deps, rootOpts),
		newConfigSetDefaultCommand(deps, rootOpts),
		newConfigMigrateCommand(deps, rootOpts),
	)
	return cmd
}

// parseCredentialBackend parses the --credential-backend flag value.
func parseCredentialBackend(value string) (config.CredentialBackend, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto":
		return config.BackendAuto, nil
	case "keyring":
		return config.BackendKeyring, nil
	case "aes":
		return config.BackendAES, nil
	default:
		return "", fmt.Errorf("invalid credential backend %q: must be auto, keyring, or aes", value)
	}
}

// configAddOptions holds the flags of `config add`.
type configAddOptions struct {
	setDefault        bool
	credentialBackend string
}

// newConfigAddCommand builds `jms config add <alias>`.
func newConfigAddCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &configAddOptions{}
	cmd := &cobra.Command{
		Use:   "add <alias>",
		Short: "Add or replace a server configuration (interactive)",
		Long: `Add or replace a JumpServer server configuration.

Prompts for host, username, password (hidden, entered twice) and an optional
hidden OTP secret, then validates the credentials against the server with full
dual authentication (including MFA) BEFORE saving anything. Nothing is written
if validation fails.

The first server added becomes the default; --set-default overrides that.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usagef("config add requires exactly one server alias, got %d", len(args))
			}
			if strings.TrimSpace(args[0]) == "" {
				return usagef("server alias must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigAdd(cmd.Context(), deps, rootOpts.configPath, args[0], opts)
		},
	}
	cmd.Flags().BoolVar(&opts.setDefault, "set-default", false,
		"set this server as the default server")
	cmd.Flags().StringVar(&opts.credentialBackend, "credential-backend",
		string(config.BackendAuto), "credential backend: auto, keyring, or aes")
	return cmd
}

// newConfigUpdateCommand builds `jms config update <alias>`.
func newConfigUpdateCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "update <alias>",
		Short: "Update an existing server configuration (interactive)",
		Long: `Update an existing JumpServer server configuration in place.

Prompts for host, username, password (hidden; a new value is entered twice)
and OTP secret, showing the current host and username as defaults. Pressing
Enter keeps the current value for a field; enter '-' for the OTP secret to
remove automatic TOTP. The merged credentials are validated against the server
with full dual authentication (including MFA) BEFORE saving anything. Nothing
is written if validation fails or if the configuration entry changes while
validation is in progress.

The alias, default server and credential backend are preserved; a legacy v1
file is upgraded to v2. Use 'jms config add <alias>' to create or replace a
server and 'jms config migrate' to change its credential backend.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usagef("config update requires exactly one server alias, got %d", len(args))
			}
			if strings.TrimSpace(args[0]) == "" {
				return usagef("server alias must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigUpdate(cmd.Context(), deps, rootOpts.configPath, args[0])
		},
	}
}

// runConfigUpdate prompts for fields to change, validates the merged
// credentials and updates the server in place. Empty answers keep the current
// value and '-' clears the OTP secret. Secrets are read hidden, validated
// before the store is mutated, and never logged or printed.
func runConfigUpdate(ctx context.Context, deps Deps, configPath, alias string) error {
	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	cfg, err := store.Load()
	if err != nil {
		return err
	}
	current, ok := cfg.Servers[alias]
	if !ok {
		return unknownServerError(store, alias)
	}

	p := newPrompter(deps)

	hostInput, err := p.readVisible(fmt.Sprintf("Host [%s]: ", current.Host))
	if err != nil {
		return promptFailed("host", err)
	}
	hostInput = strings.TrimSpace(hostInput)

	usernameInput, err := p.readVisible(fmt.Sprintf("Username [%s]: ", current.Username))
	if err != nil {
		return promptFailed("username", err)
	}
	usernameInput = strings.TrimSpace(usernameInput)

	password, err := p.readSecret("Password (hidden, Enter keeps current): ")
	if err != nil {
		return promptFailed("password", err)
	}
	if password != "" {
		confirm, err := p.readSecret("Confirm password: ")
		if err != nil {
			return promptFailed("password confirmation", err)
		}
		if confirm != password {
			return errors.New("passwords do not match; configuration was not updated")
		}
	}

	otpSecret, err := p.readSecret("OTP secret (base32, hidden; Enter keeps current, '-' removes): ")
	if err != nil {
		return promptFailed("OTP secret", err)
	}
	otpSecret = strings.TrimSpace(otpSecret)

	update := config.ServerUpdate{
		Host:     hostInput,
		Username: usernameInput,
		Password: password,
	}
	switch otpSecret {
	case "":
		// Keep the current OTP secret.
	case "-":
		update.ClearOTPSecret = true
	default:
		update.OTPSecret = otpSecret
	}

	// Resolve only credentials that are kept, so replacing both secrets works
	// even when the previous keyring entry is unavailable or missing.
	merged, snapshot, err := store.ResolveUpdate(alias, update)
	if err != nil {
		return fmt.Errorf("%w; configuration was not updated", err)
	}

	// Validate with full dual auth (and MFA) before touching the config file.
	slog.Info("Validating credentials before saving", "server", alias)
	if _, err := authenticate(ctx, deps, merged, p); err != nil {
		return fmt.Errorf("%w; configuration was not updated", err)
	}

	report, err := store.UpdateIfUnchanged(alias, update, snapshot)
	if err != nil {
		return fmt.Errorf("%w; configuration was not updated", err)
	}

	// The report never contains secrets: only the path, resulting backends and
	// warnings (for example a cleanup failure after a committed update).
	fmt.Fprintf(deps.Stdout, "[OK] Server '%s' updated (%s)\n", alias, report.Path)
	if actual := report.Backends[alias]; actual != "" {
		fmt.Fprintf(deps.Stdout, "[OK] Credential backend: %s\n", actual)
	}
	printWarnings(deps.Stderr, report.Warnings)
	return nil
}

// runConfigAdd prompts for credentials, validates them and saves the server.
// Passwords are read hidden, validated before the store is mutated, and never
// logged or printed.
func runConfigAdd(ctx context.Context, deps Deps, configPath, alias string, opts *configAddOptions) error {
	preferred, err := parseCredentialBackend(opts.credentialBackend)
	if err != nil {
		return &UsageError{Err: err}
	}
	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}

	p := newPrompter(deps)

	host, err := p.readVisible("Host (e.g. jump.example.com or https://...): ")
	if err != nil {
		return promptFailed("host", err)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return errors.New("host is required; configuration was not saved")
	}

	username, err := p.readVisible("Username: ")
	if err != nil {
		return promptFailed("username", err)
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required; configuration was not saved")
	}

	password, err := p.readSecret("Password: ")
	if err != nil {
		return promptFailed("password", err)
	}
	if password == "" {
		return errors.New("password is required; configuration was not saved")
	}
	confirm, err := p.readSecret("Confirm password: ")
	if err != nil {
		return promptFailed("password confirmation", err)
	}
	if confirm != password {
		return errors.New("passwords do not match; configuration was not saved")
	}

	otpSecret, err := p.readSecret("OTP secret (base32, empty to enter the code each time): ")
	if err != nil {
		return promptFailed("OTP secret", err)
	}
	otpSecret = strings.TrimSpace(otpSecret)

	server := config.Server{
		Name:      alias,
		Host:      host,
		Username:  username,
		Password:  password,
		OTPSecret: otpSecret,
	}

	// Validate with full dual auth (and MFA) before touching the config file.
	slog.Info("Validating credentials before saving", "server", alias)
	if _, err := authenticate(ctx, deps, server, p); err != nil {
		return fmt.Errorf("%w; configuration was not saved", err)
	}

	report, err := store.Add(server, opts.setDefault, preferred)
	if err != nil {
		return err
	}

	// The report never contains secrets: only the path, resulting backends and
	// warnings (for example an AES fallback when the keyring is unavailable).
	actual := report.Backends[alias]
	fmt.Fprintf(deps.Stdout, "[OK] Server '%s' saved to %s\n", alias, report.Path)
	if actual != "" {
		fmt.Fprintf(deps.Stdout, "[OK] Credential backend: %s\n", actual)
	}
	if opts.setDefault {
		fmt.Fprintf(deps.Stdout, "[OK] '%s' set as default server.\n", alias)
	}
	printWarnings(deps.Stderr, report.Warnings)
	return nil
}

// newConfigListCommand builds `jms config list`.
func newConfigListCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured servers (metadata only)",
		Long: `List configured JumpServer servers, marking the default with "*".

Only server metadata is read: secrets are never resolved, decrypted or fetched
from the keyring, and the config file is never rewritten.`,
		Args: noArgs("config list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openStore(deps, rootOpts.configPath)
			if err != nil {
				return err
			}
			cfg, err := store.Load()
			if err != nil {
				return err
			}
			printConfigList(deps.Stdout, cfg)
			return nil
		},
	}
}

// configRemoveOptions holds the flags of `config remove`.
type configRemoveOptions struct {
	yes bool
}

// newConfigRemoveCommand builds `jms config remove <alias>`.
func newConfigRemoveCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &configRemoveOptions{}
	cmd := &cobra.Command{
		Use:   "remove <alias>",
		Short: "Remove a configured server",
		Long:  "Remove a JumpServer server configuration, asking for confirmation unless --yes is given.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usagef("config remove requires exactly one server alias, got %d", len(args))
			}
			if strings.TrimSpace(args[0]) == "" {
				return usagef("server alias must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigRemove(deps, rootOpts.configPath, args[0], opts.yes)
		},
	}
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

// runConfigRemove optionally confirms and then removes a server.
func runConfigRemove(deps Deps, configPath, alias string, yes bool) error {
	store, err := openStore(deps, configPath)
	if err != nil {
		return err
	}
	if !yes {
		// Check the alias before asking, using metadata only.
		cfg, err := store.Load()
		if err != nil {
			return err
		}
		if _, ok := cfg.Servers[alias]; !ok {
			return unknownServerError(store, alias)
		}
		p := newPrompter(deps)
		answer, err := p.readVisible(fmt.Sprintf("Remove server '%s'? [y/N]: ", alias))
		if err != nil {
			return promptFailed("confirmation", err)
		}
		if !isAffirmative(answer) {
			return fmt.Errorf("aborted: server %q was not removed", alias)
		}
	}
	report, err := store.Remove(alias)
	if err != nil {
		return err
	}
	fmt.Fprintf(deps.Stdout, "[OK] Server '%s' removed (%s)\n", alias, report.Path)
	printWarnings(deps.Stderr, report.Warnings)
	return nil
}

// isAffirmative reports whether a confirmation answer means yes.
func isAffirmative(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// newConfigSetDefaultCommand builds `jms config set-default <alias>`.
func newConfigSetDefaultCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "set-default <alias>",
		Short: "Set the default server used when @server is omitted",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usagef("config set-default requires exactly one server alias, got %d", len(args))
			}
			if strings.TrimSpace(args[0]) == "" {
				return usagef("server alias must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			alias := args[0]
			store, err := openStore(deps, rootOpts.configPath)
			if err != nil {
				return err
			}
			report, err := store.SetDefault(alias)
			if err != nil {
				return err
			}
			fmt.Fprintf(deps.Stdout, "[OK] '%s' set as default server.\n", alias)
			printWarnings(deps.Stderr, report.Warnings)
			return nil
		},
	}
}

// configMigrateOptions holds the flags of `config migrate`.
type configMigrateOptions struct {
	credentialBackend string
}

// newConfigMigrateCommand builds `jms config migrate [alias]`.
func newConfigMigrateCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &configMigrateOptions{}
	cmd := &cobra.Command{
		Use:   "migrate [alias]",
		Short: "Migrate credentials to a credential backend (and schema v2)",
		Long: `Migrate stored credentials to the requested credential backend.

With an alias, only that server is migrated; without one, every server is
migrated. Legacy v1 configurations are upgraded to v2. --credential-backend
auto prefers the system keyring and falls back to AES file encryption.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usagef("config migrate accepts at most one server alias, got %d", len(args))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			preferred, err := parseCredentialBackend(opts.credentialBackend)
			if err != nil {
				return &UsageError{Err: err}
			}
			alias := ""
			if len(args) == 1 {
				alias = args[0]
			}
			store, err := openStore(deps, rootOpts.configPath)
			if err != nil {
				return err
			}
			report, err := store.Migrate(alias, preferred)
			if err != nil {
				return err
			}
			if alias != "" {
				fmt.Fprintf(deps.Stdout, "[OK] Server '%s' migrated (%s)\n", alias, report.Path)
			} else {
				fmt.Fprintf(deps.Stdout, "[OK] Configuration migrated (%s)\n", report.Path)
			}
			if actual, ok := report.Backends[alias]; ok && alias != "" && actual != "" {
				fmt.Fprintf(deps.Stdout, "[OK] Credential backend: %s\n", actual)
			}
			printWarnings(deps.Stderr, report.Warnings)
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.credentialBackend, "credential-backend",
		string(config.BackendAuto), "target credential backend: auto, keyring, or aes")
	return cmd
}
