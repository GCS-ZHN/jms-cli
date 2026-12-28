package jumpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// faultyTransport wraps a real RoundTripper and fails the first N requests
// for selected "METHOD /path" keys before delegating.
type faultyTransport struct {
	base     http.RoundTripper
	mu       sync.Mutex
	calls    map[string]int
	failures map[string]int
	failErr  error
}

func newFaultyTransport(failures map[string]int, failErr error) *faultyTransport {
	return &faultyTransport{
		base:     http.DefaultTransport,
		calls:    make(map[string]int),
		failures: failures,
		failErr:  failErr,
	}
}

func (f *faultyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.Method + " " + req.URL.Path
	f.mu.Lock()
	f.calls[key]++
	remaining := f.failures[key]
	if remaining > 0 {
		f.failures[key] = remaining - 1
	}
	f.mu.Unlock()
	if remaining > 0 {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, f.failErr
	}
	return f.base.RoundTrip(req)
}

func (f *faultyTransport) count(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method+" "+path]
}

// bodyFailTransport returns a 200 response whose body fails while reading for
// requests matching method/path, delegating everything else.
type bodyFailTransport struct {
	base   http.RoundTripper
	method string
	path   string
	mu     sync.Mutex
	calls  int
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("body read failed") }

func (f *bodyFailTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == f.method && req.URL.Path == f.path {
		f.mu.Lock()
		f.calls++
		f.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(failingReader{}),
			Request:    req,
		}, nil
	}
	return f.base.RoundTrip(req)
}

func (f *bodyFailTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestRetryOn503ThenSuccess(t *testing.T) {
	recorder := &sleepRecorder{}
	var f *fakeServer
	f = newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			if n := len(f.requestsTo(http.MethodGet, assetsPath)); n <= 2 {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "try later"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"count":   1,
				"results": []any{assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")},
			})
			return
		}
		http.NotFound(w, r)
	}))
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	assets, err := sess.ListAssets(context.Background(), "", 5)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != "uuid-1" {
		t.Errorf("assets = %+v, want one asset uuid-1", assets)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 3 {
		t.Errorf("asset requests = %d, want 3 (initial + 2 retries)", n)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond})
}

func TestRetryExhaustedOn503(t *testing.T) {
	recorder := &sleepRecorder{}
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "down"})
			return
		}
		http.NotFound(w, r)
	}))
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ListAssets(context.Background(), "", 5)
	assertAPIError(t, err, http.StatusServiceUnavailable,
		"API GET "+assetsPath+" failed (HTTP 503)")
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 4 {
		t.Errorf("asset requests = %d, want 4 (initial + 3 retries)", n)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
}

func TestRetryForEveryForcelistedStatus(t *testing.T) {
	for _, status := range []int{
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			recorder := &sleepRecorder{}
			var f *fakeServer
			f = newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				if r.Method != http.MethodGet || r.URL.Path != assetsPath {
					http.NotFound(w, r)
					return
				}
				if n := len(f.requestsTo(http.MethodGet, assetsPath)); n == 1 {
					writeJSON(w, status, map[string]any{"detail": "transient"})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
			}))
			sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
			if err != nil {
				t.Fatalf("Login: %v", err)
			}
			if _, err := sess.ListAssets(context.Background(), "", 5); err != nil {
				t.Fatalf("ListAssets after one %d: %v", status, err)
			}
			if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 2 {
				t.Errorf("asset requests = %d, want 2", n)
			}
			assertDelays(t, recorder.values(), []time.Duration{0})
		})
	}
}

func TestRetryOnConnectionFailureThenSuccess(t *testing.T) {
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
			return
		}
		http.NotFound(w, r)
	}))
	connErr := errors.New("dial tcp: connection refused")
	faults := newFaultyTransport(map[string]int{
		http.MethodGet + " " + assetsPath: 2,
	}, connErr)
	recorder := &sleepRecorder{}
	opts := LoginOptions{DisableAuthCache: true, HTTPClient: &http.Client{Transport: faults}}
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := sess.ListAssets(context.Background(), "", 5); err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if got := faults.count(http.MethodGet, assetsPath); got != 3 {
		t.Errorf("asset transport attempts = %d, want 3", got)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond})
}

