package jumpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

// serveFormEndpoints handles the standard successful form-login GET/POST.
// It reports whether the request was handled.
func serveFormEndpoints(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
		setCSRFCookie(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html>login</html>"))
		return true
	case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
		setSessionCookie(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html>ok</html>"))
		return true
	}
	return false
}

func TestLoginSuccessPasswordOnly(t *testing.T) {
	f, sess := loginWithServer(t, "", nil)

	if got := sess.SessionID(); got != testSessionID {
		t.Errorf("SessionID() = %q, want %q", got, testSessionID)
	}
	if got := sess.BaseURL(); got != f.baseURL() {
		t.Errorf("BaseURL() = %q, want %q", got, f.baseURL())
	}

	recs := f.records()
	want := []struct{ method, path string }{
		{http.MethodPost, authLoginPath},
		{http.MethodGet, formLoginPath},
		{http.MethodPost, formLoginPath},
	}
	if len(recs) != len(want) {
		t.Fatalf("got %d requests, want %d: %+v", len(recs), len(want), recs)
	}
	for i, w := range want {
		if recs[i].method != w.method || recs[i].path != w.path {
			t.Errorf("request %d = %s %s, want %s %s", i, recs[i].method, recs[i].path, w.method, w.path)
		}
	}

	authRec := f.requestsTo(http.MethodPost, authLoginPath)[0]
	creds := decodeJSON[map[string]string](t, authRec.body)
	if len(creds) != 2 || creds["username"] != testUsername || creds["password"] != testPassword {
		t.Errorf("API login body = %v", creds)
	}
	if got := authRec.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("API login Content-Type = %q, want application/json", got)
	}
	if got := authRec.header.Get("Authorization"); got != "" {
		t.Errorf("API login Authorization = %q, want empty", got)
	}
	if got := authRec.header.Get("X-CSRFToken"); got != "" {
		t.Errorf("API login X-CSRFToken = %q, want empty", got)
	}

	getRec := f.requestsTo(http.MethodGet, formLoginPath)[0]
	if got := getRec.header.Get("Authorization"); got != "" {
		t.Errorf("form GET Authorization = %q, want empty", got)
	}
	if got := getRec.header.Get("X-CSRFToken"); got != "" {
		t.Errorf("form GET X-CSRFToken = %q, want empty", got)
	}

	formRec := f.requestsTo(http.MethodPost, formLoginPath)[0]
	if got := formRec.form.Get("username"); got != testUsername {
		t.Errorf("form username = %q, want %q", got, testUsername)
	}
	if got := formRec.form.Get("password"); got != testPassword {
		t.Errorf("form password mismatch")
	}
	if got := formRec.form.Get("csrfmiddlewaretoken"); got != testCSRF {
		t.Errorf("form csrfmiddlewaretoken = %q, want %q", got, testCSRF)
	}
	if got := formRec.header.Get("Referer"); got != f.baseURL()+formLoginPath {
		t.Errorf("form Referer = %q, want %q", got, f.baseURL()+formLoginPath)
	}
	if got := formRec.header.Get("Content-Type"); !strings.HasPrefix(got, "application/x-www-form-urlencoded") {
		t.Errorf("form Content-Type = %q, want application/x-www-form-urlencoded", got)
	}
	if got := formRec.header.Get("Authorization"); got != "" {
		t.Errorf("form POST Authorization = %q, want empty", got)
	}
	if got := formRec.header.Get("X-CSRFToken"); got != "" {
		t.Errorf("form POST X-CSRFToken = %q, want empty", got)
	}
}

