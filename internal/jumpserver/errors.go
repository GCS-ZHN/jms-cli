package jumpserver

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel errors for classification with errors.Is. Concrete error types
// below also carry rich fields for callers that need more detail.
var (
	// ErrAuth is matched by every authentication failure: a rejected login,
	// a rejected MFA challenge, a failed form login, or an API request
	// rejected with HTTP 401. MFARequiredError matches it as well, mirroring
	// the Python exception hierarchy (MFARequired subclasses AuthError).
	ErrAuth = errors.New("jumpserver: authentication failed")
	// ErrMFARequired is matched when the server demands MFA and no code can
	// be supplied from a configured TOTP secret or an MFAProvider.
	ErrMFARequired = errors.New("jumpserver: MFA required")
	// ErrAPI is matched by every *APIError: non-2xx responses other than 401,
	// non-JSON success responses, malformed paginated responses and transport
	// failures.
	ErrAPI = errors.New("jumpserver: API request failed")
	// ErrAssetNotFound is matched when asset resolution finds no authorized
	// asset for the requested name.
	ErrAssetNotFound = errors.New("jumpserver: asset not found")
	// ErrAssetPermission is matched when an already bound asset account or
	// protocol is no longer present in the asset's permitted choices.
	ErrAssetPermission = errors.New("jumpserver: asset account or protocol is no longer permitted")
	// ErrConnectionToken is matched by every connection-token creation
	// failure. The concrete *ConnectionTokenError wraps the underlying
	// *AuthError or *APIError when the failure came from the API.
	ErrConnectionToken = errors.New("jumpserver: connection token creation failed")
	// ErrSessionCookieRefresh reports that a session cannot renew itself after
	// a cookie rejection, for example a restored in-memory handoff session
	// that retains no password. Callers must not treat it as evidence that the
	// server rejected credentials.
	ErrSessionCookieRefresh = errors.New("jumpserver: session renewal unavailable")
)

// AuthError reports an authentication failure.
type AuthError struct {
	// Op identifies the failing step, e.g. "API login", "API login after
	// MFA", "MFA", "form login" or "API GET /api/v1/...".
	Op string
	// StatusCode is the HTTP status of the failing response, or 0 when no
	// response was received (transport failure or context cancellation).
	StatusCode int
	// Message is the complete, secret-free error text.
	Message string
	// Err is the wrapped cause, if any.
	Err error
}

// Error implements error.
func (e *AuthError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return ErrAuth.Error()
}

// Unwrap returns the wrapped cause so errors.Is/As can inspect it.
func (e *AuthError) Unwrap() error { return e.Err }

// Is reports whether target is ErrAuth.
func (e *AuthError) Is(target error) bool { return target == ErrAuth }

// MFARequiredError reports that the server demanded MFA but no verification
// code could be obtained. It is an authentication failure for classification
// purposes: it matches both ErrMFARequired and ErrAuth.
type MFARequiredError struct {
	// Message is the human-readable, secret-free explanation.
	Message string
}

// Error implements error.
func (e *MFARequiredError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return ErrMFARequired.Error()
}

// Is reports whether target is ErrMFARequired or ErrAuth.
func (e *MFARequiredError) Is(target error) bool {
	return target == ErrMFARequired || target == ErrAuth
}

// APIError reports a failed JumpServer REST API call outside the login flow.
// It covers non-2xx responses other than 401, invalid JSON on a 2xx response,
// unexpected response shapes and transport failures (StatusCode 0).
type APIError struct {
	// Method is the HTTP method of the failed call.
	Method string
	// Path is the API path (without query string) of the failed call.
	Path string
	// StatusCode is the HTTP status of the failed response; 0 when no
	// response was received.
	StatusCode int
	// AuthRejected reports an explicit authentication rejection that kept its
	// non-401 HTTP status, for example a 403 with a recognized token-expiry
	// authentication code. A 401 is reported as *AuthError instead.
	AuthRejected bool
	// Message is the complete, secret-free error text.
	Message string
	// Err is the wrapped cause, if any (e.g. the transport or JSON error).
	Err error
}

// IsAuthenticationRejection reports whether err represents an authentication
// rejection or a session that can no longer renew itself. It covers
// *AuthError, *MFARequiredError, API errors with status 401 or a recognized
// 403 authentication code, and ErrSessionCookieRefresh (a restored session
// with no refresh credentials). Callers such as the tunnel owner use it to
// decide whether renewing credentials may recover the request; it never
// classifies permission, transport or context errors as authentication
// rejections.
func IsAuthenticationRejection(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSessionCookieRefresh) {
		return true
	}
	var mfaErr *MFARequiredError
	if errors.As(err, &mfaErr) {
		return true
	}
	var authErr *AuthError
	if errors.As(err, &authErr) {
		// A zero status means the login flow failed before a server rejection
		// was observed (transport/context failure, encoding, or a local TOTP
		// configuration error). Those are not authentication rejections that
		// a fresh login can repair.
		return authErr.StatusCode != 0
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnauthorized ||
			(apiErr.StatusCode == http.StatusForbidden && apiErr.AuthRejected)
	}
	if errors.Is(err, ErrAuth) {
		return true
	}
	return false
}

// Error implements error.
func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return ErrAPI.Error()
}

// Unwrap returns the wrapped cause so errors.Is/As can inspect it (for
// example errors.Is(err, context.Canceled) or context.DeadlineExceeded).
func (e *APIError) Unwrap() error { return e.Err }

// Is reports whether target is ErrAPI.
func (e *APIError) Is(target error) bool { return target == ErrAPI }

// AssetNotFoundError reports that ResolveAsset found no authorized asset
// matching the requested name. Its message matches the Python reference:
// "No asset found matching '<name>'."
type AssetNotFoundError struct {
	// Name is the requested asset name.
	Name string
}

// Error implements error.
func (e *AssetNotFoundError) Error() string {
	return fmt.Sprintf("No asset found matching '%s'.", e.Name)
}

// Is reports whether target is ErrAssetNotFound.
func (e *AssetNotFoundError) Is(target error) bool { return target == ErrAssetNotFound }

// AssetError reports an asset lookup that failed for a reason other than an
// API/transport error, for example a malformed search result or detail.
type AssetError struct {
	// Name is the requested asset name.
	Name string
	// Message is the complete, secret-free error text.
	Message string
	// Err is the wrapped cause, if any.
	Err error
}

// Error implements error.
func (e *AssetError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("Asset %q could not be resolved.", e.Name)
}

// Unwrap returns the wrapped cause.
func (e *AssetError) Unwrap() error { return e.Err }

// ConnectionTokenError reports that a KoKo connection token could not be
// created. When the failure came from the API, Err wraps the underlying
// *AuthError or *APIError so errors.Is/As can still classify it. Messages
// never contain token values or other credentials.
type ConnectionTokenError struct {
	// Message is the complete, secret-free error text.
	Message string
	// Err is the wrapped cause, if any.
	Err error
}

// Error implements error.
func (e *ConnectionTokenError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return "Failed to create connection token: " + e.Err.Error()
	}
	return ErrConnectionToken.Error()
}

// Unwrap returns the wrapped cause.
func (e *ConnectionTokenError) Unwrap() error { return e.Err }

// Is reports whether target is ErrConnectionToken.
func (e *ConnectionTokenError) Is(target error) bool { return target == ErrConnectionToken }