func TestConnectionFailureExhausted(t *testing.T) {
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		http.NotFound(w, r)
	}))
	connErr := errors.New("dial tcp: connection refused")
	faults := newFaultyTransport(map[string]int{
		http.MethodGet + " " + assetsPath: 100,
	}, connErr)
	recorder := &sleepRecorder{}
	opts := LoginOptions{DisableAuthCache: true, HTTPClient: &http.Client{Transport: faults}}
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ListAssets(context.Background(), "", 5)
	apiErr := assertAPIError(t, err, 0, "API GET "+assetsPath+" failed")
	if apiErr.Method != http.MethodGet || apiErr.Path != assetsPath {
		t.Errorf("APIError method/path = %s %s", apiErr.Method, apiErr.Path)
	}
	if !errors.Is(err, connErr) {
		t.Errorf("error does not wrap the transport error: %v", err)
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error text missing cause: %q", err.Error())
	}
	if got := faults.count(http.MethodGet, assetsPath); got != 4 {
		t.Errorf("asset transport attempts = %d, want 4", got)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
}

func TestConnectionFailureDuringLogin(t *testing.T) {
	connErr := errors.New("dial tcp: connection refused")
	faults := newFaultyTransport(map[string]int{
		http.MethodPost + " " + authLoginPath: 100,
	}, connErr)
	recorder := &sleepRecorder{}
	opts := LoginOptions{DisableAuthCache: true, HTTPClient: &http.Client{Transport: faults}}
	_, err := loginWithDeps(context.Background(), testConfig("https://jump.example.invalid", ""), opts, instantDeps(recorder))
	assertAuthError(t, err, 0, "Login request failed")
	if !errors.Is(err, connErr) {
		t.Errorf("error does not wrap the transport error: %v", err)
	}
	if got := faults.count(http.MethodPost, authLoginPath); got != 4 {
		t.Errorf("login transport attempts = %d, want 4", got)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
}

func TestNonForcelistedStatusesAreNotRetried(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 422, 500, 501} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				if r.Method == http.MethodGet && r.URL.Path == assetsPath {
					writeJSON(w, status, map[string]any{"detail": "boom"})
					return
				}
				http.NotFound(w, r)
			})
			_, err := sess.ListAssets(context.Background(), "", 5)
			if status == http.StatusUnauthorized {
				assertAuthError(t, err, status, "unauthorized (HTTP 401)")
			} else {
				assertAPIError(t, err, status, fmt.Sprintf("failed (HTTP %d)", status))
			}
			if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
				t.Errorf("asset requests = %d, want 1 (HTTP %d is not retried)", n, status)
			}
		})
	}
}

func Test401MapsToAuthError(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "token expired"})
			return
		}
		http.NotFound(w, r)
	})
	_, err := sess.ListAssets(context.Background(), "", 5)
	authErr := assertAuthError(t, err, http.StatusUnauthorized,
		"API GET "+assetsPath+" unauthorized (HTTP 401)")
	if authErr.Op != "API GET "+assetsPath {
		t.Errorf("AuthError.Op = %q", authErr.Op)
	}
	if !strings.Contains(err.Error(), "token expired") {
		t.Errorf("error text missing body detail: %q", err.Error())
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
		t.Errorf("asset requests = %d, want 1", n)
	}
}

func TestAPIErrorClassification(t *testing.T) {
	t.Run("non-2xx carries status and body", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				writeJSON(w, http.StatusForbidden, map[string]any{"detail": "no permission"})
				return
			}
			http.NotFound(w, r)
		})
		_, err := sess.ListAssets(context.Background(), "", 5)
		apiErr := assertAPIError(t, err, http.StatusForbidden, "API GET "+assetsPath+" failed (HTTP 403)")
		if apiErr.Method != http.MethodGet || apiErr.Path != assetsPath {
			t.Errorf("APIError method/path = %s %s", apiErr.Method, apiErr.Path)
		}
		if !strings.Contains(err.Error(), "no permission") {
			t.Errorf("error text missing body detail: %q", err.Error())
		}
	})

	t.Run("non-JSON 2xx", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html>not json</html>"))
				return
			}
			http.NotFound(w, r)
		})
		_, err := sess.ListAssets(context.Background(), "", 5)
		assertAPIError(t, err, http.StatusOK,
			"API GET "+assetsPath+": invalid JSON response (HTTP 200): <html>not json</html>")
		var syntaxErr *json.SyntaxError
		if !errors.As(err, &syntaxErr) {
			t.Errorf("error does not wrap *json.SyntaxError: %v", err)
		}
	})

	t.Run("empty 200 body is an empty object", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		})
		assets, err := sess.ListAssets(context.Background(), "", 5)
		if err != nil {
			t.Fatalf("ListAssets: %v", err)
		}
		if len(assets) != 0 {
			t.Errorf("assets = %+v, want empty", assets)
		}
	})

	t.Run("204 is an empty object", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.NotFound(w, r)
		})
		assets, err := sess.ListAssets(context.Background(), "", 5)
		if err != nil {
			t.Fatalf("ListAssets: %v", err)
		}
		if len(assets) != 0 {
			t.Errorf("assets = %+v, want empty", assets)
		}
	})

	t.Run("unexpected JSON shape", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				writeJSON(w, http.StatusOK, map[string]any{"results": "not-an-array"})
				return
			}
			http.NotFound(w, r)
		})
		_, err := sess.ListAssets(context.Background(), "", 5)
		assertAPIError(t, err, http.StatusOK, "unexpected response shape")
	})
}

