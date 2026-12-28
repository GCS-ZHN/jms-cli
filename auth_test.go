package jms_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GCS-ZHN/jms-cli"
)

func TestLoginAuthCacheOptions(t *testing.T) {
	fake := newFakeAuthServer(t, authFakeOptions{})
	dir := filepath.Join(t.TempDir(), "auth")
	loginToFake(t, fake, jms.LoginOptions{AuthCacheDir: dir})
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(cache): %v", err)
	}
	records := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".rec") {
			records++
		}
	}
	if records != 1 {
		t.Fatalf("cache records = %d, want 1", records)
	}

	disabled := filepath.Join(t.TempDir(), "disabled")
	loginToFake(t, fake, jms.LoginOptions{AuthCacheDir: disabled, DisableAuthCache: true})
	if _, err := os.Stat(disabled); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DisableAuthCache created cache state: %v", err)
	}
}

// fakeAuthAsset is one authorized asset served by fakeAuthServer.
type fakeAuthAsset struct {
	ID        string
	Name      string
	Address   string
	Platform  string
	Type      string
	OrgID     string
	Accounts  []map[string]any
	Protocols []map[string]any
}

func defaultFakeAuthAssets() []fakeAuthAsset {
	return []fakeAuthAsset{
		{
			ID: "asset-web", Name: "web-01", Address: "10.0.0.11",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "@USER", "username": "root", "id": "acc-1"}},
			Protocols: []map[string]any{{"name": "ssh", "id": "proto-1"}},
		},
		{
			ID: "asset-db", Name: "db-01", Address: "10.0.0.12",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "deploy", "username": "deploy", "id": "acc-2"}},
			Protocols: []map[string]any{{"name": "rdp", "id": "proto-rdp"}, {"name": "ssh", "id": "proto-ssh"}},
		},
	}
}

type fakeTokenRequest struct {
	Asset         string `json:"asset"`
	Account       string `json:"account"`
	Protocol      string `json:"protocol"`
	ConnectMethod string `json:"connect_method"`
}

type authFakeOptions struct {
	requireMFA        bool
	mfaField          string // "both" (default), "code" or "error"
	omitSessionCookie bool   // form login never sets jms_sessionid
	failAssetsStatus  int    // initial assets failure status; 0 = healthy
	failTokenStatus   int    // initial token failure status; 0 = healthy
}

// fakeAuthServer is an httptest-backed fake JumpServer implementing the REST
// and form-login endpoints the public Login/Session facade talks to.
type fakeAuthServer struct {
	t      *testing.T
	server *httptest.Server
	opts   authFakeOptions

	username  string
	password  string
	otpSecret string
	bearer    string
	csrf      string
	sessionID string
	assets    []fakeAuthAsset

	mu             sync.Mutex
	mfaGranted     bool
	challengeCodes []string
	tokenRequests  []fakeTokenRequest
	failAssets     int
	failToken      int
}

func newFakeAuthServer(t *testing.T, opts authFakeOptions) *fakeAuthServer {
	t.Helper()
	if opts.mfaField == "" {
		opts.mfaField = "both"
	}
	f := &fakeAuthServer{
		t:          t,
		opts:       opts,
		username:   "alice",
		password:   "fake-pass-9173",
		otpSecret:  "JBSWY3DPEHPK3PXP", // public RFC 6238 sample secret, not real
		bearer:     "bearer-token-8271",
		csrf:       "csrf-token-3312",
		sessionID:  "session-cookie-5521",
		assets:     defaultFakeAuthAssets(),
		failAssets: opts.failAssetsStatus,
		failToken:  opts.failTokenStatus,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAuthServer) URL() string { return f.server.URL }

func (f *fakeAuthServer) setFailAssets(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAssets = status
}

func (f *fakeAuthServer) setFailToken(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failToken = status
}

func (f *fakeAuthServer) challengeCodesSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.challengeCodes...)
}

func (f *fakeAuthServer) tokenRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tokenRequests)
}

