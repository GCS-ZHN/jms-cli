// Authentication, asset discovery and connection tokens.
//
// Login performs the dual authentication a JumpServer v4 instance requires:
// a REST API login for the Bearer token (with MFA/TOTP when demanded) and a
// Django form login for the jms_sessionid cookie that KoKo needs. The returned
// Session exposes asset listing, asset resolution and one-use connection-token
// creation.
//
// Login never reads stdin. When the server demands MFA and the server config
// has no OTPSecret, callers supply a LoginOptions.MFA callback; without one the
// login fails with an error matching ErrMFARequired instead of prompting.

package jms

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// Asset is a resolved JumpServer asset and its selected connection parameters.
//
// ListAssets returns assets without Account or Protocol (they are only known
// after fetching the asset detail). ResolveAsset fills both from the asset's
// permitted accounts and protocols. CreateConnectionToken requires Account to
// be an account alias such as "@USER", never a display name.
type Asset struct {
	// ID is the JumpServer asset id.
	ID string
	// Name is the asset name.
	Name string
	// Address is the asset's network address.
	Address string
	// Platform is the asset platform name, for example "Linux".
	Platform string
	// Type is the asset type, for example "Linux".
	Type string
	// OrgID is the organization id that owns the asset.
	OrgID string
	// Account is the selected account alias used for connection tokens.
	Account string
	// Protocol is the selected connection protocol, usually "ssh".
	Protocol string
}

func assetToInternal(a Asset) jumpserver.Asset {
	return jumpserver.Asset{
		ID:       a.ID,
		Name:     a.Name,
		Address:  a.Address,
		Platform: a.Platform,
		Type:     a.Type,
		OrgID:    a.OrgID,
		Account:  a.Account,
		Protocol: a.Protocol,
	}
}

func assetFromInternal(a jumpserver.Asset) Asset {
	return Asset{
		ID:       a.ID,
		Name:     a.Name,
		Address:  a.Address,
		Platform: a.Platform,
		Type:     a.Type,
		OrgID:    a.OrgID,
		Account:  a.Account,
		Protocol: a.Protocol,
	}
}

func assetsFromInternal(in []jumpserver.Asset) []Asset {
	if in == nil {
		return nil
	}
	out := make([]Asset, len(in))
	for i, a := range in {
		out[i] = assetFromInternal(a)
	}
	return out
}

// Token is a one-use KoKo connection token. Value is a credential: do not log
// it or persist it. The token is consumed by the first connection that uses
// it.
type Token struct {
	// ID is the token id used as the KoKo SSH username ("JMS-<id>") or in the
	// WebSocket URL.
	ID string
	// Value is the token secret used as the SSH password or WebSocket token.
	Value string
}

// Session is an authenticated JumpServer session returned by Login. Its
// methods are safe for concurrent use and honor ctx.
type Session interface {
	// BaseURL returns the normalized JumpServer URL.
	BaseURL() string
	// SessionID returns the jms_sessionid cookie value required by KoKo.
	SessionID() string
	// ListAssets returns at most limit authorized assets. When keyword is
	// non-empty it searches all pages and limit is ignored. Account and
	// Protocol are empty on list results.
	ListAssets(ctx context.Context, keyword string, limit int) ([]Asset, error)
	// ResolveAsset searches for an asset, prefers an exact name match, fetches
	// its detail and selects the account and protocol unless overridden by the
	// non-empty account or protocol arguments. No match returns an error
	// matching ErrAssetNotFound.
	ResolveAsset(ctx context.Context, name, account, protocol string) (Asset, error)
	// CreateConnectionToken creates a one-use KoKo token for the selected
	// asset/account. Empty protocol and connectMethod default to "ssh" and
	// "web_cli"; SFTP callers pass protocol "ssh" and connectMethod
	// "web_sftp". Every failure matches ErrConnectionToken.
	CreateConnectionToken(ctx context.Context, asset Asset, protocol, connectMethod string) (Token, error)
}

