package jumpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
	"github.com/GCS-ZHN/jms-cli/internal/config"
)

const (
	// defaultRequestTimeout is the per-attempt HTTP timeout, matching the
	// Python HTTP_TIMEOUT of 15 seconds.
	defaultRequestTimeout = 15 * time.Second
	// defaultMaxRetries is the number of retries after the first attempt:
	// urllib3 Retry(total=3) makes at most four attempts.
	defaultMaxRetries = 3
	// defaultRetryBaseDelay is urllib3's backoff_factor of 0.5 seconds.
	defaultRetryBaseDelay = 500 * time.Millisecond
	// pageSize is the number of items requested per paginated page, matching
	// the Python api_get_all default of 100.
	pageSize = 100
)

// rawRequest is one logical HTTP request. body is buffered so it can be
// replayed on retries, including for POST.
type rawRequest struct {
	method string
	url    string
	header http.Header
	body   []byte
}

// rawResponse is a fully-read HTTP response. Reading the body inside the
// attempt keeps the per-attempt timeout and cancellation semantics
// predictable and mirrors the Python reference, which always consumes the
// body before classifying a response.
type rawResponse struct {
	status int
	header http.Header
	body   []byte
}

// permanentError marks a transport error that retrying cannot fix (for
// example an unparseable URL).
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// bodyReadError marks a failure while consuming a response body. Like
// requests/urllib3, such failures are not retried: the server already
// produced a response, and replaying a non-idempotent request could
// duplicate visible effects (login or token creation).
type bodyReadError struct{ err error }

func (e *bodyReadError) Error() string { return e.err.Error() }
func (e *bodyReadError) Unwrap() error { return e.err }

// httpTransport sends requests with the retry policy of the Python REST
// client: up to three retries (four attempts total) for transport failures,
// timeouts, and HTTP 502/503/504 responses, for every method including POST.
type httpTransport struct {
	client    *http.Client
	timeout   time.Duration
	retries   int
	retryBase time.Duration
	sleep     func(ctx context.Context, delay time.Duration) error
}

// do sends r, retrying retryable transport failures and 502/503/504
// responses. The final response is returned even if its status is retryable
// once the retry budget is exhausted (raise_on_status=False).
func (t *httpTransport) do(ctx context.Context, r rawRequest) (*rawResponse, error) {
	for attempt := 0; attempt <= t.retries; attempt++ {
		if attempt > 0 {
			if err := t.sleep(ctx, retryBackoff(t.retryBase, attempt)); err != nil {
				return nil, err
			}
		}
		resp, err := t.attempt(ctx, r)
		if err != nil {
			// A canceled/expired parent context is final; do not retry.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !isRetryableTransportError(err) || attempt == t.retries {
				return nil, err
			}
			continue
		}
		if isRetryableStatus(resp.status) && attempt < t.retries {
			// The body was already consumed inside attempt, so the
			// connection can be reused for the next try.
			continue
		}
		return resp, nil
	}
	// Unreachable: the loop either returns or exhausts the retry budget.
	return nil, &permanentError{err: errors.New("jumpserver: retry loop exhausted without a result")}
}

// attempt performs one HTTP attempt under a fresh per-attempt timeout derived
// from ctx, and reads the response body before releasing the timeout.
func (t *httpTransport) attempt(ctx context.Context, r rawRequest) (*rawResponse, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	var body io.Reader
	if len(r.body) > 0 {
		body = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(attemptCtx, r.method, r.url, body)
	if err != nil {
		return nil, &permanentError{err: err}
	}
	for key, values := range r.header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, &bodyReadError{err: readErr}
	}
	if closeErr != nil {
		return nil, &bodyReadError{err: closeErr}
	}
	return &rawResponse{status: resp.StatusCode, header: resp.Header, body: data}, nil
}

// isRetryableStatus reports whether status is in the Python retry
// status_forcelist [502, 503, 504].
func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// isRetryableTransportError reports whether err is a transport failure worth
// retrying. TLS certificate verification failures and URL construction
// failures are deterministic and are not retried; body read failures are
// handled by the caller as non-retryable.
func isRetryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	var permanent *permanentError
	if errors.As(err, &permanent) {
		return false
	}
	var bodyErr *bodyReadError
	if errors.As(err, &bodyErr) {
		return false
	}
	var certVerifyErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalidErr x509.CertificateInvalidError
	if errors.As(err, &certVerifyErr) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &certInvalidErr) {
		return false
	}
	return true
}

// retryBackoff returns the delay before retry number retry (1-based). It
// mirrors the Python backoff comment "0s, 0.5s, 1s": no delay before the
// first retry, then base, then 2*base.
func retryBackoff(base time.Duration, retry int) time.Duration {
	if base <= 0 || retry <= 1 {
		return 0
	}
	shift := retry - 2
	if shift > 10 {
		shift = 10
	}
	return base << uint(shift)
}