func (f *fakeAuthServer) lastTokenRequest(t *testing.T) fakeTokenRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tokenRequests) == 0 {
		t.Fatal("fake JumpServer recorded no connection-token request")
	}
	return f.tokenRequests[len(f.tokenRequests)-1]
}

func writeFakeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func serverForFake(fake *fakeAuthServer) jms.ServerConfig {
	return jms.ServerConfig{
		Name:     "fake",
		Host:     fake.URL(),
		Username: fake.username,
		Password: fake.password,
	}
}

func loginToFake(t *testing.T, fake *fakeAuthServer, opts jms.LoginOptions) jms.Session {
	t.Helper()
	session, err := jms.Login(context.Background(), serverForFake(fake), opts)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if session == nil {
		t.Fatal("Login returned a nil Session")
	}
	return session
}

func (f *fakeAuthServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/core/auth/login/":
		f.handleFormLogin(w, r)
	case r.URL.Path == "/api/v1/authentication/auth/":
		f.handleAPILogin(w, r)
	case r.URL.Path == "/api/v1/authentication/mfa/challenge/":
		f.handleMFAChallenge(w, r)
	case r.URL.Path == "/api/v1/perms/users/self/assets/":
		f.handleListAssets(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/perms/users/self/assets/") && strings.HasSuffix(r.URL.Path, "/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/perms/users/self/assets/"), "/")
		f.handleAssetDetail(w, r, id)
	case r.URL.Path == "/api/v1/authentication/connection-token/":
		f.handleConnectionToken(w, r)
	default:
		writeFakeJSON(w, http.StatusNotFound, map[string]any{"detail": "not found: " + r.URL.Path})
	}
}

func (f *fakeAuthServer) handleAPILogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	if body.Username != f.username || body.Password != f.password {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"detail": "Invalid username or password"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opts.requireMFA && !f.mfaGranted {
		resp := map[string]any{}
		switch f.opts.mfaField {
		case "code":
			resp["code"] = "mfa_required"
		case "error":
			resp["error"] = "mfa_required"
		default:
			resp["code"] = "mfa_required"
			resp["error"] = "mfa_required"
		}
		writeFakeJSON(w, http.StatusOK, resp)
		return
	}
	f.mfaGranted = false // a completed login consumes the MFA grant
	writeFakeJSON(w, http.StatusOK, map[string]any{"token": f.bearer})
}

func (f *fakeAuthServer) handleMFAChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var body struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"msg": "invalid json"})
		return
	}
	valid := body.Type == "otp" && len(body.Code) == 6
	for _, digit := range body.Code {
		if digit < '0' || digit > '9' {
			valid = false
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.challengeCodes = append(f.challengeCodes, body.Code)
	if !valid {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"msg": "invalid otp"})
		return
	}
	f.mfaGranted = true
	writeFakeJSON(w, http.StatusOK, map[string]any{})
}

func (f *fakeAuthServer) handleFormLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: f.csrf, Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html></html>")
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"detail": "bad form"})
			return
		}
		csrf := r.PostFormValue("csrfmiddlewaretoken")
		if csrf == "" {
			if cookie, err := r.Cookie("jms_csrftoken"); err == nil {
				csrf = cookie.Value
			}
		}
		if csrf != f.csrf {
			writeFakeJSON(w, http.StatusForbidden, map[string]any{"detail": "csrf mismatch"})
			return
		}
		if r.PostFormValue("username") != f.username || r.PostFormValue("password") != f.password {
			writeFakeJSON(w, http.StatusForbidden, map[string]any{"detail": "invalid credentials"})
			return
		}
		if !f.opts.omitSessionCookie {
			http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: f.sessionID, Path: "/", HttpOnly: true})
		}
		http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: f.csrf, Path: "/"})
		writeFakeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
	}
}

func (f *fakeAuthServer) checkBearer(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+f.bearer {
		writeFakeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
		return false
	}
	return true
}

