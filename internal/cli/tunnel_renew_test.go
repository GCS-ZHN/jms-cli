package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// staleCacheServer models a JumpServer whose Web auth cache still contains a
// locally unexpired Bearer that the server already revoked. A warm-cache Login
// therefore returns the revoked Bearer, and only an authenticated request can
// force the session to recover (with interactive MFA in the interactive case).
type staleCacheServer struct {
	t   *testing.T
	url string

	mu              sync.Mutex
	validBearer     string
	requireMFA      bool
	mfaCompleted    bool
	loginCalls      int
	challengeCalls  int
	assetCalls      int
	formLoginPosts  int
	nextBearerValue int
}

func newStaleCacheServer(t *testing.T) *staleCacheServer {
	t.Helper()
	s := &staleCacheServer{t: t, validBearer: "bearer-1", nextBearerValue: 1}
	server := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(server.Close)
	s.url = server.URL
	return s
}

func (s *staleCacheServer) set(fn func(*staleCacheServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *staleCacheServer) counts() (login, challenge, asset, formPost int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loginCalls, s.challengeCalls, s.assetCalls, s.formLoginPosts
}

func (s *staleCacheServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/authentication/auth/":
		s.loginCalls++
		if s.requireMFA && !s.mfaCompleted {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "mfa_required"})
			return
		}
		s.nextBearerValue++
		s.validBearer = fmt.Sprintf("bearer-%d", s.nextBearerValue)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": s.validBearer, "expires_in": 86400,
		})
	case "/api/v1/authentication/mfa/challenge/":
		s.challengeCalls++
		var body struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Code != "123456" {
			http.Error(w, "bad mfa code", http.StatusBadRequest)
			return
		}
		s.mfaCompleted = true
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	case "/core/auth/login/":
		if r.Method == http.MethodGet {
			http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: "csrf-token", Path: "/"})
			_, _ = w.Write([]byte("<html>login</html>"))
			return
		}
		s.formLoginPosts++
		http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: "session-1", Path: "/"})
		_, _ = w.Write([]byte("ok"))
	case "/api/v1/perms/users/self/assets/":
		s.assetCalls++
		if r.Header.Get("Authorization") != "Bearer "+s.validBearer {
			http.Error(w, "token expired", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 0, "results": []any{}})
	default:
		http.NotFound(w, r)
	}
}

func TestTunnelRenewStateRefreshesRevokedCachedBearerWithInteractiveMFA(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	js := newStaleCacheServer(t)
	server := config.Server{
		Name: "fake", Host: js.url, Username: "alice", Password: "refresh-secret",
	}
	// Seed a warm Web auth cache with an unexpired Bearer and cookie.
	if _, err := jumpserver.Login(context.Background(), server, jumpserver.LoginOptions{}); err != nil {
		t.Fatalf("seed Login: %v", err)
	}
	login, challenge, asset, formPost := js.counts()
	if login != 1 || formPost != 1 || challenge != 0 || asset != 0 {
		t.Fatalf("seed counts login=%d challenge=%d asset=%d form=%d", login, challenge, asset, formPost)
	}
	// The server revokes the cached Bearer while the cache TTL is still valid
	// and now requires interactive MFA for renewal.
	js.set(func(s *staleCacheServer) {
		s.validBearer = "revoked-bearer"
		s.requireMFA = true
		s.mfaCompleted = false
	})
	loginBefore, challengeBefore, assetBefore, formBefore := js.counts()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	body := fmt.Sprintf("version: 1.0\ndefault: fake\nservers:\n  fake:\n    host: %s\n    username: alice\n    password: refresh-secret\n    otp_secret: \"\"\n", js.url)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	input := strings.NewReader("123456\n")
	deps := Deps{
		Stdin:  input,
		Stdout: &stdout,
		Stderr: &stderr,
		Login:  jumpserver.Login,
		OpenStore: func(path string) (*config.Store, error) {
			return config.Open(path)
		},
	}
	state, err := tunnelRenewState(context.Background(), deps, configPath, "fake", true)
	if err != nil {
		t.Fatalf("tunnelRenewState: %v", err)
	}
	if state.BearerToken != "bearer-3" {
		t.Fatalf("renewed bearer = %q, want refreshed bearer-3", state.BearerToken)
	}
	if state.Password != "refresh-secret" || state.Username != "alice" {
		t.Fatalf("renewed state lost refresh credentials")
	}
	if !strings.Contains(stderr.String(), "MFA verification code") {
		t.Fatalf("interactive MFA prompt missing from stderr: %q", stderr.String())
	}
	login, challenge, asset, formPost = js.counts()
	if login != loginBefore+2 || challenge != challengeBefore+1 {
		t.Fatalf("refresh login=%d challenge=%d, want login=%d challenge=%d",
			login, challenge, loginBefore+2, challengeBefore+1)
	}
	if formPost != formBefore {
		t.Fatalf("bearer refresh repeated form login: %d -> %d", formBefore, formPost)
	}
	if asset <= assetBefore {
		t.Fatalf("tunnelRenewState did not verify the refreshed session with an API request")
	}
	if input.Len() != 0 {
		t.Fatalf("interactive MFA input not consumed: %d bytes left", input.Len())
	}
}

func TestTunnelRenewStateNonInteractiveDoesNotReadStdinForMFA(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	js := newStaleCacheServer(t)
	server := config.Server{
		Name: "fake", Host: js.url, Username: "alice", Password: "refresh-secret",
	}
	if _, err := jumpserver.Login(context.Background(), server, jumpserver.LoginOptions{}); err != nil {
		t.Fatalf("seed Login: %v", err)
	}
	js.set(func(s *staleCacheServer) {
		s.validBearer = "revoked-bearer"
		s.requireMFA = true
		s.mfaCompleted = false
	})
	loginBefore, challengeBefore, _, _ := js.counts()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	body := fmt.Sprintf("version: 1.0\ndefault: fake\nservers:\n  fake:\n    host: %s\n    username: alice\n    password: refresh-secret\n    otp_secret: \"\"\n", js.url)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rawInput := "rsync-protocol-bytes"
	input := strings.NewReader(rawInput)
	deps := Deps{
		Stdin:  input,
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		Login:  jumpserver.Login,
		OpenStore: func(path string) (*config.Store, error) {
			return config.Open(path)
		},
	}
	_, err := tunnelRenewState(context.Background(), deps, configPath, "fake", false)
	if !errors.Is(err, jumpserver.ErrMFARequired) {
		t.Fatalf("non-interactive tunnelRenewState error = %v, want ErrMFARequired", err)
	}
	if input.Len() != len(rawInput) {
		t.Fatalf("non-interactive tunnelRenewState consumed %d stdin bytes", len(rawInput)-input.Len())
	}
	login, challenge, _, _ := js.counts()
	if login != loginBefore+1 {
		t.Fatalf("non-interactive login calls = %d, want %d", login, loginBefore+1)
	}
	if challenge != challengeBefore {
		t.Fatalf("non-interactive MFA challenge calls = %d, want %d", challenge, challengeBefore)
	}
}
