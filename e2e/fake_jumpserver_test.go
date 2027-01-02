package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// This file implements a self-contained fake JumpServer + fake KoKo SSH server
// for CLI-level black-box tests. It is test-only evidence: it proves the CLI
// honors the documented protocol and output contract, NOT that a real
// JumpServer accepts it. Live evidence comes from cli_live_test.go.

const fakeOTPSecret = "JBSWY3DPEHPK3PXP" // public RFC 6238 sample secret, not real

// totpAt computes an RFC 6238 SHA-1 / 6-digit / 30s TOTP code.
func totpAt(secret string, at time.Time) (string, error) {
	secret = strings.ToUpper(strings.TrimSpace(secret))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		return "", fmt.Errorf("decode otp secret: %w", err)
	}
	counter := uint64(at.Unix() / 30)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f)<<24 |
		uint32(sum[offset+1]&0xff)<<16 |
		uint32(sum[offset+2]&0xff)<<8 |
		uint32(sum[offset+3]&0xff)) % 1_000_000
	return fmt.Sprintf("%06d", code), nil
}

// validTOTP accepts the current step and one step either side to avoid flakes
// around the 30-second boundary.
func validTOTP(secret, code string) bool {
	now := time.Now()
	for _, delta := range []time.Duration{0, -30 * time.Second, 30 * time.Second} {
		want, err := totpAt(secret, now.Add(delta))
		if err == nil && subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return true
		}
	}
	return false
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// fakeAsset is one authorized asset served by the fake JumpServer.
type fakeAsset struct {
	ID        string
	Name      string
	Address   string
	Platform  string
	Type      string
	OrgID     string
	Accounts  []map[string]any
	Protocols []map[string]any
}

func defaultFakeAssets() []fakeAsset {
	return []fakeAsset{
		{
			ID: "11111111-1111-1111-1111-111111111111", Name: "web-01", Address: "10.0.0.11",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "@USER", "username": "root", "id": "acc-1"}},
			Protocols: []map[string]any{{"name": "ssh", "id": "proto-1"}},
		},
		{
			ID: "22222222-2222-2222-2222-222222222222", Name: "db-01", Address: "10.0.0.12",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "deploy", "username": "deploy", "id": "acc-2"}},
			Protocols: []map[string]any{{"name": "rdp", "id": "proto-rdp"}, {"name": "ssh", "id": "proto-ssh"}},
		},
		{
			ID: "33333333-3333-3333-3333-333333333333", Name: "web", Address: "10.0.0.13",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "@USER", "username": "root", "id": "acc-3"}},
			Protocols: []map[string]any{{"name": "ssh", "id": "proto-3"}},
		},
		{
			ID: "44444444-4444-4444-4444-444444444444", Name: "example-asset", Address: "10.0.0.14",
			Platform: "Linux", Type: "Linux", OrgID: "org-1",
			Accounts:  []map[string]any{{"alias": "@USER", "username": "root", "id": "acc-4"}},
			Protocols: []map[string]any{{"name": "ssh", "id": "proto-4"}},
		},
	}
}

type tokenRequest struct {
	Asset         string `json:"asset"`
	Account       string `json:"account"`
	Protocol      string `json:"protocol"`
	ConnectMethod string `json:"connect_method"`
}

// fakeJumpServer is an httptest-backed JumpServer REST/form-auth fake.
type fakeJumpServer struct {
	t       *testing.T
	server  *httptest.Server
	koko    *fakeKoko
	assets  []fakeAsset
	options fakeOptions

	mu             sync.Mutex
	username       string
	password       string
	otpSecret      string
	bearer         string
	csrf           string
	sessionID      string
	mfaOK          bool
	mfaIssued      int
	authCalls      int
	challengeCodes []string
	tokenRequests  []tokenRequest
	listQueries    []string
	issuedTokens   []string
	unexpected     []string
	violations     []string
	expiredBearer  bool
}

type fakeOptions struct {
	requireMFA        bool
	mfaField          string // "both" (default), "code", or "error"
	omitSessionCookie bool   // form login never sets jms_sessionid
	expireBearer      bool   // assets/token APIs answer 401
	failForm          bool   // form POST fails with HTTP 403
}

func newFakeJumpServer(t *testing.T, opts fakeOptions) *fakeJumpServer {
	t.Helper()
	if opts.mfaField == "" {
		opts.mfaField = "both"
	}
	f := &fakeJumpServer{
		t:         t,
		assets:    defaultFakeAssets(),
		options:   opts,
		username:  "alice",
		password:  "S3cret-Pass-" + randomHex(6),
		otpSecret: fakeOTPSecret,
		bearer:    "bearer-" + randomHex(12),
		csrf:      "csrf-" + randomHex(12),
		sessionID: "sess-" + randomHex(12),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeJumpServer) URL() string { return f.server.URL }

// attachKoko wires the fake SSH endpoint that connection tokens are issued
// for. It must be called before any exec test runs.
func (f *fakeJumpServer) attachKoko(k *fakeKoko) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.koko = k
}