func (f *fakeAuthServer) handleListAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	f.mu.Lock()
	fail := f.failAssets
	f.mu.Unlock()
	if fail != 0 {
		writeFakeJSON(w, fail, map[string]any{"detail": "injected assets failure"})
		return
	}

	query := r.URL.Query()
	search := strings.ToLower(query.Get("search"))
	limit := 100
	if raw := query.Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			limit = parsed
		}
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	filtered := make([]fakeAuthAsset, 0, len(f.assets))
	for _, asset := range f.assets {
		if search != "" && !strings.Contains(strings.ToLower(asset.Name), search) {
			continue
		}
		filtered = append(filtered, asset)
	}
	results := make([]map[string]any, 0)
	for i := offset; i < len(filtered) && i < offset+limit; i++ {
		asset := filtered[i]
		results = append(results, map[string]any{
			"id":       asset.ID,
			"name":     asset.Name,
			"address":  asset.Address,
			"platform": map[string]any{"name": asset.Platform},
			"type":     asset.Type,
			"org_id":   asset.OrgID,
		})
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{"count": len(filtered), "results": results})
}

func (f *fakeAuthServer) findAsset(id string) (fakeAuthAsset, bool) {
	for _, asset := range f.assets {
		if asset.ID == id {
			return asset, true
		}
	}
	return fakeAuthAsset{}, false
}

func (f *fakeAuthServer) handleAssetDetail(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	asset, ok := f.findAsset(id)
	if !ok {
		writeFakeJSON(w, http.StatusNotFound, map[string]any{"detail": "asset not found"})
		return
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{
		"id":               asset.ID,
		"name":             asset.Name,
		"address":          asset.Address,
		"platform":         map[string]any{"name": asset.Platform},
		"type":             asset.Type,
		"org_id":           asset.OrgID,
		"permed_accounts":  asset.Accounts,
		"permed_protocols": asset.Protocols,
	})
}

func (f *fakeAuthServer) handleConnectionToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFakeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	var req fakeTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	f.mu.Lock()
	f.tokenRequests = append(f.tokenRequests, req)
	fail := f.failToken
	f.mu.Unlock()
	if fail != 0 {
		writeFakeJSON(w, fail, map[string]any{"detail": "injected token failure"})
		return
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{"id": "tok-id-1", "value": "tok-secret-value"})
}

