package jumpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
	"github.com/GCS-ZHN/jms-cli/internal/config"
)

type authState struct {
	bearer    string
	csrf      string
	sessionID string
}

func (s *session) currentAuth() authState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return authState{
		bearer:    s.bearerToken,
		csrf:      s.csrfToken,
		sessionID: s.sessionID,
	}
}

func (s *session) observe(event AuthEvent) {
	if s.authObserver != nil {
		s.authObserver(event)
	}
}

func (s *session) setBearerToken(token string, expiresAt time.Time) {
	s.mu.Lock()
	s.bearerToken = token
	s.bearerExpiresAt = expiresAt
	s.mu.Unlock()
}

func (s *session) setSessionMaterial(sessionID, csrf string, expiresAt time.Time) {
	s.mu.Lock()
	s.sessionID = sessionID
	s.csrfToken = csrf
	s.sessionExpiresAt = expiresAt
	s.mu.Unlock()
}

func nonEmptyAuth(value string, expiresAt, now time.Time) string {
	if value == "" || (!expiresAt.IsZero() && !expiresAt.After(now)) {
		return ""
	}
	return value
}

// loginCached restores usable state and authenticates only the pieces that
// are missing or expired. The caller holds the per-identity cache lock, so
// waiting commands reload this result instead of prompting for MFA again.
func loginCached(ctx context.Context, s *session, server config.Server, opts LoginOptions, deps loginDeps) (Session, error) {
	unlock, err := s.cache.Lock(ctx, s.cacheIdentity)
	if err != nil {
		return nil, fmt.Errorf("authenticate to server %q: %w", server.Name, err)
	}
	defer unlock()

	now := deps.now()
	snap, loadErr := s.cache.Load(s.cacheIdentity)
	usedSnapshot := loadErr == nil
	if loadErr != nil && !errors.Is(loadErr, authcache.ErrNotFound) {
		// A readable cache with an unusable record must not block normal login.
		s.cache = nil
		usedSnapshot = false
	}
	changed := false
	if usedSnapshot {
		s.cacheEpoch = snap.Epoch
		s.revision = snap.Revision
		s.cookieRevision = snap.CookieRevision
		if nonEmptyAuth(snap.BearerToken, snap.BearerExpiresAt, now) != "" {
			s.setBearerToken(snap.BearerToken, snap.BearerExpiresAt)
			s.redactor.add(snap.BearerToken)
		} else if snap.BearerToken != "" {
			changed = true
		}
		if nonEmptyAuth(snap.SessionID, snap.SessionExpiresAt, now) != "" {
			s.setSessionMaterial(snap.SessionID, snap.CSRFToken, snap.SessionExpiresAt)
			s.redactor.add(snap.SessionID)
			s.redactor.add(snap.CSRFToken)
			s.restoreSessionCookies(snap.SessionID, snap.CSRFToken, snap.SessionExpiresAt)
		} else if snap.SessionID != "" {
			changed = true
		}
	}
	if s.cacheEpoch == "" && s.cache != nil {
		epoch, err := s.cache.Epoch()
		if err != nil {
			s.cache = nil
		} else {
			s.cacheEpoch = epoch
		}
	}

	apiLoginNeeded := s.currentAuth().bearer == ""
	webLoginNeeded := s.SessionID() == ""
	if apiLoginNeeded || webLoginNeeded {
		s.observe(AuthEvent{
			Kind:     AuthEventLogin,
			APILogin: apiLoginNeeded,
			WebLogin: webLoginNeeded,
		})
	}
	if apiLoginNeeded {
		token, err := s.apiLogin(ctx, server, opts, deps)
		if err != nil {
			return nil, err
		}
		s.setBearerToken(token.value, token.expiresAt)
		s.redactor.add(token.value)
		changed = true
	}
	if s.SessionID() == "" {
		if err := s.formLogin(ctx, server); err != nil {
			return nil, err
		}
		changed = true
	}
	if changed || !usedSnapshot {
		s.mu.Lock()
		if s.cookieRevision == "" || s.sessionID != "" {
			s.cookieRevision = authcache.NewRevision()
		}
		s.revision = authcache.NewRevision()
		s.mu.Unlock()
		s.saveAuthLocked()
	}
	return s, nil
}

