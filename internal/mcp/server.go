package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// serverName is the MCP Implementation.Name reported to clients.
	serverName = "jms"
	// defaultVersion is reported when Options.Version is empty.
	defaultVersion = "dev"
)

// NewServer builds the MCP server exposing the seven jms tools.
//
// Every tool call opens its own config store, authenticates a fresh session
// and resolves its target asset; the server keeps no session, token or
// credential state between calls. The zero Options value is usable: it selects
// the platform default config path, version "dev", production dependencies
// and stderr logging.
//
// The returned server writes nothing to stdout until it is given a transport.
// Use Run or Serve for the standard stdio server, or connect it to an
// in-memory transport in tests.
func NewServer(opts Options) *sdk.Server {
	version := opts.Version
	if version == "" {
		version = defaultVersion
	}
	logger := opts.Logger
	if logger == nil {
		logger = newStderrLogger()
	}
	tools := &toolset{
		defaultConfigPath: opts.ConfigPath,
		deps:              opts.Deps.withDefaults(),
	}
	server := sdk.NewServer(
		&sdk.Implementation{Name: serverName, Version: version},
		&sdk.ServerOptions{
			Logger: logger,
			// Only tools are exposed. A non-nil empty capability set disables
			// the SDK's implicit logging capability; the SDK adds the tools
			// capability because tools are registered below.
			Capabilities: &sdk.ServerCapabilities{},
		},
	)
	registerTools(server, tools)
	return server
}

// Run builds a server with production dependencies and serves MCP over stdio
// until ctx is cancelled or the client disconnects. If ctx is nil,
// context.Background is used. The CLI resolves --config / JMS_CONFIG and
// passes the resulting path as configPath; an empty path selects the platform
// default through config.Open.
func Run(ctx context.Context, configPath string) error {
	return Serve(ctx, Options{ConfigPath: configPath})
}

// Serve builds a server from opts and serves it over stdio until ctx is
// cancelled or the client disconnects. If ctx is nil, context.Background is
// used. The stdio transport reads requests from os.Stdin and writes MCP
// protocol messages to os.Stdout. Logs go to opts.Logger, or to os.Stderr
// when it is nil; nothing else is written to stdout.
func Serve(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return NewServer(opts).Run(ctx, &sdk.StdioTransport{})
}

// ServeIO serves MCP over the given request reader and response writer until
// ctx is cancelled or the client disconnects. It is the stream-injectable form
// of Serve for callers whose stdin/stdout are supplied by a CLI Deps struct or
// a test harness. ServeIO does not close reader or writer, and it never writes
// to os.Stdout unless writer is os.Stdout. SDK logs still use opts.Logger, or
// os.Stderr when it is nil.
func ServeIO(ctx context.Context, opts Options, reader io.Reader, writer io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if reader == nil || writer == nil {
		return errors.New("mcp: ServeIO requires a non-nil reader and writer")
	}
	transport := &sdk.IOTransport{
		Reader: io.NopCloser(reader),
		Writer: nopWriteCloser{Writer: writer},
	}
	return NewServer(opts).Run(ctx, transport)
}

// nopWriteCloser adapts an io.Writer to the io.WriteCloser IOTransport wants
// without taking ownership of closing the underlying stream.
type nopWriteCloser struct {
	io.Writer
}

// Close implements io.Closer without closing the wrapped writer.
func (nopWriteCloser) Close() error { return nil }

// newStderrLogger returns the default SDK logger. It writes only to stderr so
// stdio protocol traffic on stdout can never be corrupted by log output.
func newStderrLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// registerTools attaches the seven tools in the Python reference order. The
// SDK stores tools in a set and lists them sorted by name.
func registerTools(server *sdk.Server, tools *toolset) {
	sdk.AddTool[configListInput, any](server, &sdk.Tool{
		Name:        "jms_config_list",
		Description: "List configured JumpServer servers, marking the default with '*'.",
		InputSchema: json.RawMessage(schemaConfigList),
	}, tools.configList)

	sdk.AddTool[lsInput, any](server, &sdk.Tool{
		Name:        "jms_ls",
		Description: "List or search authorized assets on a JumpServer.",
		InputSchema: json.RawMessage(schemaLS),
	}, tools.ls)

	sdk.AddTool[resolveAssetInput, any](server, &sdk.Tool{
		Name:        "jms_resolve_asset",
		Description: "Resolve an asset to its connection info (address, account, protocol).",
		InputSchema: json.RawMessage(schemaResolveAsset),
	}, tools.resolveAsset)

	sdk.AddTool[execInput, any](server, &sdk.Tool{
		Name:        "jms_exec",
		Description: "Execute a command on an asset and return its output.",
		InputSchema: json.RawMessage(schemaExec),
	}, tools.exec)

	sdk.AddTool[sftpUploadInput, any](server, &sdk.Tool{
		Name:        "jms_sftp_upload",
		Description: "Upload a local file to an asset via SFTP.",
		InputSchema: json.RawMessage(schemaSFTPUpload),
	}, tools.sftpUpload)

	sdk.AddTool[sftpDownloadInput, any](server, &sdk.Tool{
		Name:        "jms_sftp_download",
		Description: "Download a file from an asset to the local machine via SFTP.",
		InputSchema: json.RawMessage(schemaSFTPDownload),
	}, tools.sftpDownload)

	sdk.AddTool[sftpRelayInput, any](server, &sdk.Tool{
		Name:        "jms_sftp_relay",
		Description: "Relay a file between two assets (streamed, no local disk).",
		InputSchema: json.RawMessage(schemaSFTPRelay),
	}, tools.sftpRelay)
}