func TestBodyReadFailureIsNotRetried(t *testing.T) {
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		http.NotFound(w, r)
	}))
	bodyFail := &bodyFailTransport{base: http.DefaultTransport, method: http.MethodGet, path: assetsPath}
	opts := LoginOptions{DisableAuthCache: true, HTTPClient: &http.Client{Transport: bodyFail}}
	recorder := &sleepRecorder{}
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ListAssets(context.Background(), "", 5)
	assertAPIError(t, err, 0, "body read failed")
	if got := bodyFail.count(); got != 1 {
		t.Errorf("body-failure attempts = %d, want 1 (body read errors are not retried)", got)
	}
	if delays := recorder.values(); len(delays) != 0 {
		t.Errorf("unexpected retry delays: %v", delays)
	}
}

func TestRetryPostTokenOn503(t *testing.T) {
	recorder := &sleepRecorder{}
	var f *fakeServer
	f = newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			if n := len(f.requestsTo(http.MethodPost, tokenPath)); n == 1 {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "busy"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": "tid", "value": "tval"})
			return
		}
		http.NotFound(w, r)
	}))
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	token, err := sess.CreateConnectionToken(context.Background(), Asset{ID: "a1", Account: "@USER"}, "", "")
	if err != nil {
		t.Fatalf("CreateConnectionToken: %v", err)
	}
	if token.ID != "tid" || token.Value != "tval" {
		t.Errorf("token = %+v", token)
	}
	recs := f.requestsTo(http.MethodPost, tokenPath)
	if len(recs) != 2 {
		t.Fatalf("token requests = %d, want 2", len(recs))
	}
	if string(recs[0].body) != string(recs[1].body) {
		t.Errorf("retried POST body changed: %q vs %q", recs[0].body, recs[1].body)
	}
	assertDelays(t, recorder.values(), []time.Duration{0})
}

func TestTLSVerificationFailureIsNotRetried(t *testing.T) {
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	faults := newFaultyTransport(map[string]int{
		http.MethodGet + " " + assetsPath: 100,
	}, certErr)
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		http.NotFound(w, r)
	}))
	recorder := &sleepRecorder{}
	opts := LoginOptions{DisableAuthCache: true, HTTPClient: &http.Client{Transport: faults}}
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ListAssets(context.Background(), "", 5)
	assertAPIError(t, err, 0, "API GET "+assetsPath+" failed")
	if got := faults.count(http.MethodGet, assetsPath); got != 1 {
		t.Errorf("TLS failure attempts = %d, want 1", got)
	}
	if delays := recorder.values(); len(delays) != 0 {
		t.Errorf("unexpected retry delays: %v", delays)
	}
}

func TestTLSVerificationIsEnforcedByDefault(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"token": "leaked-if-verified"})
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(srv.Close)
	recorder := &sleepRecorder{}
	_, err := loginWithDeps(context.Background(), testConfig(srv.URL, ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
	assertAuthError(t, err, 0, "Login request failed")
	if got := hits.Load(); got != 0 {
		t.Errorf("handler was hit %d times despite untrusted certificate", got)
	}
	if delays := recorder.values(); len(delays) != 0 {
		t.Errorf("TLS verification errors must not be retried, got delays %v", delays)
	}
}

func TestPerRequestTimeoutAPI(t *testing.T) {
	recorder := &sleepRecorder{}
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			<-r.Context().Done()
			return
		}
		http.NotFound(w, r)
	}))
	opts := LoginOptions{DisableAuthCache: true, RequestTimeout: 20 * time.Millisecond}
	sess, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ListAssets(context.Background(), "", 5)
	assertAPIError(t, err, 0, "API GET "+assetsPath+" failed")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 4 {
		t.Errorf("asset requests = %d, want 4 (initial + 3 timeout retries)", n)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
}

func TestAPIRequestContextCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		http.NotFound(w, r)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sess.ListAssets(ctx, "", 5)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("asset request never reached the server")
	}
	cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListAssets did not return after context cancellation")
	}
	assertAPIError(t, err, 0, "API GET "+assetsPath+" failed")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error does not wrap context.Canceled: %v", err)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
		t.Errorf("asset requests = %d, want 1 (canceled context must not retry)", n)
	}
}

