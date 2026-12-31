package runtime

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors returned by Manager, Client and Operation methods. Remote
// daemon and helper failures are classified into these sentinels while the
// non-secret remote message is preserved.
var (
	// ErrIncompatible reports that an existing owner or the connecting client
	// has a different build identity or wire protocol. No automatic takeover
	// happens.
	ErrIncompatible = errors.New("tunnel runtime: incompatible tunnel owner or client")
	// ErrNotFound reports that no live owner matches the lookup query.
	ErrNotFound = errors.New("tunnel runtime: no matching tunnel owner")
	// ErrAmbiguous reports that more than one live owner matches a lookup
	// query. Callers must narrow the query with an account or protocol.
	ErrAmbiguous = errors.New("tunnel runtime: multiple matching tunnel owners")
	// ErrUnavailable reports that an owner or operation cannot be reached,
	// for example because the endpoint is gone, the owner is shutting down or
	// the connection was lost before the operation finished.
	ErrUnavailable = errors.New("tunnel runtime: tunnel owner or operation unavailable")
	// ErrAuthExpired reports that the owner's restored session was rejected by
	// JumpServer and its bounded automatic renewal did not recover it. The
	// owner does not latch this condition: the next operation tries again, and
	// a CLI may hot-swap a fresh in-memory session through RenewSession. The
	// wire code "auth_expired" and this sentinel remain stable for
	// compatibility.
	ErrAuthExpired = errors.New("tunnel runtime: session authentication expired")
	// ErrIdentityChanged reports that the asset resolved by the daemon no
	// longer matches the identity bound when the owner was created.
	ErrIdentityChanged = errors.New("tunnel runtime: asset identity changed")
	// ErrAssetNotFound reports that the bound asset is no longer resolvable
	// through the daemon's session.
	ErrAssetNotFound = errors.New("tunnel runtime: asset no longer available")
	// ErrCancelled reports that an operation was cancelled by its caller, by
	// caller disconnect, or by owner shutdown.
	ErrCancelled = errors.New("tunnel runtime: operation cancelled")
	// ErrClosed reports use of an operation or stream after it was closed.
	ErrClosed = errors.New("tunnel runtime: operation closed")
	// ErrHelper reports failure of the asset-side helper, its startup
	// handshake or an operation it was running.
	ErrHelper = errors.New("tunnel runtime: asset helper failed")
	// ErrProtocol reports a local client/daemon framing or protocol
	// violation, or an unexpected message from the helper.
	ErrProtocol = errors.New("tunnel runtime: tunnel protocol error")
	// ErrStartup reports that the daemon could not start. The concrete cause
	// is wrapped.
	ErrStartup = errors.New("tunnel runtime: daemon startup failed")
	// ErrUnsupported reports an operation or capability the helper or
	// protocol does not support.
	ErrUnsupported = errors.New("tunnel runtime: operation not supported")
	// ErrOwnerExists reports that another live daemon already holds the
	// per-target lock.
	ErrOwnerExists = errors.New("tunnel runtime: tunnel owner already exists")
	// ErrInternal reports an unexpected internal failure in the daemon.
	ErrInternal = errors.New("tunnel runtime: internal error")
	// ErrForward reports invalid, conflicting or unbindable local port
	// forwarding configuration.
	ErrForward = errors.New("tunnel runtime: port forwarding failed")
)

// Wire error codes carried in frameError. They are part of the local
// protocol and must stay stable.
const (
	codeIncompatible    = "incompatible"
	codeTargetMismatch  = "target_mismatch"
	codeProtocol        = "protocol"
	codeUnsupported     = "unsupported"
	codeAuthExpired     = "auth_expired"
	codeIdentityChanged = "identity_changed"
	codeAssetNotFound   = "asset_not_found"
	codeCancelled       = "cancelled"
	codeHelper          = "helper"
	codeShutdown        = "owner_shutdown"
	codeUnavailable     = "unavailable"
	codeStartup         = "startup"
	codeOwnerExists     = "owner_exists"
	codeClosed          = "closed"
	codeInternal        = "internal"
	codeForward         = "forward"
)

// sentinelForCode maps a wire error code to its exported sentinel.
func sentinelForCode(code string) error {
	switch code {
	case codeIncompatible, codeTargetMismatch:
		return ErrIncompatible
	case codeProtocol:
		return ErrProtocol
	case codeUnsupported:
		return ErrUnsupported
	case codeAuthExpired:
		return ErrAuthExpired
	case codeIdentityChanged:
		return ErrIdentityChanged
	case codeAssetNotFound:
		return ErrAssetNotFound
	case codeCancelled:
		return ErrCancelled
	case codeHelper:
		return ErrHelper
	case codeShutdown, codeUnavailable:
		return ErrUnavailable
	case codeStartup:
		return ErrStartup
	case codeOwnerExists:
		return ErrOwnerExists
	case codeClosed:
		return ErrClosed
	case codeInternal:
		return ErrInternal
	case codeForward:
		return ErrForward
	default:
		return nil
	}
}

// codeForError picks the wire/readiness code for an error. The returned
// message is the error text truncated to a bounded size; callers must only
// pass secret-free errors.
func codeForError(err error) (code string, message string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, ErrIncompatible):
		code = codeIncompatible
	case errors.Is(err, ErrAuthExpired):
		code = codeAuthExpired
	case errors.Is(err, ErrIdentityChanged):
		code = codeIdentityChanged
	case errors.Is(err, ErrAssetNotFound):
		code = codeAssetNotFound
	case errors.Is(err, ErrCancelled):
		code = codeCancelled
	case errors.Is(err, ErrHelper):
		code = codeHelper
	case errors.Is(err, ErrUnsupported):
		code = codeUnsupported
	case errors.Is(err, ErrStartup):
		code = codeStartup
	case errors.Is(err, ErrOwnerExists):
		code = codeOwnerExists
	case errors.Is(err, ErrClosed):
		code = codeClosed
	case errors.Is(err, ErrProtocol):
		code = codeProtocol
	case errors.Is(err, ErrUnavailable):
		code = codeUnavailable
	case errors.Is(err, ErrForward):
		code = codeForward
	default:
		code = codeInternal
	}
	return code, truncateError(err.Error())
}

// errForCode builds a classified error from a remote code and message.
func errForCode(code, message string) error {
	sentinel := sentinelForCode(code)
	if sentinel == nil {
		return fmt.Errorf("%w: remote error %q: %s", ErrProtocol, code, truncateError(message))
	}
	if message == "" {
		return sentinel
	}
	return fmt.Errorf("%w: %s", sentinel, truncateError(message))
}

// maxErrorMessage bounds error text placed in frames and readiness lines.
const maxErrorMessage = 4096

// truncateError bounds a diagnostic string and strips trailing whitespace.
func truncateError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxErrorMessage {
		return s
	}
	// Avoid splitting a UTF-8 rune.
	cut := maxErrorMessage
	for cut > 0 && s[cut]&0xc0 == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}

// errFrameTooLarge reports an inbound or outbound frame exceeding the
// protocol limit. It wraps ErrProtocol.
var errFrameTooLarge = fmt.Errorf("%w: frame exceeds maximum size", ErrProtocol)

// errFrameTooSmall reports a zero-length frame header. It wraps ErrProtocol.
var errFrameTooSmall = fmt.Errorf("%w: empty frame", ErrProtocol)
