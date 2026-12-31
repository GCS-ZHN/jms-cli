package jumpserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/config"
)

// SessionState is the minimum in-memory authentication state needed to
// continue using an already authenticated session in another process. It is
// deliberately not persisted and has no formatting method: the fields contain
// bearer, CSRF and session-cookie secrets. Callers must transport it only over
// a private, same-user channel and must never log or serialize it to disk.
type SessionState struct {
	BaseURL     string
	BearerToken string
	CSRFToken   string
	SessionID   string
	Cookies     []http.Cookie
	// Refresh credentials are the in-memory credentials of the authenticated
	// session. They are optional and never persisted by this package. When
	// present, RestoreSession enables bounded Bearer renewal on an explicit
	// authentication rejection without reading configuration, keyrings or the
	// Web authentication cache.
	Username  string
	Password  string
	OTPSecret string
}

// String returns a redacted description; session credentials are never
// included.
func (s SessionState) String() string {
	return "jumpserver.SessionState{<redacted>}"
}

// GoString returns a redacted description for %#v.
func (s SessionState) GoString() string { return s.String() }

// ErrSessionState reports that a session cannot provide or restore the state
// required for handoff. Messages never contain authentication values.
var ErrSessionState = errors.New("jumpserver: session state unavailable")

// ExportSession captures the authenticated state of s for a same-user
// in-process or private-pipe handoff. Only sessions returned by Login are
// supported. The returned value contains credentials and must not be logged,
// compared for display, or written to disk.
func ExportSession(s Session) (SessionState, error) {
	concrete, ok := s.(*session)
	if !ok || concrete == nil {
		return SessionState{}, fmt.Errorf("%w: unsupported session implementation", ErrSessionState)
	}
	auth := concrete.currentAuth()
	if concrete.baseURL == "" || auth.bearer == "" || auth.sessionID == "" {
		return SessionState{}, fmt.Errorf("%w: session is not authenticated", ErrSessionState)
	}
	u, err := url.Parse(concrete.baseURL)
	if err != nil || concrete.jar == nil {
		return SessionState{}, fmt.Errorf("%w: invalid session base URL or cookie jar", ErrSessionState)
	}
	cookies := concrete.jar.Cookies(u)
	copied := make([]http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c != nil {
			copied = append(copied, *c)
		}
	}
	return SessionState{
		BaseURL:     concrete.baseURL,
		BearerToken: auth.bearer,
		CSRFToken:   auth.csrf,
		SessionID:   auth.sessionID,
		Cookies:     copied,
		Username:    concrete.credentials.Username,
		Password:    concrete.credentials.Password,
		OTPSecret:   concrete.credentials.OTPSecret,
	}, nil
}

// RestoreSession reconstructs an authenticated session from state without
// contacting the JumpServer login endpoint. It performs no login, token
// creation or network request. Errors never include tokens or cookies.
//
// The restored session can resolve assets and make API calls until the server
// rejects its credentials. When state carries refresh credentials, the
// restored session can renew a rejected Bearer token once per API call with
// an in-memory API login (including an automatic TOTP when an OTP secret is
// present). It never reads configuration, keyrings or the persistent Web
// authentication cache, and it never performs a form login to refresh the Web
// cookie. Without refresh credentials it cannot renew and returns the
// authentication rejection to the caller.
func RestoreSession(state SessionState) (Session, error) {
	if state.BaseURL == "" || state.BearerToken == "" || state.SessionID == "" {
		return nil, fmt.Errorf("%w: incomplete state", ErrSessionState)
	}
	u, err := url.Parse(state.BaseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid base URL", ErrSessionState)
	}
	// Build a session with the same retry/timeout/cookie-jar behavior as
	// Login, then replace its authentication fields without any login calls.
	// Supplying the refresh credentials here populates credentials and the
	// redactor; cache remains nil so no persistent authentication state is
	// read or written by the restored session.
	server := config.Server{
		Host:      state.BaseURL,
		Username:  state.Username,
		Password:  state.Password,
		OTPSecret: state.OTPSecret,
	}
	s, err := newSession(server, LoginOptions{}, loginDeps{
		sleep: sleepContext,
		now:   time.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize session", ErrSessionState)
	}
	cookies := make([]*http.Cookie, 0, len(state.Cookies))
	for i := range state.Cookies {
		c := state.Cookies[i]
		cookies = append(cookies, &c)
	}
	s.jar.SetCookies(u, cookies)
	s.baseURL = state.BaseURL
	s.bearerToken = state.BearerToken
	s.csrfToken = state.CSRFToken
	s.sessionID = state.SessionID
	s.autoRefresh = state.Username != "" && state.Password != ""
	s.redactor = newRedactor(
		state.BearerToken, state.CSRFToken, state.SessionID,
		state.Password, state.OTPSecret,
	)
	return s, nil
}