func TestCanceledContextBeforeCall(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		t.Errorf("unexpected request with canceled context: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := sess.ListAssets(ctx, "", 5)
	assertAPIError(t, err, 0, "API GET "+assetsPath+" failed")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error does not wrap context.Canceled: %v", err)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 0 {
		t.Errorf("asset requests = %d, want 0", n)
	}
}

func TestAPIRedirectIsFollowed(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == assetsPath:
			http.Redirect(w, r, "/api/v1/moved/", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/moved/":
			writeJSON(w, http.StatusOK, map[string]any{
				"count":   1,
				"results": []any{assetJSON("uuid-9", "moved", "10.0.0.9", "Linux", "linux")},
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	assets, err := sess.ListAssets(context.Background(), "", 5)
	if err != nil {
		t.Fatalf("ListAssets across redirect: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != "uuid-9" {
		t.Errorf("assets = %+v, want moved asset uuid-9", assets)
	}
	moved := f.requestsTo(http.MethodGet, "/api/v1/moved/")
	if len(moved) != 1 {
		t.Fatalf("moved requests = %d, want 1", len(moved))
	}
	if got := moved[0].header.Get("Authorization"); got != "Bearer "+testBearer {
		t.Errorf("Authorization after same-host redirect = %q", got)
	}
}

func TestPostRedirectPreservesMethodAndBody(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == tokenPath:
			http.Redirect(w, r, "/api/v1/token-moved/", http.StatusTemporaryRedirect)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/token-moved/":
			writeJSON(w, http.StatusOK, map[string]any{"id": "tid", "value": "tval"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	token, err := sess.CreateConnectionToken(context.Background(),
		Asset{ID: "asset-1", Account: "@USER"}, "ssh", "web_cli")
	if err != nil {
		t.Fatalf("CreateConnectionToken across 307 redirect: %v", err)
	}
	if token.ID != "tid" || token.Value != "tval" {
		t.Errorf("token = %+v", token)
	}
	first := f.requestsTo(http.MethodPost, tokenPath)
	moved := f.requestsTo(http.MethodPost, "/api/v1/token-moved/")
	if len(first) != 1 || len(moved) != 1 {
		t.Fatalf("requests: first=%d moved=%d, want 1 each", len(first), len(moved))
	}
	if string(first[0].body) != string(moved[0].body) {
		t.Errorf("307 redirect body changed: %q vs %q", first[0].body, moved[0].body)
	}
}

func TestRetryBackoffPolicy(t *testing.T) {
	const base = 500 * time.Millisecond
	cases := []struct {
		retry int
		want  time.Duration
	}{
		{retry: 0, want: 0},
		{retry: 1, want: 0},
		{retry: 2, want: 500 * time.Millisecond},
		{retry: 3, want: time.Second},
		{retry: 4, want: 2 * time.Second},
	}
	for _, tc := range cases {
		if got := retryBackoff(base, tc.retry); got != tc.want {
			t.Errorf("retryBackoff(%v, %d) = %v, want %v", base, tc.retry, got, tc.want)
		}
	}
	if got := retryBackoff(0, 3); got != 0 {
		t.Errorf("retryBackoff with zero base = %v, want 0", got)
	}
}

func TestSessionConcurrentUse(t *testing.T) {
	_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == assetsPath:
			if r.URL.Query().Get("search") != "" {
				writeJSON(w, http.StatusOK, map[string]any{
					"count":   1,
					"results": []any{assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == assetsPath+"uuid-1/":
			writeJSON(w, http.StatusOK, map[string]any{
				"permed_accounts":  []any{map[string]any{"alias": "@USER"}},
				"permed_protocols": []any{map[string]any{"name": "ssh"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == tokenPath:
			writeJSON(w, http.StatusOK, map[string]any{"id": "tid", "value": "tval"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := sess.ListAssets(context.Background(), "", 10); err != nil {
				errCh <- fmt.Errorf("ListAssets: %w", err)
			}
			asset, err := sess.ResolveAsset(context.Background(), "web", "", "")
			if err != nil {
				errCh <- fmt.Errorf("ResolveAsset: %w", err)
				return
			}
			if asset.ID != "uuid-1" || asset.Account != "@USER" || asset.Protocol != "ssh" {
				errCh <- fmt.Errorf("unexpected resolved asset: %+v", asset)
				return
			}
			token, err := sess.CreateConnectionToken(context.Background(), asset, "", "")
			if err != nil {
				errCh <- fmt.Errorf("CreateConnectionToken: %w", err)
				return
			}
			if token.ID != "tid" || token.Value != "tval" {
				errCh <- fmt.Errorf("unexpected token: %+v", token)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
