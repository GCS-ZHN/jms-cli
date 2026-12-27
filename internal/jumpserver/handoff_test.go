package jumpserver

import (
	"context"
	"encoding/json"
	"errors"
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