func TestLoginMFAWithTOTPSecret(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	var f *fakeServer
	f = newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n == 1 {
				writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": "tok-mfa"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			writeJSON(w, http.StatusOK, map[string]any{})
		default:
			if !serveFormEndpoints(w, r) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}
	})

	sess, err := Login(context.Background(), testConfig(f.baseURL(), secret), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if sess.SessionID() != testSessionID {
		t.Errorf("SessionID() = %q", sess.SessionID())
	}

	authReqs := f.requestsTo(http.MethodPost, authLoginPath)
	if len(authReqs) != 2 {
		t.Fatalf("auth requests = %d, want 2", len(authReqs))
	}
	challenges := f.requestsTo(http.MethodPost, mfaChallengePath)
	if len(challenges) != 1 {
		t.Fatalf("challenge requests = %d, want 1", len(challenges))
	}
	payload := decodeJSON[map[string]string](t, challenges[0].body)
	if payload["type"] != "otp" {
		t.Errorf("challenge type = %q, want otp", payload["type"])
	}
	if len(payload["code"]) != 6 || !totp.Validate(payload["code"], secret) {
		t.Errorf("challenge code %q is not a valid TOTP for the configured secret", payload["code"])
	}
	if got := challenges[0].header.Get("Authorization"); got != "" {
		t.Errorf("challenge Authorization = %q, want empty", got)
	}

	// Initial auth, challenge, retried auth, then form login.
	recs := f.records()
	if len(recs) != 5 {
		t.Fatalf("got %d requests, want 5", len(recs))
	}
	wantPaths := []string{authLoginPath, mfaChallengePath, authLoginPath, formLoginPath, formLoginPath}
	for i, want := range wantPaths {
		if recs[i].path != want {
			t.Errorf("request %d path = %s, want %s", i, recs[i].path, want)
		}
	}
}

func TestLoginMFAWithPromptErrorField(t *testing.T) {
	var providerCalls atomic.Int32
	ctxSeen := make(chan context.Context, 1)
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(ctx context.Context) (string, error) {
			providerCalls.Add(1)
			ctxSeen <- ctx
			return "654321", nil
		},
	}
	var f *fakeServer
	f = newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n == 1 {
				// Different JumpServer versions use the error field.
				writeJSON(w, http.StatusOK, map[string]any{"error": "mfa_required"})
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": "tok-prompt"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			writeJSON(w, http.StatusOK, map[string]any{"detail": "ignored"})
		default:
			if !serveFormEndpoints(w, r) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}
	})

	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if sess.SessionID() != testSessionID {
		t.Errorf("SessionID() = %q", sess.SessionID())
	}
	if got := providerCalls.Load(); got != 1 {
		t.Errorf("MFA provider calls = %d, want 1", got)
	}
	select {
	case gotCtx := <-ctxSeen:
		if gotCtx == nil {
			t.Error("MFA provider received a nil context")
		}
	default:
		t.Error("MFA provider did not receive a context")
	}
	challenges := f.requestsTo(http.MethodPost, mfaChallengePath)
	if len(challenges) != 1 {
		t.Fatalf("challenge requests = %d, want 1", len(challenges))
	}
	payload := decodeJSON[map[string]string](t, challenges[0].body)
	if payload["type"] != "otp" || payload["code"] != "654321" {
		t.Errorf("challenge payload = %v, want type=otp code=654321", payload)
	}
	if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n != 2 {
		t.Errorf("auth requests = %d, want 2", n)
	}
}

func TestLoginMFASecretPreferredOverProvider(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	var providerCalls atomic.Int32
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(context.Context) (string, error) {
			providerCalls.Add(1)
			return "000000", nil
		},
	}
	var f *fakeServer
	f = newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n == 1 {
				writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": "tok-secret"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			writeJSON(w, http.StatusOK, map[string]any{})
		default:
			if !serveFormEndpoints(w, r) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}
	})

	if _, err := Login(context.Background(), testConfig(f.baseURL(), secret), opts); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got := providerCalls.Load(); got != 0 {
		t.Errorf("MFA provider calls = %d, want 0 when otp_secret is configured", got)
	}
	challenges := f.requestsTo(http.MethodPost, mfaChallengePath)
	if len(challenges) != 1 {
		t.Fatalf("challenge requests = %d, want 1", len(challenges))
	}
	payload := decodeJSON[map[string]string](t, challenges[0].body)
	if !totp.Validate(payload["code"], secret) {
		t.Errorf("challenge code %q was not generated from the configured TOTP secret", payload["code"])
	}
}

