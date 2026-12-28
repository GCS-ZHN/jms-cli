package jumpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
	"github.com/GCS-ZHN/jms-cli/internal/config"
)

const (
	authLoginPath    = "/api/v1/authentication/auth/"
	mfaChallengePath = "/api/v1/authentication/mfa/challenge/"
	formLoginPath    = "/core/auth/login/"
)

// loginDeps groups the clock and sleep functions used by the login flow.
// Production uses the defaults; package tests inject deterministic fakes.
type loginDeps struct {
	sleep func(ctx context.Context, delay time.Duration) error
	now   func() time.Time
}

// authCredentials is the JSON body of the API login request. Field order
// matches the Python reference.
type authCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// mfaChallenge is the JSON body of the MFA challenge request.
type mfaChallenge struct {
	Type string `json:"type"`
	Code string `json:"code"`
}

// authResult is a parsed API login response.
type authResult struct {
	status int
	data   map[string]any
	raw    []byte
}

// Login authenticates to a JumpServer instance and returns an authenticated
// Session.
//
// It performs the full dual authentication the Python reference requires:
//
//  1. POST /api/v1/authentication/auth/ for the REST Bearer token. When the
//     server answers with code or error == "mfa_required" (HTTP 200), an OTP
//     is computed from server.OTPSecret with RFC 6238 TOTP, or requested from
//     opts.MFA when no secret is configured. The code is submitted to
//     POST /api/v1/authentication/mfa/challenge/, and the API login is retried
//     exactly once.
//  2. GET then POST /core/auth/login/ with the username, password and CSRF
//     form token to obtain the jms_sessionid cookie KoKo requires. A missing
//     session cookie fails the login even if the API login succeeded.
//
// By default, usable Bearer and form-login state is restored from an
// encrypted per-user cache shared by later processes, and only missing or
// rejected pieces are authenticated again. DisableAuthCache or a caller-owned
// cookie jar opts out. Cache failures fall back to a normal login.
//
// Errors are secret-free: the password, OTP secret, OTP code, Bearer token,
// cookies and connection-token values are redacted from any server text.
//
// Error classification:
//   - *MFARequiredError (matches ErrMFARequired and ErrAuth) when MFA is
//     demanded but no secret is configured, opts.MFA is nil, or opts.MFA
//     returns an empty code.
//   - *AuthError (matches ErrAuth) for any other login failure, including
//     rejected credentials, a rejected MFA challenge, a missing form-login
//     cookie, and HTTP 401.
//   - An error returned by opts.MFA itself is wrapped with %w and returned
//     as-is otherwise; it does not match ErrAuth.
//
// Login never reads stdin. opts controls MFA prompting, the HTTP client and
// the per-request timeout (default 15s).
func Login(ctx context.Context, server config.Server, opts LoginOptions) (Session, error) {
	return loginWithDeps(ctx, server, opts, loginDeps{})
}

// loginWithDeps implements Login with injectable sleep/clock dependencies.
func loginWithDeps(ctx context.Context, server config.Server, opts LoginOptions, deps loginDeps) (Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.sleep == nil {
		deps.sleep = sleepContext
	}
	if deps.now == nil {
		deps.now = time.Now
	}
	s, err := newSession(server, opts, deps)
	if err != nil {
		return nil, err
	}
	if !opts.DisableAuthCache && s.cacheEligible {
		store, err := authcache.Open(opts.AuthCacheDir)
		if err == nil {
			s.cache = store
			s.autoRefresh = true
			s.cacheIdentity = store.Identity(
				"jms-auth-v1", s.baseURL, server.Username, server.Password, server.OTPSecret,
			)
			return loginCached(ctx, s, server, opts, deps)
		}
		// Cache setup is best-effort: authentication still works when the
		// per-user cache directory is unavailable.
	}
	s.observe(AuthEvent{Kind: AuthEventLogin, APILogin: true, WebLogin: true})
	// Step 1: API login for the Bearer token (MFA handled inside).
	token, err := s.apiLogin(ctx, server, opts, deps)
	if err != nil {
		return nil, err
	}
	s.setBearerToken(token.value, token.expiresAt)
	s.redactor.add(token.value)
	// Step 2: form login for the session cookie KoKo needs.
	if err := s.formLogin(ctx, server); err != nil {
		return nil, err
	}
	return s, nil
}

