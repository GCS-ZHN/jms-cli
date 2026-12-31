package jumpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/config"
)

func TestExportRestoreSessionKeepsAuthenticationWithoutLogin(t *testing.T) {
	var loginCalls, apiCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/authentication/auth/", "/core/auth/login/":
			loginCalls++
			http.Error(w, "login must not be called", http.StatusInternalServerError)
		case "/test":
			apiCalls++
			if got := r.Header.Get("Authorization"); got != "Bearer bearer-secret" {
				t.Errorf("Authorization = %q", got)
			}
			if got := r.Header.Get("X-CSRFToken"); got != "csrf-secret" {
				t.Errorf("X-CSRFToken = %q", got)
			}
			cookie, err := r.Cookie("jms_sessionid")
			if err != nil || cookie.Value != "cookie-secret" {
				t.Errorf("jms_sessionid cookie = %v, %v", cookie, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	s, err := newSession(config.Server{Host: server.URL}, LoginOptions{}, loginDeps{sleep: sleepContext, now: nil})
	if err != nil {
		t.Fatal(err)
	}
	s.bearerToken = "bearer-secret"
	s.csrfToken = "csrf-secret"
	s.sessionID = "cookie-secret"
	u, _ := url.Parse(server.URL)
	s.jar.SetCookies(u, []*http.Cookie{{Name: "jms_sessionid", Value: "cookie-secret", Path: "/"}})

	state, err := ExportSession(s)
	if err != nil {
		t.Fatalf("ExportSession: %v", err)
	}
	restored, err := RestoreSession(state)
	if err != nil {
		t.Fatalf("RestoreSession: %v", err)
	}
	if _, status, err := restored.(*session).apiCall(context.Background(), http.MethodGet, "/test", nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("apiCall after restore: status=%d err=%v", status, err)
	}
	if loginCalls != 0 {
		t.Fatalf("login calls = %d, want 0", loginCalls)
	}
	if apiCalls != 1 {
		t.Fatalf("api calls = %d, want 1", apiCalls)
	}
}

func TestExportSessionRejectsUnsupportedOrUnauthenticated(t *testing.T) {
	if _, err := ExportSession(nil); !errors.Is(err, ErrSessionState) {
		t.Fatalf("nil session error = %v", err)
	}
	if _, err := ExportSession(&session{}); !errors.Is(err, ErrSessionState) {
		t.Fatalf("unauthenticated session error = %v", err)
	}
	if _, err := RestoreSession(SessionState{}); !errors.Is(err, ErrSessionState) {
		t.Fatalf("empty restore error = %v", err)
	}
}

func TestExportSessionDoesNotWriteSecretsToErrors(t *testing.T) {
	_, err := RestoreSession(SessionState{BaseURL: "://bad", BearerToken: "bearer-secret", SessionID: "cookie-secret"})
	if err == nil {
		t.Fatal("expected invalid URL error")
	}
	if strings.Contains(err.Error(), "bearer-secret") || strings.Contains(err.Error(), "cookie-secret") {
		t.Fatalf("error leaked authentication value: %v", err)
	}
}

func TestRestoreSessionRenewsRejectedBearerWithHandedCredentials(t *testing.T) {
	var loginCalls, formCalls, apiCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/authentication/auth/":
			loginCalls++
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode login body: %v", err)
			}
			if body.Username != "alice" || body.Password != "refresh-secret" {
				t.Errorf("login credentials = %q/%q", body.Username, body.Password)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "renewed-bearer", "expires_in": 3600,
			})
		case "/core/auth/login/":
			formCalls++
			http.Error(w, "form login must not be called for a bearer refresh", http.StatusInternalServerError)
		case "/test":
			apiCalls++
			switch r.Header.Get("Authorization") {
			case "Bearer old-bearer":
				http.Error(w, "token expired", http.StatusUnauthorized)
			case "Bearer renewed-bearer":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			default:
				http.Error(w, "unexpected bearer", http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	base, err := newSession(config.Server{
		Host: server.URL, Username: "alice", Password: "refresh-secret",
	}, LoginOptions{}, loginDeps{sleep: sleepContext, now: nil})
	if err != nil {
		t.Fatal(err)
	}
	base.bearerToken = "old-bearer"
	base.csrfToken = "csrf-secret"
	base.sessionID = "cookie-secret"
	u, _ := url.Parse(server.URL)
	base.jar.SetCookies(u, []*http.Cookie{{Name: "jms_sessionid", Value: "cookie-secret", Path: "/"}})

	state, err := ExportSession(base)
	if err != nil {
		t.Fatalf("ExportSession: %v", err)
	}
	if state.Username != "alice" || state.Password != "refresh-secret" {
		t.Fatalf("handoff credentials not exported: username=%q password_present=%t", state.Username, state.Password != "")
	}
	restored, err := RestoreSession(state)
	if err != nil {
		t.Fatalf("RestoreSession: %v", err)
	}
	concrete := restored.(*session)
	if !concrete.autoRefresh || concrete.cache != nil {
		t.Fatalf("restored session autoRefresh=%t cache=%v, want true/nil", concrete.autoRefresh, concrete.cache)
	}
	if _, status, err := concrete.apiCall(context.Background(), http.MethodGet, "/test", nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("apiCall after restore: status=%d err=%v", status, err)
	}
	if loginCalls != 1 || apiCalls != 2 {
		t.Fatalf("login calls=%d api calls=%d, want 1/2", loginCalls, apiCalls)
	}
	if formCalls != 0 {
		t.Fatalf("form login calls = %d, want 0 (bearer refresh only)", formCalls)
	}
}

func TestRestoreSessionWithoutCredentialsDoesNotRenew(t *testing.T) {
	var loginCalls, apiCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/authentication/auth/":
			loginCalls++
			http.NotFound(w, r)
		case "/test":
			apiCalls++
			http.Error(w, "token expired", http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	restored, err := RestoreSession(SessionState{
		BaseURL: server.URL, BearerToken: "bearer-secret", SessionID: "cookie-secret",
	})
	if err != nil {
		t.Fatalf("RestoreSession: %v", err)
	}
	_, status, err := restored.(*session).apiCall(context.Background(), http.MethodGet, "/test", nil, nil)
	if status != http.StatusUnauthorized || !errors.Is(err, ErrAuth) {
		t.Fatalf("apiCall: status=%d err=%v, want 401 auth error", status, err)
	}
	if loginCalls != 0 || apiCalls != 1 {
		t.Fatalf("login calls=%d api calls=%d, want 0/1", loginCalls, apiCalls)
	}
}

func TestRestoreSessionUsesHandedOTPSecretToRenew(t *testing.T) {
	var loginCalls, challengeCalls, apiCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/authentication/auth/":
			loginCalls++
			if loginCalls == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "mfa_required"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "renewed-bearer"})
		case "/api/v1/authentication/mfa/challenge/":
			challengeCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/test":
			apiCalls++
			if r.Header.Get("Authorization") != "Bearer renewed-bearer" {
				http.Error(w, "token expired", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	base, err := newSession(config.Server{
		Host: server.URL, Username: "alice", Password: "refresh-secret",
		OTPSecret: "JBSWY3DPEHPK3PXP",
	}, LoginOptions{}, loginDeps{sleep: sleepContext, now: nil})
	if err != nil {
		t.Fatal(err)
	}
	base.bearerToken = "old-bearer"
	base.sessionID = "cookie-secret"
	state, err := ExportSession(base)
	if err != nil {
		t.Fatalf("ExportSession: %v", err)
	}
	if state.OTPSecret != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("OTP secret not exported")
	}
	restored, err := RestoreSession(state)
	if err != nil {
		t.Fatalf("RestoreSession: %v", err)
	}
	if _, status, err := restored.(*session).apiCall(context.Background(), http.MethodGet, "/test", nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("apiCall after restore: status=%d err=%v", status, err)
	}
	if loginCalls != 2 || challengeCalls != 1 || apiCalls != 2 {
		t.Fatalf("login=%d challenge=%d api=%d, want 2/1/2", loginCalls, challengeCalls, apiCalls)
	}
}

func TestSessionStateRedactsRefreshCredentials(t *testing.T) {
	state := SessionState{
		BaseURL: "https://jump.example.com", BearerToken: "bearer-secret",
		SessionID: "cookie-secret", Username: "alice", Password: "refresh-secret",
		OTPSecret: "JBSWY3DPEHPK3PXP",
	}
	for _, formatted := range []string{
		fmt.Sprintf("%v", state), fmt.Sprintf("%+v", state),
		fmt.Sprintf("%#v", state), state.String(), state.GoString(),
	} {
		for _, secret := range []string{"bearer-secret", "cookie-secret", "refresh-secret", "JBSWY3DPEHPK3PXP"} {
			if strings.Contains(formatted, secret) {
				t.Fatalf("formatted SessionState leaked %q: %s", secret, formatted)
			}
		}
	}
}

func TestIsAuthenticationRejectionClassification(t *testing.T) {
	yes := []error{
		ErrAuth,
		ErrSessionCookieRefresh,
		&AuthError{Op: "API GET", StatusCode: 401},
		&AuthError{Op: "API login", StatusCode: 400},
		&MFARequiredError{Message: "mfa required"},
		&APIError{StatusCode: 401},
		&APIError{StatusCode: 403, AuthRejected: true},
		fmt.Errorf("wrapped: %w", &APIError{StatusCode: 403, AuthRejected: true}),
	}
	for _, err := range yes {
		if !IsAuthenticationRejection(err) {
			t.Errorf("IsAuthenticationRejection(%T %v) = false, want true", err, err)
		}
	}
	no := []error{
		nil,
		errors.New("plain"),
		ErrAssetPermission,
		&AuthError{Op: "form login", StatusCode: 0},
		&AuthError{Op: "login", StatusCode: 0},
		&APIError{StatusCode: 403},
		&APIError{StatusCode: 500, AuthRejected: true},
		&APIError{StatusCode: 400},
	}
	for _, err := range no {
		if IsAuthenticationRejection(err) {
			t.Errorf("IsAuthenticationRejection(%T %v) = true, want false", err, err)
		}
	}
}