// sleepContext waits for delay or until ctx is done, whichever comes first.
func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// session is the concrete Session returned by Login. Its methods are safe for
// concurrent use. Authentication material can be refreshed, so reads and
// mutations are synchronized; API calls never hold the mutation lock while
// waiting for the server.
type session struct {
	baseURL   string
	jar       http.CookieJar
	transport *httpTransport

	mu               sync.RWMutex
	authMu           sync.Mutex
	bearerToken      string
	bearerExpiresAt  time.Time
	csrfToken        string
	sessionID        string
	sessionExpiresAt time.Time
	redactor         *redactor

	credentials    config.Server
	loginOpts      LoginOptions
	deps           loginDeps
	authObserver   AuthObserver
	cacheEligible  bool
	autoRefresh    bool
	cache          *authcache.Store
	cacheIdentity  string
	cacheEpoch     string
	revision       string
	cookieRevision string
}

// Ensure the concrete session satisfies the lead-owned Session contract.
var _ Session = (*session)(nil)

// BaseURL returns the normalized server URL.
func (s *session) BaseURL() string { return s.baseURL }

// SessionID returns the jms_sessionid cookie value required by KoKo.
func (s *session) SessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionID
}

// apiHeaders builds the headers carried by authenticated REST calls:
// Content-Type, Bearer token and CSRF token (when established), matching the
// Python RESTClient._api_headers property.
func (s *session) apiHeaders() http.Header {
	return apiHeadersFor(s.currentAuth())
}

func apiHeadersFor(auth authState) http.Header {
	header := make(http.Header, 3)
	header.Set("Content-Type", "application/json")
	if auth.bearer != "" {
		header.Set("Authorization", "Bearer "+auth.bearer)
	}
	if auth.csrf != "" {
		header.Set("X-CSRFToken", auth.csrf)
	}
	return header
}

// apiCall sends an authenticated REST request and parses its JSON response.
//
// Error classification mirrors the Python RESTClient:
//   - HTTP 401 returns *AuthError after one cache-enabled authentication
//     refresh and retry; recognized 403 authentication codes use the same
//     bounded recovery but retain their existing non-401 error classification.
//   - Any other non-2xx response returns *APIError carrying StatusCode.
//   - A transport failure (including context cancellation or timeout)
//     returns *APIError with StatusCode 0.
//   - A non-JSON 2xx body returns *APIError with StatusCode set.
//   - 204 or an empty body returns an empty JSON object.
func (s *session) apiCall(ctx context.Context, method, path string, query url.Values, payload any) (any, int, error) {
	requestURL := s.baseURL + path
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}
	var body []byte
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, &APIError{
				Method:     method,
				Path:       path,
				StatusCode: 0,
				Message:    fmt.Sprintf("API %s %s failed: could not encode request body", method, path),
				Err:        err,
			}
		}
		body = encoded
	}
	for attempt := 0; attempt < 2; attempt++ {
		auth := s.currentAuth()
		resp, err := s.transport.do(ctx, rawRequest{
			method: method,
			url:    requestURL,
			header: apiHeadersFor(auth),
			body:   body,
		})
		if err != nil {
			text := truncateRunes(s.redactor.sanitize(err.Error()), errorTextLimit)
			return nil, 0, &APIError{
				Method:     method,
				Path:       path,
				StatusCode: 0,
				Message:    fmt.Sprintf("API %s %s failed: %s", method, path, text),
				Err:        err,
			}
		}
		if apiAuthRejected(resp) && attempt == 0 && s.autoRefresh {
			// Only an explicit server authentication rejection is recoverable.
			// Transport failures and ambiguous responses never arrive here.
			// Recovery is also attempted when this request raced another
			// goroutine's refresh and saw an empty Bearer: recoverBearer waits
			// on authMu and adopts the replacement when one is installed.
			if err := s.recoverBearer(ctx, auth.bearer); err != nil {
				return nil, resp.status, err
			}
			continue
		}
		return s.decodeAPICall(method, path, resp)
	}
	return nil, 0, &APIError{
		Method: method,
		Path:   path,
		Message: fmt.Sprintf(
			"API %s %s failed: authentication retry exhausted", method, path,
		),
	}
}

