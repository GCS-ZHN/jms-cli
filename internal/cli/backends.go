package cli

// The transport backends register themselves with the process-wide transport
// registry from their package init functions. This file imports them for their
// side effects only, so every binary that links the CLI package can open the
// "ssh" and "ws" backends (and "auto", which the registry resolves to them).
//
// Deps.OpenBackend defaults to transport.OpenBackend, which reads that
// registry; tests inject their own OpenBackend and never require these
// packages. Keeping the registration here (rather than in cmd/jms) means
// `jms` and any other consumer of internal/cli get the same backend set.
import (
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ws"
)