func (s *session) restoreSessionCookies(sessionID, csrf string, expiresAt time.Time) {
	u, err := url.Parse(s.baseURL)
	if err != nil || s.jar == nil {
		return
	}
	cookies := []*http.Cookie{{
		Name:    "jms_sessionid",
		Value:   sessionID,
		Path:    "/",
		Expires: expiresAt,
	}}
	if csrf != "" {
		cookies = append(cookies, &http.Cookie{
			Name: "jms_csrftoken", Value: csrf, Path: "/", Expires: expiresAt,
		})
	}
	s.jar.SetCookies(u, cookies)
}

func (s *session) saveAuthLocked() {
	if s.cache == nil || s.cacheEpoch == "" {
		return
	}
	s.mu.RLock()
	snap := authcache.Snapshot{
		Server:           s.credentials.Name,
		BaseURL:          s.baseURL,
		Username:         s.credentials.Username,
		SessionID:        s.sessionID,
		SessionExpiresAt: s.sessionExpiresAt,
		CSRFToken:        s.csrfToken,
		BearerToken:      s.bearerToken,
		BearerExpiresAt:  s.bearerExpiresAt,
		Revision:         s.revision,
		CookieRevision:   s.cookieRevision,
		Epoch:            s.cacheEpoch,
		Identity:         s.cacheIdentity,
	}
	s.mu.RUnlock()
	if snap.Revision == "" {
		snap.Revision = authcache.NewRevision()
	}
	if snap.CookieRevision == "" {
		snap.CookieRevision = authcache.NewRevision()
	}
	// Cache failures never fail an otherwise successful command. A clear
	// racing with this save changes the epoch and causes Save to discard it.
	_, _ = s.cache.Save(snap)
}

// authTokenExpiry extracts a bounded absolute expiry from the API login
// payload when the server provides one. Unknown or malformed values mean
// "unknown", relying on an explicit server rejection later.
func authTokenExpiry(data map[string]any, now time.Time) time.Time {
	if data == nil {
		return time.Time{}
	}
	if raw, ok := data["expires_in"]; ok {
		if seconds, ok := numberValue(raw); ok && seconds > 0 {
			return now.Add(time.Duration(seconds * float64(time.Second)))
		}
	}
	for _, field := range []string{"date_expired", "expires_at", "expiration"} {
		raw, ok := data[field]
		if !ok {
			continue
		}
		switch value := raw.(type) {
		case string:
			if parsed, ok := parseExpiryString(value); ok {
				return parsed
			}
		default:
			if seconds, ok := numberValue(value); ok && seconds > 0 {
				return time.Unix(int64(seconds), 0)
			}
		}
	}
	return time.Time{}
}