// liveSecrets returns every credential-like value this fake issued so tests
// can assert none of them ever appears in CLI output.
func (f *fakeJumpServer) liveSecrets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	secs := []string{f.password, f.otpSecret, f.bearer, f.sessionID, f.csrf}
	if f.koko != nil {
		for _, v := range f.koko.allTokenValues() {
			secs = append(secs, v)
		}
	}
	return secs
}

func (f *fakeJumpServer) violation(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.violations = append(f.violations, fmt.Sprintf(format, args...))
}

func (f *fakeJumpServer) recordUnexpected(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unexpected = append(f.unexpected, r.Method+" "+r.URL.Path)
}

func (f *fakeJumpServer) assertClean(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.violations) > 0 {
		t.Errorf("fake JumpServer protocol violations:\n  %s", strings.Join(f.violations, "\n  "))
	}
	if len(f.unexpected) > 0 {
		t.Errorf("unexpected requests to fake JumpServer: %v", f.unexpected)
	}
}

func (f *fakeJumpServer) tokenRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tokenRequests)
}

func (f *fakeJumpServer) lastTokenRequest(t *testing.T) tokenRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tokenRequests) == 0 {
		t.Fatalf("no connection-token request was recorded")
	}
	return f.tokenRequests[len(f.tokenRequests)-1]
}

func (f *fakeJumpServer) authCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authCalls
}

func (f *fakeJumpServer) lastListQuery() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.listQueries) == 0 {
		return ""
	}
	return f.listQueries[len(f.listQueries)-1]
}

func (f *fakeJumpServer) challengeSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.challengeCodes...)
}

func (f *fakeJumpServer) kokoCommands() []string {
	f.mu.Lock()
	k := f.koko
	f.mu.Unlock()
	if k == nil {
		return nil
	}
	return k.recordedCommands()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeJumpServer) handle(w http.ResponseWriter, r *http.Request) {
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
		f.recordUnexpected(r)
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "not found: " + r.URL.Path})
	}
}