// countingTransport proves LoginOptions.HTTPClient is used for the requests.
type countingTransport struct {
	base  http.RoundTripper
	count atomic.Int64
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.count.Add(1)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func TestLoginAndSession(t *testing.T) {
	fake := newFakeAuthServer(t, authFakeOptions{})
	transport := &countingTransport{}
	client := &http.Client{Transport: transport}

	session, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{DisableAuthCache: true, HTTPClient: client})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if session == nil {
		t.Fatal("Login returned a nil Session")
	}
	if transport.count.Load() == 0 {
		t.Error("Login did not use the supplied HTTPClient")
	}
	if client.Jar != nil {
		t.Error("Login mutated the caller's HTTPClient (Jar was set on the original)")
	}
	if got := session.BaseURL(); got != fake.URL() {
		t.Errorf("BaseURL() = %q, want %q", got, fake.URL())
	}
	if got := session.SessionID(); got != fake.sessionID {
		t.Errorf("SessionID() = %q, want %q", got, fake.sessionID)
	}

	ctx := context.Background()

	// ListAssets maps the paginated response into public Assets.
	assets, err := session.ListAssets(ctx, "", 10)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if len(assets) != 2 {
		t.Fatalf("ListAssets returned %d assets, want 2", len(assets))
	}
	byName := make(map[string]jms.Asset, len(assets))
	for _, asset := range assets {
		byName[asset.Name] = asset
	}
	webMeta, ok := byName["web-01"]
	if !ok {
		t.Fatalf("ListAssets result missing web-01: %+v", assets)
	}
	wantWebMeta := jms.Asset{
		ID: "asset-web", Name: "web-01", Address: "10.0.0.11",
		Platform: "Linux", Type: "Linux", OrgID: "org-1",
	}
	if webMeta != wantWebMeta {
		t.Errorf("ListAssets web-01 = %+v, want %+v (Account and Protocol must be empty)", webMeta, wantWebMeta)
	}
	if _, ok := byName["db-01"]; !ok {
		t.Errorf("ListAssets result missing db-01: %+v", assets)
	}

	// Keyword search ignores limit and returns matching assets.
	searched, err := session.ListAssets(ctx, "db", 0)
	if err != nil {
		t.Fatalf("ListAssets(keyword): %v", err)
	}
	if len(searched) != 1 || searched[0].Name != "db-01" || searched[0].ID != "asset-db" {
		t.Errorf("ListAssets(keyword) = %+v, want only db-01", searched)
	}

	// ResolveAsset selects the account alias and prefers SSH.
	web, err := session.ResolveAsset(ctx, "web-01", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset(web-01): %v", err)
	}
	wantWeb := wantWebMeta
	wantWeb.Account = "@USER"
	wantWeb.Protocol = "ssh"
	if web != wantWeb {
		t.Errorf("ResolveAsset(web-01) = %+v, want %+v", web, wantWeb)
	}
	db, err := session.ResolveAsset(ctx, "db-01", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset(db-01): %v", err)
	}
	if db.Account != "deploy" || db.Protocol != "ssh" || db.ID != "asset-db" || db.Address != "10.0.0.12" {
		t.Errorf("ResolveAsset(db-01) = %+v, want account deploy and protocol ssh", db)
	}
	overridden, err := session.ResolveAsset(ctx, "db-01", "@USER", "rdp")
	if err != nil {
		t.Fatalf("ResolveAsset(db-01 override): %v", err)
	}
	if overridden.Account != "@USER" || overridden.Protocol != "rdp" || overridden.ID != "asset-db" {
		t.Errorf("ResolveAsset override = %+v, want @USER + rdp", overridden)
	}

	// CreateConnectionToken forwards the selected account alias and protocol
	// choices; empty protocol/connectMethod default to ssh/web_cli.
	token, err := session.CreateConnectionToken(ctx, web, "ssh", "web_sftp")
	if err != nil {
		t.Fatalf("CreateConnectionToken: %v", err)
	}
	if token.ID != "tok-id-1" || token.Value != "tok-secret-value" {
		t.Errorf("CreateConnectionToken = %+v", token)
	}
	request := fake.lastTokenRequest(t)
	if request.Asset != "asset-web" || request.Account != "@USER" || request.Protocol != "ssh" || request.ConnectMethod != "web_sftp" {
		t.Errorf("token request = %+v", request)
	}
	if _, err := session.CreateConnectionToken(ctx, web, "", ""); err != nil {
		t.Fatalf("CreateConnectionToken(defaults): %v", err)
	}
	request = fake.lastTokenRequest(t)
	if request.Protocol != "ssh" || request.ConnectMethod != "web_cli" {
		t.Errorf("token request defaults = %+v, want ssh/web_cli", request)
	}

	// Session calls also work with a nil context (treated as Background).
	var nilCtx context.Context
	one, err := session.ListAssets(nilCtx, "", 1)
	if err != nil {
		t.Fatalf("ListAssets(nil ctx): %v", err)
	}
	if len(one) != 1 {
		t.Errorf("ListAssets(nil ctx) returned %d assets, want 1", len(one))
	}
}

