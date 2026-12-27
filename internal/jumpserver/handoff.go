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
}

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
	if concrete.baseURL == "" || concrete.bearerToken == "" || concrete.sessionID == "" {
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
		BearerToken: concrete.bearerToken,
		CSRFToken:   concrete.csrfToken,
		SessionID:   concrete.sessionID,
		Cookies:     copied,
	}, nil
}

// RestoreSession reconstructs an authenticated session from state without
// contacting the JumpServer login endpoint. It performs no login, token
// creation or network request. Errors never include tokens or cookies.
//
// The restored session can resolve assets and make read-only API calls until
// the server rejects its credentials. It cannot renew credentials because no
// password or OTP secret is retained.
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
	s, err := newSession(config.Server{Host: state.BaseURL}, LoginOptions{}, loginDeps{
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
	s.redactor = newRedactor(state.BearerToken, state.CSRFToken, state.SessionID)
	return s, nil
}