// apiAuthRejected reports an explicit API authentication rejection. Besides
// 401, some JumpServer versions use a 403 with a recognized authentication
// code or detail. CSRF failures and ordinary permission errors are excluded.
func apiAuthRejected(resp *rawResponse) bool {
	if resp == nil {
		return false
	}
	if resp.status == http.StatusUnauthorized {
		return true
	}
	if resp.status != http.StatusForbidden {
		return false
	}
	var payload map[string]any
	if json.Unmarshal(resp.body, &payload) != nil {
		return false
	}
	for _, field := range []string{"code", "error"} {
		switch payload[field] {
		case "not_authenticated", "authentication_failed", "invalid_token", "token_expired",
			"token_not_valid", "token_revoked":
			return true
		}
	}
	detail, _ := payload["detail"].(string)
	detail = strings.TrimRight(strings.ToLower(strings.TrimSpace(detail)), ".")
	if strings.Contains(detail, "csrf") {
		return false
	}
	switch detail {
	case "authentication credentials were not provided", "invalid token",
		"token has expired", "token expired":
		return true
	default:
		return false
	}
}

func (s *session) decodeAPICall(method, path string, resp *rawResponse) (any, int, error) {
	switch {
	case resp.status == http.StatusUnauthorized:
		snippet := s.redactor.snippet(resp.body, snippetLimit)
		return nil, resp.status, &AuthError{
			Op:         fmt.Sprintf("API %s %s", method, path),
			StatusCode: resp.status,
			Message: fmt.Sprintf(
				"API %s %s unauthorized (HTTP %d): %s",
				method, path, resp.status, snippet,
			),
		}
	case resp.status < 200 || resp.status >= 300:
		snippet := s.redactor.snippet(resp.body, snippetLimit)
		return nil, resp.status, &APIError{
			Method:       method,
			Path:         path,
			StatusCode:   resp.status,
			AuthRejected: apiAuthRejected(resp),
			Message: fmt.Sprintf(
				"API %s %s failed (HTTP %d): %s",
				method, path, resp.status, snippet,
			),
		}
	case resp.status == http.StatusNoContent || len(resp.body) == 0:
		return map[string]any{}, resp.status, nil
	}
	var data any
	if err := json.Unmarshal(resp.body, &data); err != nil {
		snippet := s.redactor.snippet(resp.body, snippetLimit)
		return nil, resp.status, &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.status,
			Message: fmt.Sprintf(
				"API %s %s: invalid JSON response (HTTP %d): %s",
				method, path, resp.status, snippet,
			),
			Err: err,
		}
	}
	return data, resp.status, nil
}

// walkPages iterates every item of a JumpServer list endpoint, fetching pages
// lazily with limit/offset until count is reached or emit asks to stop.
// Returning false from emit stops pagination immediately without fetching any
// further page. A bare JSON array response (pagination disabled server-side)
// is emitted as a single page.
func (s *session) walkPages(ctx context.Context, path string, query url.Values, emit func(map[string]any) bool) error {
	offset := 0
	for {
		// Fresh map per page: callers may retain query, and limit/offset are
		// managed by the iterator.
		pageQuery := make(url.Values, len(query)+2)
		for key, values := range query {
			copied := make([]string, len(values))
			copy(copied, values)
			pageQuery[key] = copied
		}
		pageQuery.Set("limit", strconv.Itoa(pageSize))
		pageQuery.Set("offset", strconv.Itoa(offset))

		data, status, err := s.apiCall(ctx, http.MethodGet, path, pageQuery, nil)
		if err != nil {
			return err
		}
		switch page := data.(type) {
		case []any:
			for _, item := range page {
				object, ok := item.(map[string]any)
				if !ok {
					return unexpectedAssetResponse(path, status, "entry is not a JSON object")
				}
				if !emit(object) {
					return nil
				}
			}
			return nil
		case map[string]any:
			rawResults, exists := page["results"]
			if !exists || rawResults == nil {
				return nil
			}
			results, ok := rawResults.([]any)
			if !ok {
				return unexpectedAssetResponse(path, status, "results is not a JSON array")
			}
			if len(results) == 0 {
				return nil
			}
			for _, item := range results {
				object, ok := item.(map[string]any)
				if !ok {
					return unexpectedAssetResponse(path, status, "entry is not a JSON object")
				}
				if !emit(object) {
					return nil
				}
			}
			offset += len(results)
			// Python: data.get("count", offset) after offset has been
			// incremented; a missing count therefore ends after one page.
			count := offset
			if parsed, ok := jsonInt(page["count"]); ok {
				count = parsed
			}
			if offset >= count {
				return nil
			}
		default:
			return unexpectedAssetResponse(path, status, "response is not a JSON object or array")
		}
	}
}

// unexpectedAssetResponse builds an *APIError for a well-formed JSON payload
// with an unexpected shape.
func unexpectedAssetResponse(path string, status int, detail string) error {
	return &APIError{
		Method:     http.MethodGet,
		Path:       path,
		StatusCode: status,
		Message:    fmt.Sprintf("API GET %s: unexpected response shape: %s", path, detail),
	}
}

// jsonInt converts a decoded JSON number to int.
func jsonInt(v any) (int, bool) {
	switch value := v.(type) {
	case float64:
		return int(value), true
	case int:
		return value, true
	case int64:
		return int(value), true
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}