func TestLoginMFARequiredWithoutSecretOrProvider(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
			return
		}
		t.Errorf("unexpected request after MFARequired: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if sess != nil {
		t.Error("Login returned a non-nil Session on error")
	}
	var mfaErr *MFARequiredError
	if !errors.As(err, &mfaErr) {
		t.Fatalf("expected *MFARequiredError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrMFARequired) || !errors.Is(err, ErrAuth) {
		t.Errorf("MFARequiredError should match both ErrMFARequired and ErrAuth: %v", err)
	}
	if errors.Is(err, ErrAPI) {
		t.Errorf("MFARequiredError must not match ErrAPI: %v", err)
	}
	if !strings.Contains(err.Error(), "MFA required but no otp_secret configured") {
		t.Errorf("unexpected message: %v", err)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1 (no challenge, no form login)", n)
	}
}

func TestLoginMFAEmptyProviderCode(t *testing.T) {
	var providerCalls atomic.Int32
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(context.Context) (string, error) {
			providerCalls.Add(1)
			return "", nil
		},
	}
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
			return
		}
		t.Errorf("unexpected request after empty MFA code: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
	var mfaErr *MFARequiredError
	if !errors.As(err, &mfaErr) {
		t.Fatalf("expected *MFARequiredError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "no verification code provided") {
		t.Errorf("unexpected message: %v", err)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Errorf("MFA provider calls = %d, want 1", got)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1 (no challenge sent)", n)
	}
}

func TestLoginMFAProviderErrorPropagates(t *testing.T) {
	providerErr := errors.New("prompt aborted")
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(context.Context) (string, error) {
			return "", providerErr
		},
	}
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
			return
		}
		t.Errorf("unexpected request after provider error: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
	if !errors.Is(err, providerErr) {
		t.Fatalf("error does not wrap provider error: %v", err)
	}
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrMFARequired) {
		t.Errorf("provider error should not be classified as an auth failure: %v", err)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

func TestLoginMFAChallengeRejected(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "otp code invalid"})
		default:
			t.Errorf("unexpected request after rejected MFA: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), secret), LoginOptions{DisableAuthCache: true})
	authErr := assertAuthError(t, err, http.StatusBadRequest, "MFA failed: otp code invalid")
	if authErr.Op != "MFA" {
		t.Errorf("AuthError.Op = %q, want MFA", authErr.Op)
	}
	if errors.Is(err, ErrMFARequired) {
		t.Errorf("rejected challenge must not match ErrMFARequired: %v", err)
	}
	if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n != 1 {
		t.Errorf("auth requests = %d, want 1 (no retry after failed challenge)", n)
	}
	if n := len(f.requestsTo(http.MethodPost, formLoginPath)); n != 0 {
		t.Errorf("form login requests = %d, want 0", n)
	}
	if n := len(f.records()); n != 2 {
		t.Errorf("total requests = %d, want 2", n)
	}
}

func TestLoginMFAChallengeRejectsNonJSON(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<html>gateway down</html>"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), secret), LoginOptions{DisableAuthCache: true})
	assertAuthError(t, err, http.StatusBadRequest, "MFA: invalid JSON response (HTTP 400)")
}

func TestLoginMFARequiredOnlyOnHTTP200(t *testing.T) {
	var providerCalls atomic.Int32
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(context.Context) (string, error) {
			providerCalls.Add(1)
			return "654321", nil
		},
	}
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			// HTTP 201 is not treated as MFA by the Python reference.
			writeJSON(w, http.StatusCreated, map[string]any{"code": "mfa_required"})
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
	assertAuthError(t, err, http.StatusCreated, "API login failed")
	if got := providerCalls.Load(); got != 0 {
		t.Errorf("MFA provider calls = %d, want 0 for HTTP 201", got)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "username or password error"})
			return
		}
		t.Errorf("unexpected request after failed API login: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	assertAuthError(t, err, http.StatusBadRequest, "API login failed: username or password error")
	if errors.Is(err, ErrMFARequired) {
		t.Errorf("wrong password must not match ErrMFARequired: %v", err)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1 (no form login after API failure)", n)
	}
}

func TestLoginDetailPreferredOverMsg(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"detail": "bad credentials",
				"msg":    "ignored",
			})
			return
		}
		http.NotFound(w, r)
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	assertAuthError(t, err, http.StatusBadRequest, "API login failed: bad credentials")
}

