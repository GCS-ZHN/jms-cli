// Package jms is the public Go library for jms-cli, an SSH-style client for
// JumpServer v4 bastion hosts.
//
// The package is a self-contained facade over the internal implementation:
// callers import only github.com/GCS-ZHN/jms-cli (package jms) and never an
// internal package. It exposes the same building blocks as the jms command
// line tool without CLI-style side effects: library calls never read stdin,
// prompt, print results or progress to stdout or stderr, install signal
// handlers or configure logging. Callers supply their own callbacks and present
// results themselves. The underlying engine and backends emit diagnostics
// through the standard log/slog default logger (debug for routine retries,
// warnings/errors in exceptional cases such as a failed inline spot check or a
// WebSocket prompt timeout); the facade never changes slog's configuration, so
// applications can install their own handler to capture or silence them. The
// MCP server and the CLI remain independent adapters and are not part of this
// package.
//
// # Capabilities
//
//   - Configuration and credentials: OpenStore and LoadConfig, the Store
//     methods Load, Resolve, Add, Remove, SetDefault and Migrate, the
//     ServerConfig and AppConfig types, and the CredentialBackend modes
//     (system keyring, AES-encrypted file, or keyring-with-AES-fallback).
//     Load is lazy and never touches the keyring; Resolve retrieves secrets
//     only from the backend recorded for the server.
//   - Authentication and assets: Login performs JumpServer's dual
//     authentication (REST Bearer token plus jms_sessionid cookie, including
//     MFA/TOTP) and returns a Session. A Session lists and resolves authorized
//     assets and creates one-use KoKo connection tokens.
//   - Terminals: OpenTerminal opens a non-interactive or interactive terminal
//     for a resolved asset through the production backend registry. Importing
//     this package registers the "ssh" and "ws" backends; "auto" tries SSH
//     first and falls back to WebSocket only during connection setup.
//     RegisterBackend lets an application plug in additional backends.
//   - Transfers: ParseTransferSpec parses sftp-style arguments into a direct
//     (local <-> remote) or relay (remote -> remote) spec; RunDirect and
//     RunRelay execute them through the production transfer engine with
//     parallel workers, chunking, md5 verification and chunk-level retry.
//
// # Contexts and errors
//
// All network and transfer operations are context-first. The public entry
// points (Login, OpenTerminal, RunDirect and RunRelay) treat a nil context as
// context.Background(); Session and Terminal methods should be called with a
// non-nil context. Failures are classified with errors.Is and errors.As
// against the sentinel errors and typed errors re-exported by this package
// (ErrAuth, ErrAPI, ErrAssetNotFound, ErrConfigNotFound, ErrNotFound, ErrSSH,
// and others). Store operations mirror the CLI's synchronous file/keyring
// calls and do not take a context.
//
// # Typical use
//
//	store, err := jms.OpenStore("")
//	if err != nil {
//		return err
//	}
//	server, err := store.Resolve("prod") // or store.Load() then the default alias
//	if err != nil {
//		return err
//	}
//	session, err := jms.Login(ctx, server, jms.LoginOptions{
//		MFA: func(ctx context.Context) (string, error) { return askUser(ctx) },
//	})
//	if err != nil {
//		return err
//	}
//	asset, err := session.ResolveAsset(ctx, "web-01", "", "")
//	if err != nil {
//		return err
//	}
//	parser, err := jms.ParseTransferSpec("local.txt", "web-01:/tmp/local.txt")
//	if err != nil {
//		return err
//	}
//	summary, err := jms.RunDirect(ctx, session, asset, *parser.Direct, jms.TransferOptions{
//		Status: func(message string) { log.Println(message) },
//	})
//
// # Security notes
//
// Passwords, OTP secrets, Bearer tokens, cookies and connection-token values
// are credentials. This package does not log them, but ServerConfig and Token
// carry them as plain strings for the caller to pass onward, so callers must
// avoid printing or persisting those structs. Login may persist Bearer and
// session-cookie values in an owner-only, encrypted authentication cache for
// reuse across calls and processes; use LoginOptions.DisableAuthCache to
// prevent this. Error messages produced by the implementation are secret-free.
package jms

import "context"

// Version is the jms version reported by this build. Source builds default to
// "dev". Release builds inject the version at link time, for example:
//
//	go build -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=1.2.3"
//
// The same variable is intended to back any CLI or library version reporting;
// wiring release builds and CLI version output is release work outside this
// package.
var Version = "dev"

// nonNilContext returns ctx, or context.Background() when ctx is nil. Public
// entry points normalize nil contexts so a forgotten context cannot panic in
// the lower layers.
func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