// newSession builds an unauthenticated session with its own cookie jar and
// retry-capable HTTP client. A caller-supplied HTTPClient is copied, never
// mutated; a missing Jar or Transport is filled in on the copy.
func newSession(server config.Server, opts LoginOptions, deps loginDeps) (*session, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, &AuthError{
			Op:      "login",
			Message: "Login request failed: could not create cookie jar",
			Err:     err,
		}
	}
	var client *http.Client
	if opts.HTTPClient != nil {
		copied := *opts.HTTPClient
		client = &copied
	} else {
		client = &http.Client{}
	}
	if client.Jar == nil {
		client.Jar = jar
	}
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	return &session{
		baseURL: server.BaseURL(),
		jar:     client.Jar,
		transport: &httpTransport{
			client:    client,
			timeout:   timeout,
			retries:   defaultMaxRetries,
			retryBase: defaultRetryBaseDelay,
			sleep:     deps.sleep,
		},
		redactor:      newRedactor(server.Password, server.OTPSecret),
		credentials:   server,
		loginOpts:     opts,
		deps:          deps,
		authObserver:  opts.AuthObserver,
		cacheEligible: opts.HTTPClient == nil || opts.HTTPClient.Jar == nil,
	}, nil
}

// apiLogin performs the API login and, when requested, the MFA challenge and
// single login retry. It returns the Bearer token.
type authToken struct {
	value     string
	expiresAt time.Time
}

func (s *session) apiLogin(ctx context.Context, server config.Server, opts LoginOptions, deps loginDeps) (authToken, error) {
	result, err := s.authAttempt(ctx, "API login", server)
	if err != nil {
		return authToken{}, err
	}
	s.addTokenFromData(result.data)

	// Field names differ across JumpServer versions; check both. The Python
	// reference only treats MFA as required on HTTP 200.
	if result.status == http.StatusOK && mfaRequired(result.data) {
		if err := s.completeMFA(ctx, server, opts, deps); err != nil {
			return authToken{}, err
		}
		// Retry authentication once MFA passed.
		result, err = s.authAttempt(ctx, "API login after MFA", server)
		if err != nil {
			return authToken{}, err
		}
		s.addTokenFromData(result.data)
	}

	token, _ := result.data["token"].(string)
	if (result.status != http.StatusOK && result.status != http.StatusCreated) || token == "" {
		return authToken{}, &AuthError{
			Op:         "API login",
			StatusCode: result.status,
			Message:    "API login failed: " + s.loginFailureDetail(result),
		}
	}
	return authToken{value: token, expiresAt: authTokenExpiry(result.data, deps.now())}, nil
}

// authAttempt posts credentials to the API login endpoint and parses the
// JSON response. op is used as the error context ("API login" or "API login
// after MFA").
func (s *session) authAttempt(ctx context.Context, op string, server config.Server) (*authResult, error) {
	resp, err := s.postAuthJSON(ctx, op, authLoginPath, authCredentials{
		Username: server.Username,
		Password: server.Password,
	})
	if err != nil {
		return nil, err
	}
	s.recordJarCookies()
	data, err := s.decodeAuthJSON(op, resp)
	if err != nil {
		return nil, err
	}
	return &authResult{status: resp.status, data: data, raw: resp.body}, nil
}

// postAuthJSON sends an unauthenticated JSON POST used by the login and MFA
// flow. Transport failures become *AuthError with a "Login request failed"
// message, matching the Python reference's outer RequestException handler.
func (s *session) postAuthJSON(ctx context.Context, op, path string, payload any) (*rawResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &AuthError{
			Op:      op,
			Message: "Login request failed: could not encode request body",
			Err:     err,
		}
	}
	header := make(http.Header, 1)
	header.Set("Content-Type", "application/json")
	resp, err := s.transport.do(ctx, rawRequest{
		method: http.MethodPost,
		url:    s.baseURL + path,
		header: header,
		body:   body,
	})
	if err != nil {
		return nil, s.loginTransportError(op, err)
	}
	return resp, nil
}

// loginTransportError wraps a transport failure during the login flow as an
// *AuthError with sanitized transport text.
func (s *session) loginTransportError(op string, err error) error {
	text := truncateRunes(s.redactor.sanitize(err.Error()), errorTextLimit)
	return &AuthError{
		Op:         op,
		StatusCode: 0,
		Message:    "Login request failed: " + text,
		Err:        err,
	}
}

