package jumpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/config"
)

const (
	testUsername  = "alice"
	testPassword  = "s3cr3t-Passw0rd"
	testBearer    = "bearer-token-abc123"
	testCSRF      = "csrf-token-abc123"
	testSessionID = "session-id-abc123"
)

// requestRecord captures one request received by a fake server.
type requestRecord struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
	form   url.Values
}

// fakeServer is an httptest server that records every request before handing
// it to the test handler.
type fakeServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []requestRecord
}

// newFakeServer starts a fake JumpServer for the duration of the test.
func newFakeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, rec requestRecord)) *fakeServer {
	t.Helper()
	f := &fakeServer{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "failed to read body", http.StatusInternalServerError)
			return
		}
		rec := requestRecord{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			header: r.Header.Clone(),
			body:   body,
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			if form, parseErr := url.ParseQuery(string(body)); parseErr == nil {
				rec.form = form
			}
		}
		f.mu.Lock()
		f.requests = append(f.requests, rec)
		f.mu.Unlock()
		// Restore the body for the test handler.
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler(w, r, rec)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// records returns a copy of every recorded request.
func (f *fakeServer) records() []requestRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]requestRecord, len(f.requests))
	copy(out, f.requests)
	return out
}

// requestsTo filters recorded requests by method and exact path.
func (f *fakeServer) requestsTo(method, path string) []requestRecord {
	var out []requestRecord
	for _, rec := range f.records() {
		if rec.method == method && rec.path == path {
			out = append(out, rec)
		}
	}
	return out
}

// baseURL returns the fake server's base URL.
func (f *fakeServer) baseURL() string { return f.server.URL }

// testConfig builds a config.Server pointing at host with fake credentials.
func testConfig(host, otpSecret string) config.Server {
	return config.Server{
		Name:      "test",
		Host:      host,
		Username:  testUsername,
		Password:  testPassword,
		OTPSecret: otpSecret,
	}
}

// assetJSON builds an asset payload for fake list/detail responses.
func assetJSON(id, name, address string, platform, assetType any) map[string]any {
	asset := map[string]any{
		"id":      id,
		"name":    name,
		"address": address,
		"org_id":  "org-1",
	}
	if platform != nil {
		asset["platform"] = platform
	}
	if assetType != nil {
		asset["type"] = assetType
	}
	return asset
}

// writeJSON writes a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// setCSRFCookie seeds the CSRF cookie used by the fake form login.
func setCSRFCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: testCSRF, Path: "/"})
}

// setSessionCookie seeds the KoKo session cookie used by the fake login.
func setSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: testSessionID, Path: "/"})
}

// authHandler returns a handler implementing the default successful dual
// login (API token + csrf-seeded form login). Requests outside the auth flow
// are passed to next.
func authHandler(t *testing.T, next func(w http.ResponseWriter, r *http.Request, rec requestRecord)) func(http.ResponseWriter, *http.Request, requestRecord) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			if auth := rec.header.Get("Authorization"); auth != "" {
				t.Errorf("API login must not carry Authorization, got %q", auth)
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
			setCSRFCookie(w)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
			if got := rec.form.Get("csrfmiddlewaretoken"); got != testCSRF {
				http.Error(w, "csrf failure", http.StatusForbidden)
				return
			}
			setSessionCookie(w)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>ok</html>"))
		default:
			if next == nil {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			next(w, r, rec)
		}
	}
}

// loginWithServer logs in through the exported Login against a fake server
// using the default successful auth endpoints plus next for other routes.
func loginWithServer(t *testing.T, otpSecret string, next func(w http.ResponseWriter, r *http.Request, rec requestRecord)) (*fakeServer, Session) {
	t.Helper()
	f := newFakeServer(t, authHandler(t, next))
	sess, err := Login(context.Background(), testConfig(f.baseURL(), otpSecret), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	return f, sess
}

// sleepRecorder records retry backoff delays without actually sleeping.
type sleepRecorder struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (r *sleepRecorder) record(delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delays = append(r.delays, delay)
}

func (r *sleepRecorder) values() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Duration, len(r.delays))
	copy(out, r.delays)
	return out
}

// instantDeps returns login dependencies whose sleep is instant and recorded.
func instantDeps(recorder *sleepRecorder) loginDeps {
	return loginDeps{
		sleep: func(_ context.Context, delay time.Duration) error {
			if recorder != nil {
				recorder.record(delay)
			}
			return nil
		},
		now: time.Now,
	}
}

// decodeJSON unmarshals data into T.
func decodeJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(data), err)
	}
	return out
}

// assertSecretFree fails when err's text contains any of secrets.
func assertSecretFree(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks secret %q: %s", secret, err.Error())
		}
	}
}

// assertAuthError asserts err is a secret-safe *AuthError with the given
// status (use status < 0 to skip) and substring.
func assertAuthError(t *testing.T, err error, status int, contains string) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected *AuthError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrAuth) {
		t.Errorf("errors.Is(err, ErrAuth) = false for %v", err)
	}
	if errors.Is(err, ErrAPI) {
		t.Errorf("auth error must not match ErrAPI: %v", err)
	}
	if status >= 0 && authErr.StatusCode != status {
		t.Errorf("AuthError.StatusCode = %d, want %d", authErr.StatusCode, status)
	}
	if contains != "" && !strings.Contains(err.Error(), contains) {
		t.Errorf("error %q does not contain %q", err.Error(), contains)
	}
	return authErr
}

// assertAPIError asserts err is a secret-safe *APIError with the given status
// (use status < 0 to skip) and substring.
func assertAPIError(t *testing.T, err error, status int, contains string) *APIError {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrAPI) {
		t.Errorf("errors.Is(err, ErrAPI) = false for %v", err)
	}
	if errors.Is(err, ErrAuth) {
		t.Errorf("API error must not match ErrAuth: %v", err)
	}
	if status >= 0 && apiErr.StatusCode != status {
		t.Errorf("APIError.StatusCode = %d, want %d", apiErr.StatusCode, status)
	}
	if contains != "" && !strings.Contains(err.Error(), contains) {
		t.Errorf("error %q does not contain %q", err.Error(), contains)
	}
	return apiErr
}