func TestLoginInvalidJSONResponse(t *testing.T) {
	t.Run("http 200 is not retried", func(t *testing.T) {
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>captive portal</html>"))
		})
		_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
		assertAuthError(t, err, http.StatusOK, "API login: invalid JSON response (HTTP 200): <html>captive portal</html>")
		if n := len(f.records()); n != 1 {
			t.Errorf("requests = %d, want 1", n)
		}
	})

	t.Run("http 502 is retried then wrapped", func(t *testing.T) {
		recorder := &sleepRecorder{}
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>Bad Gateway</html>"))
		})
		_, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true}, instantDeps(recorder))
		var syntaxErr *json.SyntaxError
		assertAuthError(t, err, http.StatusBadGateway, "API login: invalid JSON response (HTTP 502)")
		if !errors.As(err, &syntaxErr) {
			t.Errorf("error does not wrap *json.SyntaxError: %v", err)
		}
		if n := len(f.records()); n != 4 {
			t.Errorf("requests = %d, want 4 (initial + 3 retries)", n)
		}
		assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
	})
}

func TestLoginMFARetryOnlyOnce(t *testing.T) {
	var providerCalls atomic.Int32
	opts := LoginOptions{
		DisableAuthCache: true,
		MFA: func(context.Context) (string, error) {
			providerCalls.Add(1)
			return "654321", nil
		},
	}
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			// The server keeps demanding MFA even after the challenge.
			writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
		case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
			writeJSON(w, http.StatusOK, map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
	assertAuthError(t, err, http.StatusOK, "API login failed")
	if errors.Is(err, ErrMFARequired) {
		t.Errorf("second MFA demand is reported as API login failure, not MFARequired: %v", err)
	}
	if n := len(f.requestsTo(http.MethodPost, authLoginPath)); n != 2 {
		t.Errorf("auth requests = %d, want 2 (initial + exactly one retry)", n)
	}
	if n := len(f.requestsTo(http.MethodPost, mfaChallengePath)); n != 1 {
		t.Errorf("challenge requests = %d, want 1", n)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Errorf("MFA provider calls = %d, want 1", got)
	}
	if n := len(f.requestsTo(http.MethodGet, formLoginPath)); n != 0 {
		t.Errorf("form login requests = %d, want 0", n)
	}
}

func TestSessionsDoNotShareAuthState(t *testing.T) {
	newServer := func(token, csrf, sessionID string) *fakeServer {
		return newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
				writeJSON(w, http.StatusCreated, map[string]any{"token": token})
			case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
				http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: csrf, Path: "/"})
				_, _ = w.Write([]byte("<html>login</html>"))
			case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
				if got := rec.form.Get("csrfmiddlewaretoken"); got != csrf {
					http.Error(w, "csrf failure", http.StatusForbidden)
					return
				}
				http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: sessionID, Path: "/"})
				_, _ = w.Write([]byte("<html>ok</html>"))
			case r.Method == http.MethodGet && r.URL.Path == assetsPath:
				writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		})
	}
	fA := newServer("bearer-A", "csrf-A", "sid-A")
	fB := newServer("bearer-B", "csrf-B", "sid-B")
	sessA, err := Login(context.Background(), testConfig(fA.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login A: %v", err)
	}
	sessB, err := Login(context.Background(), testConfig(fB.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login B: %v", err)
	}
	if sessA.SessionID() != "sid-A" || sessB.SessionID() != "sid-B" {
		t.Errorf("session IDs = %q / %q, want sid-A / sid-B", sessA.SessionID(), sessB.SessionID())
	}
	if _, err := sessA.ListAssets(context.Background(), "", 5); err != nil {
		t.Fatalf("ListAssets A: %v", err)
	}
	if _, err := sessB.ListAssets(context.Background(), "", 5); err != nil {
		t.Fatalf("ListAssets B: %v", err)
	}
	for _, tc := range []struct {
		name   string
		rec    requestRecord
		bearer string
		csrf   string
		sid    string
		other  []string
	}{
		{name: "A", rec: fA.requestsTo(http.MethodGet, assetsPath)[0], bearer: "bearer-A", csrf: "csrf-A", sid: "sid-A", other: []string{"bearer-B", "csrf-B", "sid-B"}},
		{name: "B", rec: fB.requestsTo(http.MethodGet, assetsPath)[0], bearer: "bearer-B", csrf: "csrf-B", sid: "sid-B", other: []string{"bearer-A", "csrf-A", "sid-A"}},
	} {
		if got := tc.rec.header.Get("Authorization"); got != "Bearer "+tc.bearer {
			t.Errorf("session %s Authorization = %q, want Bearer %s", tc.name, got, tc.bearer)
		}
		if got := tc.rec.header.Get("X-CSRFToken"); got != tc.csrf {
			t.Errorf("session %s X-CSRFToken = %q, want %s", tc.name, got, tc.csrf)
		}
		cookieHeader := tc.rec.header.Get("Cookie")
		assertCookieHeader(t, cookieHeader, "jms_sessionid", tc.sid)
		for _, other := range tc.other {
			if strings.Contains(cookieHeader, other) {
				t.Errorf("session %s Cookie header leaks other session material %q: %q", tc.name, other, cookieHeader)
			}
			if strings.Contains(tc.rec.header.Get("Authorization"), other) || strings.Contains(tc.rec.header.Get("X-CSRFToken"), other) {
				t.Errorf("session %s headers leak other session material %q", tc.name, other)
			}
		}
	}
}

func TestLoginFormNoCookie(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
			setCSRFCookie(w)
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
			// Reject the credentials: re-render the login page without a
			// session cookie.
			_, _ = w.Write([]byte("<html>still the login page</html>"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	authErr := assertAuthError(t, err, http.StatusOK, "Form login failed for 'alice': no session cookie.")
	if authErr.Op != "form login" {
		t.Errorf("AuthError.Op = %q, want form login", authErr.Op)
	}
	if n := len(f.records()); n != 3 {
		t.Errorf("requests = %d, want 3", n)
	}
}

func TestLoginFormRedirectIsFollowed(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
			setCSRFCookie(w)
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
			setSessionCookie(w)
			http.Redirect(w, r, "/ui/", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/ui/":
			_, _ = w.Write([]byte("<html>dashboard</html>"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if sess.SessionID() != testSessionID {
		t.Errorf("SessionID() = %q, want %q", sess.SessionID(), testSessionID)
	}
	if n := len(f.requestsTo(http.MethodGet, "/ui/")); n != 1 {
		t.Errorf("redirect follow requests = %d, want 1", n)
	}
}

func TestLoginFormCSRFTokenFromPost(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
			// No CSRF cookie on the initial GET.
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
			http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: "csrf-new", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: "sid-new", Path: "/"})
			_, _ = w.Write([]byte("<html>ok</html>"))
		case r.Method == http.MethodGet && r.URL.Path == assetsPath:
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if sess.SessionID() != "sid-new" {
		t.Errorf("SessionID() = %q, want sid-new", sess.SessionID())
	}
	formRec := f.requestsTo(http.MethodPost, formLoginPath)[0]
	if got := formRec.form.Get("csrfmiddlewaretoken"); got != "" {
		t.Errorf("csrfmiddlewaretoken = %q, want empty when GET seeded no cookie", got)
	}

	if _, err := sess.ListAssets(context.Background(), "", 10); err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	assetRec := f.requestsTo(http.MethodGet, assetsPath)[0]
	if got := assetRec.header.Get("X-CSRFToken"); got != "csrf-new" {
		t.Errorf("X-CSRFToken = %q, want csrf-new from post-login cookie", got)
	}
	if got := assetRec.header.Get("Authorization"); got != "Bearer "+testBearer {
		t.Errorf("Authorization = %q, want Bearer %s", got, testBearer)
	}
	assertCookieHeader(t, assetRec.header.Get("Cookie"), "jms_sessionid", "sid-new")
	assertCookieHeader(t, assetRec.header.Get("Cookie"), "jms_csrftoken", "csrf-new")
}

func TestLoginAPIHeadersAndCookies(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == assetsPath:
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == tokenPath:
			writeJSON(w, http.StatusOK, map[string]any{"id": "tid", "value": "tval"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	if _, err := sess.ListAssets(context.Background(), "", 5); err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if _, err := sess.CreateConnectionToken(context.Background(), Asset{ID: "a1", Account: "@USER"}, "", ""); err != nil {
		t.Fatalf("CreateConnectionToken: %v", err)
	}
	checks := []requestRecord{
		f.requestsTo(http.MethodGet, assetsPath)[0],
		f.requestsTo(http.MethodPost, tokenPath)[0],
	}
	for _, rec := range checks {
		if got := rec.header.Get("Authorization"); got != "Bearer "+testBearer {
			t.Errorf("%s %s Authorization = %q", rec.method, rec.path, got)
		}
		if got := rec.header.Get("X-CSRFToken"); got != testCSRF {
			t.Errorf("%s %s X-CSRFToken = %q", rec.method, rec.path, got)
		}
		if got := rec.header.Get("Content-Type"); got != "application/json" {
			t.Errorf("%s %s Content-Type = %q", rec.method, rec.path, got)
		}
		cookieHeader := rec.header.Get("Cookie")
		assertCookieHeader(t, cookieHeader, "jms_sessionid", testSessionID)
		assertCookieHeader(t, cookieHeader, "jms_csrftoken", testCSRF)
	}
}

func TestLoginRequestTimeoutRetriesThenFails(t *testing.T) {
	recorder := &sleepRecorder{}
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		// Hang until the client abandons the attempt.
		<-r.Context().Done()
	})
	opts := LoginOptions{DisableAuthCache: true, RequestTimeout: 20 * time.Millisecond}
	_, err := loginWithDeps(context.Background(), testConfig(f.baseURL(), ""), opts, instantDeps(recorder))
	assertAuthError(t, err, 0, "Login request failed")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error does not wrap context.DeadlineExceeded: %v", err)
	}
	if n := len(f.records()); n != 4 {
		t.Errorf("requests = %d, want 4 (initial + 3 timeout retries)", n)
	}
	assertDelays(t, recorder.values(), []time.Duration{0, 500 * time.Millisecond, time.Second})
}

func TestLoginParentContextCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type result struct {
		sess Session
		err  error
	}
	done := make(chan result, 1)
	go func() {
		sess, err := Login(ctx, testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
		done <- result{sess: sess, err: err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("login request never reached the server")
	}
	cancel()

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not return after context cancellation")
	}
	if res.sess != nil {
		t.Error("Login returned a non-nil Session after cancellation")
	}
	assertAuthError(t, res.err, 0, "Login request failed")
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("error does not wrap context.Canceled: %v", res.err)
	}
	if n := len(f.records()); n != 1 {
		t.Errorf("requests = %d, want 1 (canceled context must not retry)", n)
	}
}

func TestLoginNoSecretsLeaked(t *testing.T) {
	t.Run("password echoed by API login failure", func(t *testing.T) {
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"msg": "invalid password " + testPassword,
			})
		})
		_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
		assertAuthError(t, err, http.StatusBadRequest, "API login failed")
		assertSecretFree(t, err, testPassword)
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected redaction marker in %q", err.Error())
		}
	})

	t.Run("otp echoed by MFA challenge failure", func(t *testing.T) {
		opts := LoginOptions{DisableAuthCache: true, MFA: func(context.Context) (string, error) { return "654321", nil }}
		var f *fakeServer
		f = newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
				writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
			case r.Method == http.MethodPost && r.URL.Path == mfaChallengePath:
				writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "otp 654321 is invalid"})
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		})
		_, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts)
		assertAuthError(t, err, http.StatusBadRequest, "MFA failed")
		assertSecretFree(t, err, "654321")
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected redaction marker in %q", err.Error())
		}
	})

	t.Run("token in rejected login payload", func(t *testing.T) {
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"token": "tok-leaked-999",
			})
		})
		_, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
		assertAuthError(t, err, http.StatusInternalServerError, "API login failed")
		assertSecretFree(t, err, "tok-leaked-999")
	})

	t.Run("invalid TOTP secret", func(t *testing.T) {
		badSecret := "not-base32-secret!!"
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodPost && r.URL.Path == authLoginPath {
				writeJSON(w, http.StatusOK, map[string]any{"code": "mfa_required"})
				return
			}
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		})
		_, err := Login(context.Background(), testConfig(f.baseURL(), badSecret), LoginOptions{DisableAuthCache: true})
		assertAuthError(t, err, 0, "MFA failed: invalid TOTP secret")
		assertSecretFree(t, err, badSecret)
		if n := len(f.records()); n != 1 {
			t.Errorf("requests = %d, want 1 (no challenge sent with invalid secret)", n)
		}
	})

	t.Run("credentials echoed by 401 after login", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			if r.Method == http.MethodGet && r.URL.Path == assetsPath {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"detail": strings.Join(
						[]string{testBearer, testSessionID, testCSRF, testPassword},
						" ",
					),
				})
				return
			}
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		})
		_, err := sess.ListAssets(context.Background(), "", 10)
		authErr := assertAuthError(t, err, http.StatusUnauthorized, "unauthorized (HTTP 401)")
		if authErr.Op != "API GET "+assetsPath {
			t.Errorf("AuthError.Op = %q", authErr.Op)
		}
		assertSecretFree(t, err, testBearer, testSessionID, testCSRF, testPassword)
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected redaction marker in %q", err.Error())
		}
	})
}