// MFAProvider supplies a one-time verification code when the server requests
// MFA and no TOTP secret is configured for the server. It must honor ctx and
// must not read stdin; an interactive caller can wire its own prompt here. An
// error returned by the provider is returned from Login wrapped with %w (it
// does not match ErrAuth).
type MFAProvider func(ctx context.Context) (string, error)

// LoginOptions controls authentication behavior.
type LoginOptions struct {
	// MFA supplies a verification code when the server demands MFA and the
	// server config has no OTPSecret. With a configured OTPSecret, the code is
	// computed automatically and MFA is not called. When MFA is demanded, no
	// OTPSecret is configured and MFA is nil, Login fails with ErrMFARequired.
	MFA MFAProvider
	// HTTPClient is an optional HTTP client for the login and API calls. It is
	// copied, never mutated: a missing Jar or Transport is filled in on the
	// copy. Nil uses a fresh client with retries for transport failures and
	// HTTP 502/503/504.
	HTTPClient *http.Client
	// RequestTimeout bounds each individual HTTP attempt. Zero uses the
	// default of 15 seconds.
	RequestTimeout time.Duration
	// DisableAuthCache bypasses persistent Web authentication state for this
	// login. By default state is reused across processes in the per-user cache
	// directory. A caller-supplied cookie jar also disables persistence.
	DisableAuthCache bool
	// AuthCacheDir overrides the per-user authentication cache directory.
	AuthCacheDir string
}

// Login authenticates to a JumpServer instance and returns an authenticated
// Session.
//
// It performs the full dual authentication protocol:
//
//  1. POST /api/v1/authentication/auth/ for the REST Bearer token. When the
//     server answers with code or error == "mfa_required", an OTP is computed
//     from server.OTPSecret with RFC 6238 TOTP, or requested from opts.MFA when
//     no secret is configured. The code is submitted to
//     POST /api/v1/authentication/mfa/challenge/, and the API login is retried
//     once.
//  2. GET then POST /core/auth/login/ with the username, password and CSRF
//     form token to obtain the jms_sessionid cookie KoKo requires. A missing
//     session cookie fails the login even if the API login succeeded.
//
// Unless DisableAuthCache is set or a caller-owned cookie jar is supplied,
// Login first restores encrypted Bearer/session state from the per-user cache
// and only performs the missing or expired authentication steps. Later API
// requests and WebSocket handshakes can refresh a state that the server
// explicitly rejects, once, without changing the retry rules for transport or
// business errors. The cache is available to CLI, MCP and library callers
// alike; a fresh login can be forced by clearing it.
//
// Errors are secret-free: the password, OTP secret, OTP code, Bearer token,
// cookies and connection-token values are redacted from server-supplied text.
//
// Error classification:
//   - *MFARequiredError (matches ErrMFARequired and ErrAuth) when MFA is
//     demanded but no OTP secret is configured, opts.MFA is nil, or opts.MFA
//     returns an empty code.
//   - *AuthError (matches ErrAuth) for any other login failure, including
//     rejected credentials, a rejected MFA challenge, a missing form-login
//     cookie and HTTP 401.
//   - An error returned by opts.MFA itself is returned wrapped with %w and
//     does not match ErrAuth.
//
// A nil ctx is treated as context.Background(). Login never reads stdin and
// never prints anything. server may come from Store.Resolve; only Name, Host,
// Username, Password and OTPSecret are used.
func Login(ctx context.Context, server ServerConfig, opts LoginOptions) (Session, error) {
	internalOpts := jumpserver.LoginOptions{
		MFA:              jumpserver.MFAProvider(opts.MFA),
		HTTPClient:       opts.HTTPClient,
		RequestTimeout:   opts.RequestTimeout,
		DisableAuthCache: opts.DisableAuthCache,
		AuthCacheDir:     opts.AuthCacheDir,
	}
	inner, err := jumpserver.Login(nonNilContext(ctx), server.toInternal(), internalOpts)
	if err != nil {
		return nil, err
	}
	if inner == nil {
		return nil, errors.New("jms: login returned no session")
	}
	return &loginSession{inner: inner}, nil
}

// loginSession adapts the implementation's session to the public Session
// contract, converting assets and tokens at the boundary.
type loginSession struct {
	inner jumpserver.Session
}

