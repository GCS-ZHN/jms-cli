// Package mcp adapts jms-cli's configuration, asset, terminal and transfer
// capabilities to a local Model Context Protocol (MCP) server.
//
// The server exposes exactly the seven tools of the Python reference
// implementation: jms_config_list, jms_ls, jms_resolve_asset, jms_exec,
// jms_sftp_upload, jms_sftp_download and jms_sftp_relay. Tools are stateless:
// every call reloads the configuration, authenticates a fresh session and
// resolves its target asset. No session, token or configuration state is
// shared between calls, and there is no global state in this package.
//
// Only MCP protocol messages are written to stdout. SDK and package logs go
// through log/slog to stderr, because the stdio transport uses stdout for the
// protocol.
//
// CLI wiring is deliberately outside this package. A command should resolve
// its --config flag (and JMS_CONFIG, if supported there) and then call Run for
// plain stdio serving, Serve to supply a version, dependencies or logger, or
// ServeIO to serve over streams supplied by the caller. Package tests use the
// SDK's in-memory transports and injected dependencies, so they never touch a
// real JumpServer, config file or keyring.
package mcp