// decodeAuthJSON parses a login-flow response body. Invalid JSON becomes an
// *AuthError whose message matches the Python APIError text wrapped by login.
// A valid non-object JSON value yields a nil map; callers treat that as a
// credential failure.
func (s *session) decodeAuthJSON(op string, resp *rawResponse) (map[string]any, error) {
	var parsed any
	if err := json.Unmarshal(resp.body, &parsed); err != nil {
		snippet := s.redactor.snippet(resp.body, snippetLimit)
		return nil, &AuthError{
			Op:         op,
			StatusCode: resp.status,
			Message: fmt.Sprintf(
				"%s: invalid JSON response (HTTP %d): %s",
				op, resp.status, snippet,
			),
			Err: err,
		}
	}
	data, _ := parsed.(map[string]any)
	return data, nil
}

// loginFailureDetail extracts a secret-free failure detail from a rejected
// API login response: "detail", then "msg", then the rendered payload (or the
// raw body for non-object JSON), mirroring the Python reference.
func (s *session) loginFailureDetail(result *authResult) string {
	if result == nil {
		return ""
	}
	if result.data != nil {
		if detail, ok := result.data["detail"]; ok {
			return s.safeDetailValue(detail)
		}
		if msg, ok := result.data["msg"]; ok {
			return s.safeDetailValue(msg)
		}
		if rendered, err := json.Marshal(result.data); err == nil {
			return truncateRunes(s.redactor.sanitize(string(rendered)), snippetLimit)
		}
	}
	return s.redactor.snippet(result.raw, snippetLimit)
}

// safeDetailValue renders an arbitrary JSON value for an error message,
// bounding and sanitizing it.
func (s *session) safeDetailValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return truncateRunes(s.redactor.sanitize(v), snippetLimit)
	default:
		rendered, err := json.Marshal(v)
		if err != nil {
			return truncateRunes(s.redactor.sanitize(fmt.Sprint(v)), snippetLimit)
		}
		return truncateRunes(s.redactor.sanitize(string(rendered)), snippetLimit)
	}
}

// addTokenFromData registers any token found in a parsed login payload so it
// can never leak into an error message, even if the response is rejected.
func (s *session) addTokenFromData(data map[string]any) {
	if token, ok := data["token"].(string); ok && token != "" {
		s.redactor.add(token)
	}
}

// mfaRequired reports whether data asks for MFA. Different JumpServer
// versions use either the code or the error field.
func mfaRequired(data map[string]any) bool {
	if data == nil {
		return false
	}
	if code, ok := data["code"].(string); ok && code == "mfa_required" {
		return true
	}
	if errValue, ok := data["error"].(string); ok && errValue == "mfa_required" {
		return true
	}
	return false
}

// generateTOTP computes the current RFC 6238 TOTP code (SHA-1, six digits,
// 30-second period), matching pyotp.TOTP(secret).now().
func generateTOTP(secret string, at time.Time) (string, error) {
	return totp.GenerateCode(secret, at)
}

// completeMFA obtains an OTP code and completes the MFA challenge. It
// returns *MFARequiredError when no code can be supplied.
func (s *session) completeMFA(ctx context.Context, server config.Server, opts LoginOptions, deps loginDeps) error {
	var code string
	if server.OTPSecret != "" {
		generated, err := generateTOTP(server.OTPSecret, deps.now())
		if err != nil {
			// Never echo the secret or the underlying decoding error text.
			return &AuthError{
				Op:      "MFA",
				Message: "MFA failed: invalid TOTP secret",
				Err:     err,
			}
		}
		code = generated
	} else {
		if opts.MFA == nil {
			return &MFARequiredError{
				Message: "MFA required but no otp_secret configured and no otp_prompt callback provided.",
			}
		}
		provided, err := opts.MFA(ctx)
		if err != nil {
			return fmt.Errorf("jumpserver: MFA provider failed: %w", err)
		}
		if provided == "" {
			return &MFARequiredError{
				Message: "MFA required but no verification code provided.",
			}
		}
		code = provided
	}
	s.redactor.add(code)

	resp, err := s.postAuthJSON(ctx, "MFA", mfaChallengePath, mfaChallenge{Type: "otp", Code: code})
	if err != nil {
		return err
	}
	s.recordJarCookies()

	// On 2xx the Python reference ignores the challenge response body and
	// proceeds to retry the API login.
	if resp.status == http.StatusOK || resp.status == http.StatusCreated {
		return nil
	}
	data, err := s.decodeAuthJSON("MFA", resp)
	if err != nil {
		return err
	}
	msg := s.redactor.snippet(resp.body, snippetLimit)
	if data != nil {
		if rawMsg, ok := data["msg"]; ok {
			msg = s.safeDetailValue(rawMsg)
		}
	}
	return &AuthError{
		Op:         "MFA",
		StatusCode: resp.status,
		Message:    "MFA failed: " + msg,
	}
}

