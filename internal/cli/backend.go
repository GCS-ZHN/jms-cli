package cli

import "strings"

// Backend names understood by the --backend flag and the transport registry.
const (
	// backendAuto is the default: the registry tries SSH, then WebSocket, and
	// falls back only when terminal setup fails.
	backendAuto = "auto"
	// backendSSH selects the KoKo SSH backend.
	backendSSH = "ssh"
	// backendWS selects the KoKo WebSocket terminal backend.
	backendWS = "ws"
)

// parseBackend normalizes the --backend flag value. The returned name is
// passed verbatim to the transport registry; "auto" fallback is entirely the
// registry's job, so the CLI never runs its own fallback loop. "websocket" is
// kept as a compatibility alias for "ws". Any other value is a usage error.
func parseBackend(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case backendAuto:
		return backendAuto, nil
	case backendSSH:
		return backendSSH, nil
	case backendWS, "websocket":
		return backendWS, nil
	default:
		return "", usagef("invalid backend %q: must be auto, ssh, ws, or websocket", value)
	}
}
