package jms

import (
	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// Configuration and credential errors.
var (
	// ErrConfigNotFound is matched when no configuration file exists at the
	// store's path.
	ErrConfigNotFound = config.ErrConfigNotFound
	// ErrServerNotFound is matched when the requested server alias is not
	// configured.
	ErrServerNotFound = config.ErrServerNotFound
	// ErrSecretNotFound is the credential-backend sentinel for a missing
	// account. Custom Keyring implementations must return it from Get when the
	// account does not exist; the built-in keyring maps the platform's
	// not-found error to it, and Store.Migrate and Store.Update use it to
	// distinguish an absent OTP entry. Note that Store.Resolve reports a
	// missing recorded password as a descriptive error that does not wrap
	// ErrSecretNotFound.
	ErrSecretNotFound = config.ErrSecretNotFound
)

// Authentication, asset and connection-token errors.
var (
	// ErrAuth is matched by every authentication failure: a rejected login, a
	// rejected MFA challenge, a failed form login, or an API request rejected
	// with HTTP 401. MFARequiredError matches it as well.
	ErrAuth = jumpserver.ErrAuth
	// ErrMFARequired is matched when the server demands MFA and no code can be
	// supplied from a configured TOTP secret or an MFAProvider.
	ErrMFARequired = jumpserver.ErrMFARequired
	// ErrAPI is matched by every *APIError: non-2xx responses other than 401,
	// non-JSON success responses, malformed paginated responses and transport
	// failures.
	ErrAPI = jumpserver.ErrAPI
	// ErrAssetNotFound is matched when asset resolution finds no authorized
	// asset for the requested name.
	ErrAssetNotFound = jumpserver.ErrAssetNotFound
	// ErrConnectionToken is matched by every connection-token creation failure.
	ErrConnectionToken = jumpserver.ErrConnectionToken
)

// Authentication and asset error types. They are aliases of the implementation
// types so errors.As works across the facade without importing internal
// packages.
type (
	// AuthError reports an authentication failure and matches ErrAuth through
	// errors.Is. Its fields carry the failing step, HTTP status (0 when no
	// response was received), a secret-free message and the wrapped cause.
	AuthError = jumpserver.AuthError
	// MFARequiredError reports that the server demanded MFA but no verification
	// code could be obtained. It matches both ErrMFARequired and ErrAuth.
	MFARequiredError = jumpserver.MFARequiredError
	// APIError reports a failed JumpServer REST API call outside the login
	// flow: a non-2xx response other than 401, invalid JSON on a 2xx response,
	// an unexpected response shape, or a transport failure (StatusCode 0).
	APIError = jumpserver.APIError
	// AssetNotFoundError reports that ResolveAsset found no authorized asset
	// matching the requested name. It matches ErrAssetNotFound.
	AssetNotFoundError = jumpserver.AssetNotFoundError
	// AssetError reports an asset lookup that failed for a reason other than
	// an API or transport error, for example a malformed search result.
	AssetError = jumpserver.AssetError
	// ConnectionTokenError reports that a KoKo connection token could not be
	// created. It matches ErrConnectionToken and unwraps to the underlying
	// *AuthError or *APIError when the API call itself failed.
	ConnectionTokenError = jumpserver.ConnectionTokenError
)

// Terminal backend registry errors.
var (
	// ErrUnknownBackend is matched when OpenTerminal is asked for an explicit
	// backend name that is not registered.
	ErrUnknownBackend = transport.ErrUnknownBackend
	// ErrNoBackends is matched when OpenTerminal is asked for "auto" and no
	// backend is registered at all.
	ErrNoBackends = transport.ErrNoBackends
)

// Transfer errors. Every error returned by ParseTransferSpec, RunDirect and
// RunRelay wraps at least one of these sentinels (or a context error); one
// error may wrap several, for example a failed remote md5sum wraps both
// ErrRemoteCommand and ErrVerify.
var (
	// ErrInvalidSpec reports a transfer spec that cannot be parsed or is empty
	// where a path is required.
	ErrInvalidSpec = transfer.ErrInvalidSpec
	// ErrInvalidOption reports an invalid or unsupported transfer option, such
	// as a negative worker count or a directory source without Recursive.
	ErrInvalidOption = transfer.ErrInvalidOption
	// ErrUnsupported reports a valid operation this implementation does not
	// support.
	ErrUnsupported = transfer.ErrUnsupported
	// ErrNotFound reports a missing local or remote source or destination path.
	ErrNotFound = transfer.ErrNotFound
	// ErrLocalIO reports a local filesystem failure.
	ErrLocalIO = transfer.ErrLocalIO
	// ErrSFTP reports an SFTP channel, protocol or filesystem failure.
	ErrSFTP = transfer.ErrSFTP
	// ErrSSH reports failure to establish the SSH connection to a remote
	// endpoint.
	ErrSSH = transfer.ErrSSH
	// ErrRemoteCommand reports failure to execute a remote command (md5sum, dd,
	// cat, stat, rm) or a non-zero exit with unusable output.
	ErrRemoteCommand = transfer.ErrRemoteCommand
	// ErrVerify reports a post-transfer verification or merge failure.
	ErrVerify = transfer.ErrVerify
)

// Transfer error types. They are aliases of the implementation types so
// errors.As works across the facade without importing internal packages.
type (
	// LocalIOError describes one failed local filesystem operation. It matches
	// ErrLocalIO, and ErrNotFound when the cause is os.ErrNotExist.
	LocalIOError = transfer.LocalIOError
	// SFTPError describes one failed SFTP operation. It matches ErrSFTP, and
	// ErrNotFound when the cause is os.ErrNotExist.
	SFTPError = transfer.SFTPError
	// NotFoundError reports a missing local or remote path. Remote misses also
	// match ErrSFTP; local misses also match ErrLocalIO.
	NotFoundError = transfer.NotFoundError
	// RemoteCommandError describes a failed remote command execution, including
	// bounded snapshots of its output. It matches ErrRemoteCommand.
	RemoteCommandError = transfer.RemoteCommandError
	// MergeError describes a failed part-file merge. It matches both
	// ErrRemoteCommand and ErrVerify.
	MergeError = transfer.MergeError
	// VerificationError describes a post-transfer verification failure: an
	// md5 mismatch that could not be attributed to a chunk, retries that were
	// exhausted, or a hasher failure. It matches ErrVerify.
	VerificationError = transfer.VerificationError
)