var _ Session = (*loginSession)(nil)

// BaseURL implements Session.
func (s *loginSession) BaseURL() string { return s.inner.BaseURL() }

// SessionID implements Session.
func (s *loginSession) SessionID() string { return s.inner.SessionID() }

// RefreshSessionCookie forwards the optional WebSocket cookie-renewal
// capability without adding it to the public Session interface.
func (s *loginSession) RefreshSessionCookie(ctx context.Context, rejected string) error {
	if refresher, ok := s.inner.(jumpserver.CookieRefresher); ok {
		return refresher.RefreshSessionCookie(ctx, rejected)
	}
	return jumpserver.ErrSessionCookieRefresh
}

// ListAssets implements Session.
func (s *loginSession) ListAssets(ctx context.Context, keyword string, limit int) ([]Asset, error) {
	assets, err := s.inner.ListAssets(ctx, keyword, limit)
	if err != nil {
		return nil, err
	}
	return assetsFromInternal(assets), nil
}

// ResolveAsset implements Session.
func (s *loginSession) ResolveAsset(ctx context.Context, name, account, protocol string) (Asset, error) {
	asset, err := s.inner.ResolveAsset(ctx, name, account, protocol)
	if err != nil {
		return Asset{}, err
	}
	return assetFromInternal(asset), nil
}

// CreateConnectionToken implements Session.
func (s *loginSession) CreateConnectionToken(ctx context.Context, asset Asset, protocol, connectMethod string) (Token, error) {
	token, err := s.inner.CreateConnectionToken(ctx, assetToInternal(asset), protocol, connectMethod)
	if err != nil {
		return Token{}, err
	}
	return Token{ID: token.ID, Value: token.Value}, nil
}

// internalSession adapts a public Session (for example an application's own
// implementation or a fake) to the internal contract used by the built-in
// terminal backends and the transfer engine.
type internalSession struct {
	session Session
}

var _ jumpserver.Session = internalSession{}

// BaseURL implements jumpserver.Session.
func (s internalSession) BaseURL() string { return s.session.BaseURL() }

// SessionID implements jumpserver.Session.
func (s internalSession) SessionID() string { return s.session.SessionID() }

// RefreshSessionCookie forwards the optional renewal capability when the
// public session implementation supplies it.
func (s internalSession) RefreshSessionCookie(ctx context.Context, rejected string) error {
	if refresher, ok := s.session.(interface {
		RefreshSessionCookie(context.Context, string) error
	}); ok {
		return refresher.RefreshSessionCookie(ctx, rejected)
	}
	return jumpserver.ErrSessionCookieRefresh
}

// ListAssets implements jumpserver.Session.
func (s internalSession) ListAssets(ctx context.Context, keyword string, limit int) ([]jumpserver.Asset, error) {
	assets, err := s.session.ListAssets(ctx, keyword, limit)
	if err != nil {
		return nil, err
	}
	out := make([]jumpserver.Asset, len(assets))
	for i, a := range assets {
		out[i] = assetToInternal(a)
	}
	return out, nil
}

// ResolveAsset implements jumpserver.Session.
func (s internalSession) ResolveAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	asset, err := s.session.ResolveAsset(ctx, name, account, protocol)
	if err != nil {
		return jumpserver.Asset{}, err
	}
	return assetToInternal(asset), nil
}

// CreateConnectionToken implements jumpserver.Session.
func (s internalSession) CreateConnectionToken(ctx context.Context, asset jumpserver.Asset, protocol, connectMethod string) (jumpserver.Token, error) {
	token, err := s.session.CreateConnectionToken(ctx, assetFromInternal(asset), protocol, connectMethod)
	if err != nil {
		return jumpserver.Token{}, err
	}
	return jumpserver.Token{ID: token.ID, Value: token.Value}, nil
}

// wrapInternalSession adapts an internal session to the public Session
// contract. It is used when a backend registered through RegisterBackend is
// invoked by OpenTerminal, so user-supplied backend factories only ever see
// public types.
func wrapInternalSession(session jumpserver.Session) Session {
	if session == nil {
		return nil
	}
	return &loginSession{inner: session}
}