func TestLoginMFA(t *testing.T) {
	t.Run("provider supplies code", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{requireMFA: true})
		called := false
		var gotCtx context.Context
		session, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{
			DisableAuthCache: true,
			MFA: func(ctx context.Context) (string, error) {
				called = true
				gotCtx = ctx
				return "123456", nil
			},
		})
		if err != nil {
			t.Fatalf("Login with MFA provider: %v", err)
		}
		if session == nil || !called || gotCtx == nil {
			t.Errorf("provider called=%v ctx=%v session=%v", called, gotCtx, session)
		}
		if codes := fake.challengeCodesSnapshot(); len(codes) != 1 || codes[0] != "123456" {
			t.Errorf("challenge codes = %v, want [123456]", codes)
		}
		if got := session.SessionID(); got != fake.sessionID {
			t.Errorf("SessionID() = %q, want %q", got, fake.sessionID)
		}
	})

	for _, field := range []string{"code", "error", "both"} {
		t.Run("otp secret auto-computes TOTP/"+field, func(t *testing.T) {
			fake := newFakeAuthServer(t, authFakeOptions{requireMFA: true, mfaField: field})
			server := serverForFake(fake)
			server.OTPSecret = fake.otpSecret
			session, err := jms.Login(context.Background(), server, jms.LoginOptions{DisableAuthCache: true})
			if err != nil {
				t.Fatalf("Login with OTP secret (mfa field %s): %v", field, err)
			}
			if session == nil {
				t.Fatal("Login returned a nil Session")
			}
			codes := fake.challengeCodesSnapshot()
			if len(codes) != 1 {
				t.Fatalf("challenge codes = %v, want one code", codes)
			}
			if len(codes[0]) != 6 {
				t.Errorf("challenge code %q is not six digits", codes[0])
			}
			for _, digit := range codes[0] {
				if digit < '0' || digit > '9' {
					t.Errorf("challenge code %q is not numeric", codes[0])
				}
			}
		})
	}

	t.Run("nil context defaults to background", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{})
		var nilCtx context.Context
		session, err := jms.Login(nilCtx, serverForFake(fake), jms.LoginOptions{DisableAuthCache: true})
		if err != nil {
			t.Fatalf("Login(nil ctx): %v", err)
		}
		if session == nil {
			t.Fatal("Login(nil ctx) returned a nil Session")
		}
	})

	t.Run("missing MFA provider matches ErrMFARequired and ErrAuth", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{requireMFA: true})
		_, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{DisableAuthCache: true})
		if err == nil {
			t.Fatal("Login succeeded without MFA code, want ErrMFARequired")
		}
		if !errors.Is(err, jms.ErrMFARequired) {
			t.Errorf("error %v does not match ErrMFARequired", err)
		}
		if !errors.Is(err, jms.ErrAuth) {
			t.Errorf("error %v does not match ErrAuth (MFARequiredError is an auth failure)", err)
		}
		var mfaErr *jms.MFARequiredError
		if !errors.As(err, &mfaErr) {
			t.Errorf("error %v is not *jms.MFARequiredError", err)
		}
		if strings.Contains(err.Error(), fake.password) {
			t.Error("MFA error leaked the password")
		}
	})

	t.Run("empty provider code matches ErrMFARequired", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{requireMFA: true})
		_, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{
			DisableAuthCache: true,
			MFA:              func(context.Context) (string, error) { return "", nil },
		})
		if !errors.Is(err, jms.ErrMFARequired) {
			t.Errorf("error = %v, want ErrMFARequired", err)
		}
	})

	t.Run("provider error is returned transparently", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{requireMFA: true})
		providerErr := errors.New("user cancelled the MFA prompt")
		_, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{
			DisableAuthCache: true,
			MFA:              func(context.Context) (string, error) { return "", providerErr },
		})
		if !errors.Is(err, providerErr) {
			t.Errorf("error = %v, want wrapped provider error", err)
		}
		if errors.Is(err, jms.ErrAuth) {
			t.Errorf("provider error %v unexpectedly matches ErrAuth", err)
		}
	})
}

