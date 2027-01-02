# Go library guide

**English** | [简体中文](library_zh.md)

The root module path is the public package: `github.com/GCS-ZHN/jms-cli` (package `jms`). It is a self-contained
facade over the internal implementation; callers never import `internal/...`. For the CLI, see [usage.md](usage.md);
for architecture, module boundaries and testing rules, see [../DEVELOP.md](../DEVELOP.md).

## Contract

- Library calls never read stdin, prompt, print results or progress, install signal handlers, or configure logging.
  Callbacks are injected for MFA and for transfer progress/status, and callers present results themselves.
- All network and transfer calls are context-first. The public entry points (`Login`, `OpenTerminal`, `RunDirect`,
  `RunRelay`) treat a nil context as `context.Background()`; `Session` and `Terminal` methods should be called with
  a non-nil context. Store operations mirror synchronous file/keyring calls and do not take a context.
- Diagnostics from the shared engine and backends go through the standard `log/slog` default logger (debug for
  routine retries, warnings/errors in exceptional cases), never stdout; the facade never changes slog's
  configuration, so install an `slog` handler to capture or silence them.
- Tunnel management, `--via tunnel`, `forward` and `stat` are **CLI-only**: no public Go library API exists for
  them, and the root package's exported surface is unchanged.
- Importing the package registers the built-in `ssh` and `ws` terminal backends in the process-wide backend registry
  used by `OpenTerminal`.
- Security: `ServerConfig`, `ServerUpdate` and `Token` carry passwords, OTP secrets, session cookies and one-use
  connection-token values as plain strings. Callers must not print or persist those structs. `Login` may persist
  Bearer and session-cookie values in the owner-only encrypted authentication cache; set
  `LoginOptions.DisableAuthCache` or use `AuthCacheDir` to control it. Error messages from the implementation are
  secret-free.

## Example: login, resolve, terminal, exec

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/GCS-ZHN/jms-cli"
)