func numberValue(raw any) (float64, bool) {
	switch value := raw.(type) {
	case float64:
		return value, true
	case float32:
		return float64(value), true
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	case json.Number:
		parsed, err := value.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func parseExpiryString(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05Z07:00",
		"2006/01/02 15:04:05 -0700",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", value, time.Local); err == nil {
		return parsed, true
	}
	if parsed, err := time.ParseInLocation("2006/01/02 15:04:05", value, time.Local); err == nil {
		return parsed, true
	}
	return time.Time{}, false
}

// recoverBearer is the single bounded authentication recovery used by REST
// calls. It never replays transport failures; only an explicit HTTP 401 enters
// this path.
func (s *session) recoverBearer(ctx context.Context, rejected string) error {
	if s.credentials.Username == "" || s.credentials.Password == "" {
		return ErrSessionCookieRefresh
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	var release func()
	if s.cache != nil {
		var err error
		release, err = s.cache.Lock(ctx, s.cacheIdentity)
		if err != nil {
			return err
		}
		defer release()
		now := s.deps.now()
		if snap, err := s.cache.Load(s.cacheIdentity); err == nil {
			bearer, _ := s.adoptSnapshotParts(snap, now, rejected, "")
			if bearer != "" {
				return nil
			}
		}
	}
	if current := s.currentAuth(); current.bearer != "" && current.bearer != rejected {
		return nil
	}
	if rejected == "" {
		// A concurrent request raced a refresh that emptied the in-memory
		// Bearer and has now failed without installing a replacement (or the
		// session genuinely has no Bearer). Do not start another login from an
		// empty state; the caller receives an authentication error and a later
		// command can renew explicitly.
		return ErrSessionCookieRefresh
	}

	state := s.currentAuth()
	if state.bearer == rejected {
		s.setBearerToken("", time.Time{})
		s.mu.Lock()
		s.revision = authcache.NewRevision()
		s.mu.Unlock()
		s.saveAuthLocked()
	}
	s.observe(AuthEvent{Kind: AuthEventRefresh, APILogin: true, Reason: "api"})
	token, err := s.apiLogin(ctx, s.credentials, s.loginOpts, s.deps)
	if err != nil {
		return err
	}
	s.setBearerToken(token.value, token.expiresAt)
	s.redactor.add(token.value)
	s.mu.Lock()
	s.revision = authcache.NewRevision()
	s.mu.Unlock()
	s.saveAuthLocked()
	return nil
}

// adoptSnapshotParts merges the usable non-rejected pieces of a newer
// snapshot into memory. This prevents a refresh of one credential from
// overwriting a Bearer or cookie that another process has just refreshed.
func (s *session) adoptSnapshotParts(
	snap authcache.Snapshot,
	now time.Time,
	rejectedBearer, rejectedCookie string,
) (bearer, cookie string) {
	bearer = nonEmptyAuth(snap.BearerToken, snap.BearerExpiresAt, now)
	if bearer == rejectedBearer {
		bearer = ""
	}
	cookie = nonEmptyAuth(snap.SessionID, snap.SessionExpiresAt, now)
	if cookie == rejectedCookie {
		cookie = ""
	}
	s.mu.Lock()
	s.cacheEpoch = snap.Epoch
	if bearer != "" {
		s.bearerToken = bearer
		s.bearerExpiresAt = snap.BearerExpiresAt
	}
	if cookie != "" {
		s.sessionID = cookie
		s.csrfToken = snap.CSRFToken
		s.sessionExpiresAt = snap.SessionExpiresAt
		s.cookieRevision = snap.CookieRevision
	}
	s.mu.Unlock()
	if bearer != "" {
		s.redactor.add(bearer)
	}
	if cookie != "" {
		s.redactor.add(cookie)
		s.redactor.add(snap.CSRFToken)
		s.restoreSessionCookies(cookie, snap.CSRFToken, snap.SessionExpiresAt)
	}
	return bearer, cookie
}

// RefreshSession renews authentication after a WebSocket handshake rejected
// its session cookie. On servers where the Django form login requires MFA, a
// form-only refresh yields an unauthenticated MFA-page cookie; the API login
// and MFA must therefore complete first, just as in a cold Login. A concurrent
// process may already have installed a replacement, in which case this
// session adopts it instead of authenticating again.
func (s *session) RefreshSession(ctx context.Context, rejected string) error {
	if s.credentials.Username == "" || s.credentials.Password == "" {
		return ErrSessionCookieRefresh
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	var release func()
	if s.cache != nil {
		var err error
		release, err = s.cache.Lock(ctx, s.cacheIdentity)
		if err != nil {
			return err
		}
		defer release()
		now := s.deps.now()
		if snap, err := s.cache.Load(s.cacheIdentity); err == nil {
			_, cookie := s.adoptSnapshotParts(snap, now, "", rejected)
			if cookie != "" {
				return nil
			}
		}
	}
	if current := s.SessionID(); current != "" && current != rejected {
		return nil
	}
	s.dropAuthCookies()
	s.setSessionMaterial("", "", time.Time{})
	s.observe(AuthEvent{
		Kind: AuthEventRefresh, APILogin: true, WebLogin: true, Reason: "websocket_cookie",
	})
	token, err := s.apiLogin(ctx, s.credentials, s.loginOpts, s.deps)
	if err != nil {
		return err
	}
	s.setBearerToken(token.value, token.expiresAt)
	s.redactor.add(token.value)
	if err := s.formLogin(ctx, s.credentials); err != nil {
		return err
	}
	s.mu.Lock()
	s.cookieRevision = authcache.NewRevision()
	s.revision = authcache.NewRevision()
	s.mu.Unlock()
	s.saveAuthLocked()
	return nil
}

// dropAuthCookies removes form-login cookies before a refresh so the jar
// cannot fall back to the rejected session id when the server sends no new
// cookie.
func (s *session) dropAuthCookies() {
	for _, rawURL := range s.cookieURLs() {
		u, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		for _, existing := range s.jar.Cookies(u) {
			if existing.Name != "jms_sessionid" && existing.Name != "jms_csrftoken" &&
				existing.Name != "csrftoken" {
				continue
			}
			expired := &http.Cookie{
				Name:    existing.Name,
				Value:   "",
				Path:    existing.Path,
				Domain:  existing.Domain,
				Secure:  existing.Secure,
				Expires: time.Unix(1, 0),
				MaxAge:  -1,
			}
			s.jar.SetCookies(u, []*http.Cookie{expired})
		}
	}
}
