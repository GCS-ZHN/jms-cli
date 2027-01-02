package cli

import "github.com/spf13/cobra"

const (
	// viaTunnel is the only accepted value of --via.
	viaTunnel = "tunnel"
)

// validateVia enforces the explicit transport selection. A tunnel owns its
// SSH transport, so combining it with an explicitly selected backend is a
// usage error rather than a silent preference.
func validateVia(via string, backendChanged bool) error {
	if via == "" {
		return nil
	}
	if via != viaTunnel {
		return usagef("unsupported --via %q: only \"tunnel\" is supported", via)
	}
	if backendChanged {
		return usagef("--via tunnel cannot be combined with --backend; the tunnel owns the transport")
	}
	return nil
}

// rejectSelectorsWithoutTarget rejects --account and --protocol when a
// status or down command has no positional target. Without a target the
// command operates on every matching owner, so an account/protocol selector
// would be silently ignored; fail before any config or runtime access.
func rejectSelectorsWithoutTarget(what string, cmd *cobra.Command) error {
	for _, name := range []string{"account", "protocol"} {
		if cmd.Flags().Changed(name) {
			return usagef("%s: --%s requires a target", what, name)
		}
	}
	return nil
}

// rejectSelectorsWithAll rejects --account and --protocol when --all is
// selected. --all always covers every compatible owner, so those selectors
// cannot narrow it; fail instead of silently ignoring the requested scope.
func rejectSelectorsWithAll(what string, cmd *cobra.Command) error {
	for _, name := range []string{"account", "protocol"} {
		if cmd.Flags().Changed(name) {
			return usagef("%s: --all cannot be combined with --%s", what, name)
		}
	}
	return nil
}