// formLogin performs the Django form login that seeds the jms_sessionid
// cookie required by KoKo. As in the Python reference, response statuses and
// bodies are ignored: only the presence of the session cookie matters.
func (s *session) formLogin(ctx context.Context, server config.Server) error {
	loginURL := s.baseURL + formLoginPath

	// GET the login page first to seed the CSRF cookie.
	if _, err := s.transport.do(ctx, rawRequest{
		method: http.MethodGet,
		url:    loginURL,
		header: make(http.Header),
	}); err != nil {
		return s.loginTransportError("form login", err)
	}
	s.recordJarCookies()
	csrfToken := s.cookieValue("jms_csrftoken")
	s.mu.Lock()
	s.csrfToken = csrfToken
	s.mu.Unlock()

	// POST the login form. Requests follows redirects by default; the Go
	// client does the same (default CheckRedirect policy).
	form := url.Values{}
	form.Set("username", server.Username)
	form.Set("password", server.Password)
	form.Set("csrfmiddlewaretoken", csrfToken)
	header := make(http.Header, 2)
	header.Set("Content-Type", "application/x-www-form-urlencoded")
	header.Set("Referer", loginURL)
	resp, err := s.transport.do(ctx, rawRequest{
		method: http.MethodPost,
		url:    loginURL,
		header: header,
		body:   []byte(form.Encode()),
	})
	if err != nil {
		return s.loginTransportError("form login", err)
	}
	s.recordJarCookies()

	sessionID := s.cookieValue("jms_sessionid")
	if sessionID == "" {
		return &AuthError{
			Op:         "form login",
			StatusCode: resp.status,
			Message: fmt.Sprintf(
				"Form login failed for '%s': no session cookie.",
				server.Username,
			),
		}
	}
	s.mu.RLock()
	csrfToken = s.csrfToken
	s.mu.RUnlock()
	if latest := s.cookieValue("jms_csrftoken"); latest != "" {
		csrfToken = latest
	}
	s.setSessionMaterial(sessionID, csrfToken, s.cookieExpiry("jms_sessionid"))
	return nil
}

// cookieExpiry returns the expiry of an applicable named cookie, or the zero
// time for a session cookie or an absent cookie.
func (s *session) cookieExpiry(name string) time.Time {
	if s.jar == nil {
		return time.Time{}
	}
	for _, rawURL := range s.cookieURLs() {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		for _, cookie := range s.jar.Cookies(parsed) {
			if cookie.Name == name && cookie.Value != "" {
				return cookie.Expires
			}
		}
	}
	return time.Time{}
}

// cookieURLs returns the URLs whose applicable cookies are inspected. The
// login URL covers cookies scoped to /core/auth/login/ and /; the root URLs
// cover cookies scoped to / or the base path.
func (s *session) cookieURLs() []string {
	return []string{s.baseURL + formLoginPath, s.baseURL + "/", s.baseURL}
}

// cookieValue returns the first non-empty cookie value with the given name
// that applies to the login flow, reading from the session's cookie jar.
func (s *session) cookieValue(name string) string {
	if s.jar == nil {
		return ""
	}
	for _, rawURL := range s.cookieURLs() {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		for _, cookie := range s.jar.Cookies(parsed) {
			if cookie.Name == name && cookie.Value != "" {
				return cookie.Value
			}
		}
	}
	return ""
}

// recordJarCookies registers all cookies currently visible to the session
// with the redactor so no cookie value can leak into an error message. It is
// called only during Login, before the session is shared.
func (s *session) recordJarCookies() {
	if s.jar == nil || s.redactor == nil {
		return
	}
	for _, rawURL := range s.cookieURLs() {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		for _, cookie := range s.jar.Cookies(parsed) {
			s.redactor.add(cookie.Value)
		}
	}
}