func main() {
	ctx := context.Background()

	store, err := jms.OpenStore("") // "" selects the platform config path
	if err != nil {
		log.Fatal(err)
	}
	server, err := store.Resolve("prod") // Load() is metadata-only; Resolve reads credentials
	if err != nil {
		log.Fatal(err)
	}
	session, err := jms.Login(ctx, server, jms.LoginOptions{
		// Set MFA when the server demands MFA and no OTPSecret is configured:
		// MFA: func(ctx context.Context) (string, error) { return askUser(ctx) },
		// Set DisableAuthCache to skip persistent Web-authentication reuse, or
		// AuthCacheDir to use a specific cache directory.
	})
	if err != nil {
		log.Fatal(err)
	}
	asset, err := session.ResolveAsset(ctx, "web-01", "", "")
	if err != nil {
		log.Fatal(err)
	}
	term, err := jms.OpenTerminal(ctx, "auto", session, asset)
	if err != nil {
		log.Fatal(err)
	}
	defer term.Close()

	result, err := term.Execute(ctx, "uname -a", jms.ExecOptions{Timeout: 30 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(result.Stdout))
	if result.ExitCode != 0 {
		log.Fatalf("remote exit status %d: %s", result.ExitCode, result.Stderr)
	}
}
```

`OpenTerminal` accepts `auto`, `ssh`, or `ws` (`websocket` is an alias). `auto` tries SSH first and falls back to
WebSocket only during connection setup; once a command has been sent the backend never retries or replays it.
`Terminal.Execute` returns a non-zero `ExitCode` in the result with a nil error; captured output is returned
alongside a transport/cancellation error. `Terminal` values that also implement `InteractiveTerminal` can relay a
local interactive shell. Always `Close` terminals.

## Example: transfers

Transfers use the same parsed spec and options as the CLI:

```go
parsed, err := jms.ParseTransferSpec("./report.pdf", "web-01@prod:/tmp/report.pdf")
if err != nil {
	log.Fatal(err)
}
if parsed.Direct != nil {
	summary, err := jms.RunDirect(ctx, session, asset, *parsed.Direct, jms.TransferOptions{
		Workers: 4,
		Status:  func(line string) { log.Println(line) },
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d file(s), %d bytes\n", summary.Direction, summary.Files, summary.TotalBytes)
}
// Remote-to-remote: parsed.Relay + jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, *parsed.Relay, opts).
// Each endpoint is resolved and authenticated separately (Login + ResolveAsset).
```

`TransferOptions` zero values select engine defaults: 4 workers, `ChunkPolicyFull`, `ChunkSplitSeek`, a 256 MiB
chunk threshold, 16 MiB minimum chunk, MD5 verification with 3 retry rounds, no chroot translation, and the
production SSH/SFTP connector. `RunDirect` creates exactly one connection token and SSH connection for the remote
endpoint; `RunRelay` creates one per endpoint, even when both sides are the same server or asset. Cancellation and
deadlines close connections, join workers and return an error matching the context error.

## API surface

- **Config/credentials:** `OpenStore`, `OpenStoreWithKeyring`, `LoadConfig`, `Store` (`Path`, `Load`, `Resolve`,
  `Add`, `Update`, `Remove`, `SetDefault`, `Migrate`), `ServerConfig` (including `BaseURL`), `ServerUpdate`,
  `AppConfig`, `SaveReport`, `CredentialBackend` (`BackendAuto`, `BackendKeyring`, `BackendAES`),
  `KeyringService`, and the injectable `Keyring` interface.
- **Auth/assets:** `Login`, `LoginOptions` (`MFA`, `HTTPClient`, `RequestTimeout`, `DisableAuthCache`,
  `AuthCacheDir`), `MFAProvider`, `Session` (`BaseURL`, `SessionID`, `ListAssets`, `ResolveAsset`,
  `CreateConnectionToken`), `Asset`, `Token`.
- **Terminals:** `OpenTerminal` (`"auto"`, `"ssh"`, `"ws"`), `Terminal` (`Execute`, `Close`, `BackendName`),
  `InteractiveTerminal`, `ExecOptions`, `ExecResult`, `RegisterBackend`, `ListBackends`, `BackendCapabilities`,
  `OpenFunc`, `Capability` (`CapabilityExec`, `CapabilityInteractive`, `CapabilityDisplay`).
- **Transfers:** `ParseTransferSpec`, `ParsedSpec`, `TransferSpec`, `RelaySpec`, `TransferOptions`,
  `TransferSummary`, `ChunkPolicy` (`ChunkPolicyFull`, `ChunkPolicyFilesOnly`), `ChunkSplitPolicy`
  (`ChunkSplitSeek`, `ChunkSplitFiles`), `ParseChunkPolicy`, `ParseSplitPolicy`, `RunDirect`, `RunRelay`,
  `FileTask`, `ProgressFunc`, `StatusFunc`.
- **Errors:** sentinels matchable with `errors.Is`/`errors.As`: `ErrConfigNotFound`, `ErrServerNotFound`,
  `ErrSecretNotFound`, `ErrAuth`, `ErrMFARequired`, `ErrAPI`, `ErrAssetNotFound`, `ErrConnectionToken`,
  `ErrUnknownBackend`, `ErrNoBackends`, `ErrInvalidSpec`, `ErrInvalidOption`, `ErrUnsupported`, `ErrNotFound`,
  `ErrLocalIO`, `ErrSFTP`, `ErrSSH`, `ErrVerify`, `ErrRemoteCommand`. Typed error aliases are also exported:
  `AuthError`, `MFARequiredError`, `APIError`, `AssetNotFoundError`, `AssetError`, `ConnectionTokenError`,
  `LocalIOError`, `SFTPError`, `NotFoundError`, `RemoteCommandError`, `MergeError`, `VerificationError`.
- **Version:** `jms.Version` defaults to `dev`; release builds inject it with `-ldflags` (see
  [DEVELOP.md](../DEVELOP.md) for the exact form), and the CLI's `jms --version` reads the same value.

## Extension points

- **Keyring backend:** `OpenStoreWithKeyring` accepts a custom `Keyring` implementation (`Set`, `Get`, `Delete`);
  nil selects the OS keyring. `Get` must return `ErrSecretNotFound` when an account is absent; account names are
  opaque to callers (production uses `<id>:password` and `<id>:otp`). A custom keyring keeps tests away from the
  production keychain.
- **Store semantics:** `Load` is metadata-only and never touches the keyring; `Resolve` reads secrets only from the
  backend recorded for that server and never falls back to another backend. `Add` creates or replaces one server.
  `Update` modifies an existing alias in place: a missing config returns
  `ErrConfigNotFound`, a missing alias `ErrServerNotFound`; the alias, default-server selection and recorded backend
  stay unchanged, and any subset of host, username, password and OTP secret can be changed. Empty fields keep the
  current value (`ClearOTPSecret` removes the stored OTP secret and cannot be combined with a non-empty `OTPSecret`).
  Kept AES secrets are re-encrypted under the new host/username when those change; only credentials being kept are
  resolved; the merged host, username and password must be non-empty. `Update` does not contact JumpServer or
  validate credentials (only those required-field checks run); full authentication validation is the caller's
  responsibility, and the CLI validates before calling `Update`. `Update` stages new credentials under a fresh
  server id and deletes superseded keyring entries only after the file commit (cleanup failures are warnings); a
  failed keyring staging leaves the old config and credentials untouched. `Add`/`Update`/`Migrate` upgrade legacy v1
  files to v2. A `Store` performs no in-process or cross-process locking, so serialize concurrent mutations of the
  same file in the caller. `SaveReport` never contains secrets.
- **Terminal backends:** `RegisterBackend(name, open, capabilities...)` adds an application-specific backend
  alongside the built-in `ssh` and `ws` backends. Names must be non-empty and unique and `open` must be non-nil;
  `auto` only ever tries `ssh` and `ws`. Registered names are passed through to `OpenTerminal` verbatim; unknown
  explicit names fail with `ErrUnknownBackend`.

See the package documentation for full contracts: `go doc github.com/GCS-ZHN/jms-cli`. Related: [CLI usage and
reference](usage.md), [architecture](../DEVELOP.md).
