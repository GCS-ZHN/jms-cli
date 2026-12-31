package cli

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