func TestLoginHTTPClientInjection(t *testing.T) {
	f := newFakeServer(t, authHandler(t, nil))

	// A caller-supplied client must not be mutated: its nil jar stays nil.
	custom := &http.Client{Transport: http.DefaultTransport}
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true, HTTPClient: custom})
	if err != nil {
		t.Fatalf("Login with custom client: %v", err)
	}
	if custom.Jar != nil {
		t.Error("Login mutated the caller's HTTPClient by setting a Jar")
	}
	if sess.SessionID() != testSessionID {
		t.Errorf("SessionID() = %q", sess.SessionID())
	}

	// A caller-supplied jar is honored for dual-login cookies.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	customWithJar := &http.Client{Jar: jar}
	sess2, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true, HTTPClient: customWithJar})
	if err != nil {
		t.Fatalf("Login with custom jar: %v", err)
	}
	if sess2.SessionID() != testSessionID {
		t.Errorf("SessionID() = %q", sess2.SessionID())
	}
	base, err := url.Parse(f.baseURL() + "/")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	found := false
	for _, cookie := range jar.Cookies(base) {
		if cookie.Name == "jms_sessionid" && cookie.Value == testSessionID {
			found = true
		}
	}
	if !found {
		t.Error("caller-supplied cookie jar did not receive jms_sessionid")
	}
}

