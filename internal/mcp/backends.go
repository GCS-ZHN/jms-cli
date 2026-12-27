package mcp

// The transport backends register themselves with the process-wide transport
// registry from their init functions. Importing them for their side effects
// makes mcp.Run, mcp.Serve and NewServer with production dependencies able to
// open the "ssh" and "ws" backends (and "auto") even when this package is
// linked without internal/cli. Tests inject OpenBackend and never need these.
import (
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
	_ "github.com/GCS-ZHN/jms-cli/internal/transport/ws"
)