func TestLoginErrors(t *testing.T) {
	t.Run("wrong password", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{})
		server := serverForFake(fake)
		server.Password = "definitely-wrong-password"
		_, err := jms.Login(context.Background(), server, jms.LoginOptions{DisableAuthCache: true})
		if err == nil {
			t.Fatal("Login with wrong password succeeded, want ErrAuth")
		}
		if !errors.Is(err, jms.ErrAuth) {
			t.Errorf("error %v does not match ErrAuth", err)
		}
		if errors.Is(err, jms.ErrMFARequired) {
			t.Errorf("error %v unexpectedly matches ErrMFARequired", err)
		}
		var authErr *jms.AuthError
		if !errors.As(err, &authErr) {
			t.Fatalf("error %v is not *jms.AuthError", err)
		}
		if authErr.Op != "API login" || authErr.StatusCode != http.StatusBadRequest {
			t.Errorf("AuthError Op=%q StatusCode=%d, want API login/400", authErr.Op, authErr.StatusCode)
		}
		for _, secret := range []string{"definitely-wrong-password", fake.password, fake.bearer} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaked a secret: %v", err)
			}
		}
	})

	t.Run("missing session cookie", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{omitSessionCookie: true})
		_, err := jms.Login(context.Background(), serverForFake(fake), jms.LoginOptions{DisableAuthCache: true})
		if err == nil {
			t.Fatal("Login without jms_sessionid succeeded, want error")
		}
		if !errors.Is(err, jms.ErrAuth) {
			t.Errorf("error %v does not match ErrAuth", err)
		}
		var authErr *jms.AuthError
		if !errors.As(err, &authErr) {
			t.Fatalf("error %v is not *jms.AuthError", err)
		}
		if authErr.Op != "form login" || !strings.Contains(err.Error(), "no session cookie") {
			t.Errorf("AuthError Op=%q message=%q, want form login/no session cookie", authErr.Op, err.Error())
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		fake := newFakeAuthServer(t, authFakeOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := jms.Login(ctx, serverForFake(fake), jms.LoginOptions{DisableAuthCache: true})
		if err == nil {
			t.Fatal("Login with canceled context succeeded, want error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v does not match context.Canceled", err)
		}
		if !errors.Is(err, jms.ErrAuth) {
			t.Errorf("error %v does not match ErrAuth", err)
		}
		var authErr *jms.AuthError
		if !errors.As(err, &authErr) {
			t.Errorf("error %v is not *jms.AuthError", err)
		}
	})
}