func TestGenerateTOTP(t *testing.T) {
	// RFC 6238 test vector: ASCII secret "12345678901234567890", T=59s.
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	cases := []struct {
		name   string
		secret string
		at     time.Time
		want   string
	}{
		{name: "RFC 6238 T=59", secret: secret, at: time.Unix(59, 0), want: "287082"},
		{name: "RFC 6238 T=1111111109", secret: secret, at: time.Unix(1111111109, 0), want: "081804"},
		{name: "lowercase unpadded secret", secret: strings.ToLower(strings.TrimRight(secret, "=")), at: time.Unix(59, 0), want: "287082"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := generateTOTP(tc.secret, tc.at)
			if err != nil {
				t.Fatalf("generateTOTP: %v", err)
			}
			if got != tc.want {
				t.Errorf("generateTOTP = %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := generateTOTP("not-base32!!", time.Unix(59, 0)); err == nil {
		t.Error("generateTOTP accepted an invalid base32 secret")
	}
}

// assertDelays compares recorded backoff delays.
func assertDelays(t *testing.T, got, want []time.Duration) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("delays = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("delay %d = %v, want %v", i, got[i], want[i])
		}
	}
}

// assertCookieHeader checks that a Cookie header contains name=value.
func assertCookieHeader(t *testing.T, header, name, value string) {
	t.Helper()
	if !strings.Contains(header, name+"="+value) {
		t.Errorf("Cookie header %q does not contain %s=%s", header, name, value)
	}
}
