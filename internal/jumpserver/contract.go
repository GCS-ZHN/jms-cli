// Package jumpserver implements JumpServer's REST authentication, asset
// resolution and connection-token APIs.
package jumpserver

import (
	"context"
	"net/http"
	"time"
)

// Asset is a resolved JumpServer asset and its selected connection parameters.
type Asset struct {
	ID       string
	Name     string
	Address  string
	Platform string
	Type     string
	OrgID    string
	Account  string
	Protocol string
}

// Token is a one-use KoKo connection token.
type Token struct {
	ID    string
	Value string
}

// Session is an authenticated JumpServer session. Its methods are safe for
// concurrent use. All operations honor ctx.
type Session interface {
	// BaseURL returns the normalized server URL.
	BaseURL() string
	// SessionID returns the jms_sessionid cookie value required by KoKo.
	SessionID() string
	// ListAssets returns at most limit authorized assets. When keyword is
	// non-empty it searches all pages and limit is ignored.
	ListAssets(ctx context.Context, keyword string, limit int) ([]Asset, error)
	// ResolveAsset searches for an asset, prefers an exact name match, fetches
	// its detail and selects account/protocol unless overridden.
	ResolveAsset(ctx context.Context, name, account, protocol string) (Asset, error)
	// CreateConnectionToken creates a token for the selected asset/account.
	CreateConnectionToken(ctx context.Context, asset Asset, protocol, connectMethod string) (Token, error)
}

// MFAProvider supplies a one-time code when the server requests MFA and no
// TOTP secret is configured. It must never read stdin unless the caller wired
// an interactive implementation.
type MFAProvider func(ctx context.Context) (string, error)

// LoginOptions controls authentication behavior.
type LoginOptions struct {
	MFA            MFAProvider
	HTTPClient     *http.Client
	RequestTimeout time.Duration
	// DisableAuthCache bypasses persistent Web authentication state for this
	// login. The cache is also not used when HTTPClient has a caller-owned
	// cookie jar.
	DisableAuthCache bool
	// AuthCacheDir overrides the per-user authentication cache directory.
	AuthCacheDir string
	// AuthObserver is called when Login will actually authenticate and when a
	// later rejection triggers reauthentication. It is not called for a pure
	// cache hit. It may be called concurrently and must not call back into the
	// session.
	AuthObserver AuthObserver
}

// AuthEventKind classifies authentication work reported to an AuthObserver.
type AuthEventKind string

const (
	// AuthEventLogin means Login needs to perform one or both authentication
	// steps.
	AuthEventLogin AuthEventKind = "login"
	// AuthEventRefresh means a later rejected credential triggered new
	// authentication.
	AuthEventRefresh AuthEventKind = "refresh"
)

// AuthEvent describes one authentication outcome. APILogin and WebLogin report
// whether those steps actually ran; they are not cache-source flags.
type AuthEvent struct {
	Kind     AuthEventKind
	APILogin bool
	WebLogin bool
	// Reason identifies a refresh trigger: "api" or "websocket_cookie".
	Reason string
}

// AuthObserver receives authentication outcomes. Implementations must be safe
// for concurrent use and must not call back into the session.
type AuthObserver func(AuthEvent)

// SessionRefresher is implemented by sessions that can renew authentication
// after a WebSocket handshake rejected its session cookie. Renewal may need a
// new API Bearer and MFA before the Django form login can establish a usable
// Web session, so it is a full reauthentication rather than a cookie-only
// operation. rejected is the jms_sessionid value the server just refused.
// This is an optional capability; public Session interfaces need not provide
// it.
type SessionRefresher interface {
	RefreshSession(ctx context.Context, rejectedCookie string) error
}