func TestSessionErrorClassification(t *testing.T) {
	fake := newFakeAuthServer(t, authFakeOptions{})
	session := loginToFake(t, fake, jms.LoginOptions{DisableAuthCache: true})
	ctx := context.Background()

	t.Run("asset not found", func(t *testing.T) {
		_, err := session.ResolveAsset(ctx, "does-not-exist", "", "")
		if !errors.Is(err, jms.ErrAssetNotFound) {
			t.Errorf("error %v does not match ErrAssetNotFound", err)
		}
		var notFound *jms.AssetNotFoundError
		if !errors.As(err, &notFound) {
			t.Fatalf("error %v is not *jms.AssetNotFoundError", err)
		}
		if notFound.Name != "does-not-exist" {
			t.Errorf("AssetNotFoundError.Name = %q", notFound.Name)
		}
		if !strings.Contains(err.Error(), "does-not-exist") {
			t.Errorf("error %q does not name the missing asset", err.Error())
		}
	})

	t.Run("API 500 matches ErrAPI", func(t *testing.T) {
		fake.setFailAssets(http.StatusInternalServerError)
		defer fake.setFailAssets(0)
		_, err := session.ListAssets(ctx, "", 10)
		if !errors.Is(err, jms.ErrAPI) {
			t.Errorf("error %v does not match ErrAPI", err)
		}
		if errors.Is(err, jms.ErrAuth) {
			t.Errorf("HTTP 500 error %v unexpectedly matches ErrAuth", err)
		}
		var apiErr *jms.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error %v is not *jms.APIError", err)
		}
		if apiErr.StatusCode != http.StatusInternalServerError || apiErr.Method != http.MethodGet || apiErr.Path != "/api/v1/perms/users/self/assets/" {
			t.Errorf("APIError = %+v", apiErr)
		}
	})

	t.Run("API 401 matches ErrAuth", func(t *testing.T) {
		fake.setFailAssets(http.StatusUnauthorized)
		defer fake.setFailAssets(0)
		_, err := session.ListAssets(ctx, "", 10)
		if !errors.Is(err, jms.ErrAuth) {
			t.Errorf("error %v does not match ErrAuth", err)
		}
		if errors.Is(err, jms.ErrAPI) {
			t.Errorf("HTTP 401 error %v unexpectedly matches ErrAPI", err)
		}
		var authErr *jms.AuthError
		if !errors.As(err, &authErr) {
			t.Fatalf("error %v is not *jms.AuthError", err)
		}
		if authErr.StatusCode != http.StatusUnauthorized || !strings.Contains(authErr.Op, "API GET") {
			t.Errorf("AuthError = %+v", authErr)
		}
	})

	t.Run("canceled context on API call", func(t *testing.T) {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := session.ListAssets(canceled, "", 10)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v does not match context.Canceled", err)
		}
		if !errors.Is(err, jms.ErrAPI) {
			t.Errorf("error %v does not match ErrAPI", err)
		}
		var apiErr *jms.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error %v is not *jms.APIError", err)
		}
		if apiErr.StatusCode != 0 {
			t.Errorf("APIError.StatusCode = %d, want 0 for a transport/context failure", apiErr.StatusCode)
		}
	})

	t.Run("connection token failure preserves causes", func(t *testing.T) {
		fake.setFailToken(http.StatusInternalServerError)
		defer fake.setFailToken(0)
		asset := jms.Asset{ID: "asset-web", Name: "web-01", Account: "@USER", Protocol: "ssh"}
		_, err := session.CreateConnectionToken(ctx, asset, "ssh", "web_sftp")
		if !errors.Is(err, jms.ErrConnectionToken) {
			t.Errorf("error %v does not match ErrConnectionToken", err)
		}
		if !errors.Is(err, jms.ErrAPI) {
			t.Errorf("error %v does not match the wrapped ErrAPI", err)
		}
		var tokenErr *jms.ConnectionTokenError
		if !errors.As(err, &tokenErr) {
			t.Fatalf("error %v is not *jms.ConnectionTokenError", err)
		}
		var apiErr *jms.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error %v does not unwrap to *jms.APIError", err)
		}
		if apiErr.StatusCode != http.StatusInternalServerError {
			t.Errorf("wrapped APIError.StatusCode = %d, want 500", apiErr.StatusCode)
		}
	})

	t.Run("connection token validates before requesting", func(t *testing.T) {
		fake.setFailToken(0)
		before := fake.tokenRequestCount()
		_, err := session.CreateConnectionToken(ctx, jms.Asset{Account: "@USER"}, "", "")
		if !errors.Is(err, jms.ErrConnectionToken) {
			t.Errorf("missing asset id error = %v, want ErrConnectionToken", err)
		}
		var tokenErr *jms.ConnectionTokenError
		if !errors.As(err, &tokenErr) {
			t.Errorf("missing asset id error %v is not *jms.ConnectionTokenError", err)
		}
		_, err = session.CreateConnectionToken(ctx, jms.Asset{ID: "asset-web"}, "", "")
		if !errors.Is(err, jms.ErrConnectionToken) {
			t.Errorf("missing account error = %v, want ErrConnectionToken", err)
		}
		if after := fake.tokenRequestCount(); after != before {
			t.Errorf("invalid token requests reached the server: before=%d after=%d", before, after)
		}
	})

	t.Run("session recovers after injected failures", func(t *testing.T) {
		fake.setFailAssets(0)
		assets, err := session.ListAssets(ctx, "", 1)
		if err != nil {
			t.Fatalf("ListAssets after failures: %v", err)
		}
		if len(assets) != 1 {
			t.Errorf("ListAssets limit 1 returned %d assets", len(assets))
		}
	})
}