func (f *fakeJumpServer) handleAPILogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		f.violation("API login used %s, want POST", r.Method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.violation("API login body is not JSON: %v", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authCalls++
	if body.Username != f.username || body.Password != f.password {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "Invalid username or password"})
		return
	}
	if f.options.requireMFA && !f.mfaOK {
		resp := map[string]any{}
		switch f.options.mfaField {
		case "code":
			resp["code"] = "mfa_required"
		case "error":
			resp["error"] = "mfa_required"
		default:
			resp["code"] = "mfa_required"
			resp["error"] = "mfa_required"
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	f.mfaOK = false // a completed login consumes the MFA grant
	writeJSON(w, http.StatusOK, map[string]any{"token": f.bearer})
}

func (f *fakeJumpServer) handleMFAChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		f.violation("MFA challenge used %s, want POST", r.Method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var body struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.violation("MFA challenge body is not JSON: %v", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.challengeCodes = append(f.challengeCodes, body.Code)
	if body.Type != "otp" {
		f.violation("MFA challenge type = %q, want otp", body.Type)
		writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "invalid type"})
		return
	}
	if !validTOTP(f.otpSecret, body.Code) {
		f.violation("MFA challenge received an invalid TOTP code")
		writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "invalid otp"})
		return
	}
	f.mfaOK = true
	f.mfaIssued++
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (f *fakeJumpServer) handleFormLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: f.csrf, Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "csrftoken", Value: f.csrf, Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<form method="post"><input type="hidden" name="csrfmiddlewaretoken" value="`+f.csrf+`"></form>`)
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			f.violation("form login ParseForm: %v", err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if f.options.failForm {
			f.violation("form login reached server with failForm enabled")
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		uname, pass := f.username, f.password
		csrf := f.csrf
		sess := f.sessionID
		omit := f.options.omitSessionCookie
		f.mu.Unlock()
		gotCSRF := r.PostFormValue("csrfmiddlewaretoken")
		if gotCSRF == "" {
			if c, err := r.Cookie("jms_csrftoken"); err == nil {
				gotCSRF = c.Value
			}
		}
		if gotCSRF != csrf {
			f.violation("form login csrfmiddlewaretoken mismatch (got %q, want %q)", gotCSRF, csrf)
			http.Error(w, "CSRF verification failed", http.StatusForbidden)
			return
		}
		ref := r.Header.Get("Referer")
		if !strings.Contains(ref, "/core/auth/login/") {
			f.violation("form login missing Referer %q containing /core/auth/login/", ref)
			http.Error(w, "missing referer", http.StatusForbidden)
			return
		}
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			f.violation("form login Content-Type = %q, want application/x-www-form-urlencoded", ct)
		}
		if r.PostFormValue("username") != uname || r.PostFormValue("password") != pass {
			f.violation("form login received wrong credentials")
			http.Error(w, "invalid credentials", http.StatusForbidden)
			return
		}
		if !omit {
			http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: sess, Path: "/", HttpOnly: true})
		}
		http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: csrf, Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	default:
		f.violation("form login used %s", r.Method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *fakeJumpServer) checkBearer(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	expired := f.options.expireBearer
	f.mu.Unlock()
	if expired {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "token expired"})
		return false
	}
	if r.Header.Get("Authorization") != "Bearer "+f.bearer {
		f.violation("API %s %s missing/wrong bearer token", r.Method, r.URL.Path)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
		return false
	}
	return true
}

func (f *fakeJumpServer) handleListAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.violation("list assets used %s", r.Method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	q := r.URL.Query()
	f.mu.Lock()
	f.listQueries = append(f.listQueries, r.URL.RawQuery)
	f.mu.Unlock()
	search := strings.ToLower(q.Get("search"))
	limit := 100
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			limit = n
		}
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
		}
	}
	filtered := make([]fakeAsset, 0, len(f.assets))
	for _, a := range f.assets {
		if search != "" && !strings.Contains(strings.ToLower(a.Name), search) && !strings.Contains(strings.ToLower(a.Address), search) {
			continue
		}
		filtered = append(filtered, a)
	}
	results := make([]map[string]any, 0)
	for i := offset; i < len(filtered) && i < offset+limit; i++ {
		a := filtered[i]
		results = append(results, map[string]any{
			"id":       a.ID,
			"name":     a.Name,
			"address":  a.Address,
			"platform": map[string]any{"name": a.Platform},
			"type":     a.Type,
			"org_id":   a.OrgID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(filtered), "results": results})
}

func (f *fakeJumpServer) findAsset(id string) (fakeAsset, bool) {
	for _, a := range f.assets {
		if a.ID == id {
			return a, true
		}
	}
	return fakeAsset{}, false
}

func (f *fakeJumpServer) handleAssetDetail(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		f.violation("asset detail used %s", r.Method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	a, ok := f.findAsset(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "asset not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":               a.ID,
		"name":             a.Name,
		"address":          a.Address,
		"platform":         map[string]any{"name": a.Platform},
		"type":             a.Type,
		"org_id":           a.OrgID,
		"permed_accounts":  a.Accounts,
		"permed_protocols": a.Protocols,
	})
}

func (f *fakeJumpServer) handleConnectionToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		f.violation("connection-token used %s", r.Method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !f.checkBearer(w, r) {
		return
	}
	var req tokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.violation("connection-token body is not JSON: %v", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	f.mu.Lock()
	f.tokenRequests = append(f.tokenRequests, req)
	f.mu.Unlock()
	if _, ok := f.findAsset(req.Asset); !ok {
		f.violation("connection-token unknown asset %q", req.Asset)
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "unknown asset"})
		return
	}
	if req.Account == "" {
		f.violation("connection-token missing account")
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing account"})
		return
	}
	if req.Protocol != "ssh" || req.ConnectMethod != "web_cli" {
		f.violation("connection-token protocol/connect_method = %q/%q, want ssh/web_cli", req.Protocol, req.ConnectMethod)
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "bad protocol"})
		return
	}
	id := fmt.Sprintf("tok-%s", randomHex(8))
	value := "tokvalue-" + randomHex(12)
	f.mu.Lock()
	f.issuedTokens = append(f.issuedTokens, value)
	f.mu.Unlock()
	f.mu.Lock()
	koko := f.koko
	f.mu.Unlock()
	if koko == nil {
		f.violation("connection-token requested but no fake KoKo is attached")
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "koko unavailable"})
		return
	}
	if err := koko.addToken(id, value); err != nil {
		f.violation("koko fake unavailable: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "koko unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "value": value})
}

// ---- fake KoKo SSH server --------------------------------------------------

// fakeKoko is a minimal SSH server that authenticates JMS-{tokenID} / tokenValue
// and serves exec channels by running commands through /bin/sh.
type fakeKoko struct {
	t        *testing.T
	listener net.Listener
	addr     string
	workDir  string

	mu       sync.Mutex
	tokens   map[string]string // token ID -> token value; deleted on first use
	allVals  []string
	commands []string
	reject   int
	closed   bool
	conns    map[net.Conn]struct{}
}

func startFakeKoko(t *testing.T, addr, workDir string) (*fakeKoko, error) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	k := &fakeKoko{
		t:        t,
		listener: ln,
		addr:     ln.Addr().String(),
		workDir:  workDir,
		tokens:   make(map[string]string),
		conns:    make(map[net.Conn]struct{}),
	}
	go k.acceptLoop()
	t.Cleanup(k.Close)
	return k, nil
}

func (k *fakeKoko) addToken(id, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return fmt.Errorf("fake koko is closed")
	}
	k.tokens[id] = value
	k.allVals = append(k.allVals, value)
	return nil
}

func (k *fakeKoko) allTokenValues() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := append([]string(nil), k.allVals...)
	return out
}

func (k *fakeKoko) recordedCommands() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.commands...)
}

func (k *fakeKoko) Close() {
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return
	}
	k.closed = true
	k.mu.Unlock()
	_ = k.listener.Close()
	k.mu.Lock()
	for c := range k.conns {
		_ = c.Close()
	}
	k.mu.Unlock()
}

func (k *fakeKoko) acceptLoop() {
	for {
		conn, err := k.listener.Accept()
		if err != nil {
			return
		}
		k.mu.Lock()
		if k.closed {
			k.mu.Unlock()
			_ = conn.Close()
			return
		}
		k.conns[conn] = struct{}{}
		k.mu.Unlock()
		go k.handleConn(conn)
	}
}

func (k *fakeKoko) handleConn(nc net.Conn) {
	defer func() {
		k.mu.Lock()
		delete(k.conns, nc)
		k.mu.Unlock()
		_ = nc.Close()
	}()

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			user := c.User()
			if !strings.HasPrefix(user, "JMS-") {
				k.recordReject("bad ssh username format")
				return nil, fmt.Errorf("invalid username")
			}
			id := strings.TrimPrefix(user, "JMS-")
			k.mu.Lock()
			want, ok := k.tokens[id]
			if ok {
				delete(k.tokens, id) // tokens are one-use
			}
			k.mu.Unlock()
			if !ok || subtle.ConstantTimeCompare(pass, []byte(want)) != 1 {
				k.recordReject("invalid or reused token credentials")
				return nil, fmt.Errorf("invalid token")
			}
			return &ssh.Permissions{}, nil
		},
	}
	// Ephemeral host key per connection mirrors KoKo's unverified key model.
	_, priv, err := newEphemeralEd25519Key()
	if err != nil {
		k.t.Errorf("fake koko: generate host key: %v", err)
		return
	}
	cfg.AddHostKey(priv)

	sconn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()
	go func() {
		for req := range reqs {
			ok := req.Type == "keepalive@openssh.com"
			if req.WantReply {
				_ = req.Reply(ok, nil)
			}
		}
	}()
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		go k.handleSession(ch, chReqs)
	}
}

func (k *fakeKoko) recordReject(reason string) {
	k.mu.Lock()
	k.reject++
	k.mu.Unlock()
}

func (k *fakeKoko) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer ch.Close()

	for req := range reqs {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			if !req.WantReply {
				// x/crypto always wants a reply for exec; ignore odd clients.
			}
			_ = req.Reply(true, nil)
			k.mu.Lock()
			k.commands = append(k.commands, payload.Command)
			k.mu.Unlock()
			cmdStr := payload.Command
			go func() {
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr)
				cmd.Dir = k.workDir
				cmd.Env = []string{
					"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
					"HOME=" + k.workDir,
					"TMPDIR=" + k.workDir,
					"LANG=C",
					"LC_ALL=C",
				}
				cmd.Stdout = ch
				cmd.Stderr = ch.Stderr()
				err := cmd.Run()
				code := 0
				if err != nil {
					code = exitCodeOf(err)
					if code < 0 {
						code = 1
					}
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
				_ = ch.CloseWrite()
				_ = ch.Close()
				cancel()
			}()
		case "env":
			_ = req.Reply(true, nil)
		case "pty-req":
			// P0 exec must not allocate a PTY; reject it and record the deviation.
			k.t.Errorf("fake koko: exec requested a PTY (P0 exec must use an SSH exec channel, not a PTY)")
			_ = req.Reply(false, nil)
		case "signal":
			cancel() // kills the CommandContext child
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
	cancel()
}

// newEphemeralEd25519Key returns a throwaway SSH host key. Tests deliberately
// do not pin it, matching KoKo's ephemeral host key trust model in P0.
func newEphemeralEd25519Key() (ssh.PublicKey, ssh.Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, nil, err
	}
	return signer.PublicKey(), signer, nil
}
