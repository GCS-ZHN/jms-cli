package jumpserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
)

func testCacheOptions(t *testing.T) LoginOptions {
	t.Helper()
	return LoginOptions{AuthCacheDir: filepath.Join(t.TempDir(), "auth")}
}

func TestCachedLoginSkipsAuthenticationAcrossSessions(t *testing.T) {
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if rec.method == http.MethodGet && rec.path == assetsPath {
			if auth := rec.header.Get("Authorization"); auth != "Bearer "+testBearer {
				t.Errorf("asset Authorization = %q", auth)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"count": 1, "results": []any{assetJSON("a1", "web-01", "10.0.0.1", "Linux", "Linux")},
			})
			return
		}
		http.NotFound(w, r)
	}))
	opts := testCacheOptions(t)
	var events []AuthEvent
	opts.AuthObserver = func(event AuthEvent) { events = append(events, event) }
	cfg := testConfig(f.baseURL(), "")
	if _, err := Login(context.Background(), cfg, opts); err != nil {
		t.Fatalf("first Login: %v", err)
	}
	if len(events) != 1 || events[0].Kind != AuthEventLogin ||
		!events[0].APILogin || !events[0].WebLogin {
		t.Fatalf("cold Login events = %#v, want one API+web login event", events)
	}
	session, err := Login(context.Background(), cfg, opts)
	if err != nil {
		t.Fatalf("second Login: %v", err)
	}
	if session.SessionID() != testSessionID {
		t.Fatalf("restored SessionID = %q", session.SessionID())
	}
	if len(events) != 1 {
		t.Fatalf("cache-hit Login emitted auth events: %#v", events)
	}
	if got := len(f.requestsTo(http.MethodPost, authLoginPath)); got != 1 {
		t.Fatalf("API login requests = %d, want 1", got)
	}
	if got := len(f.requestsTo(http.MethodGet, formLoginPath)); got != 1 {
		t.Fatalf("form GET requests = %d, want 1", got)
	}
	if got := len(f.requestsTo(http.MethodPost, formLoginPath)); got != 1 {
		t.Fatalf("form POST requests = %d, want 1", got)
	}
	assets, err := session.ListAssets(context.Background(), "", 10)
	if err != nil || len(assets) != 1 {
		t.Fatalf("ListAssets = %v, %v", assets, err)
	}
}

func TestCachedLoginRefreshesOnlyMissingPart(t *testing.T) {
	for _, missing := range []string{"bearer", "cookie"} {
		t.Run(missing, func(t *testing.T) {
			f := newFakeServer(t, authHandler(t, nil))
			opts := testCacheOptions(t)
			cfg := testConfig(f.baseURL(), "")
			if _, err := Login(context.Background(), cfg, opts); err != nil {
				t.Fatalf("initial Login: %v", err)
			}
			store, err := authcache.Open(opts.AuthCacheDir)
			if err != nil {
				t.Fatal(err)
			}
			identity := store.Identity("jms-auth-v1", cfg.BaseURL(), cfg.Username, cfg.Password, cfg.OTPSecret)
			snap, err := store.Load(identity)
			if err != nil {
				t.Fatal(err)
			}
			if missing == "bearer" {
				snap.BearerToken = ""
				snap.BearerExpiresAt = time.Time{}
			} else {
				snap.SessionID = ""
				snap.CSRFToken = ""
				snap.SessionExpiresAt = time.Time{}
			}
			snap.Revision = authcache.NewRevision()
			if saved, err := store.Save(snap); err != nil || !saved {
				t.Fatalf("Save modified snapshot = %v, %v", saved, err)
			}
			apiBefore := len(f.requestsTo(http.MethodPost, authLoginPath))
			formBefore := len(f.requestsTo(http.MethodPost, formLoginPath))
			if _, err := Login(context.Background(), cfg, opts); err != nil {
				t.Fatalf("second Login: %v", err)
			}
			apiAfter := len(f.requestsTo(http.MethodPost, authLoginPath))
			formAfter := len(f.requestsTo(http.MethodPost, formLoginPath))
			if missing == "bearer" {
				if apiAfter != apiBefore+1 || formAfter != formBefore {
					t.Fatalf("missing bearer caused API=%d form=%d new requests", apiAfter-apiBefore, formAfter-formBefore)
				}
			} else if apiAfter != apiBefore || formAfter != formBefore+1 {
				t.Fatalf("missing cookie caused API=%d form=%d new requests", apiAfter-apiBefore, formAfter-formBefore)
			}
		})
	}
}

func TestAPI401RefreshesBearerOnceAndRetriesOriginalRequest(t *testing.T) {
	var mu sync.Mutex
	accepted := ""
	sequence := 0
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case rec.method == http.MethodPost && rec.path == authLoginPath:
			mu.Lock()
			sequence++
			accepted = fmt.Sprintf("bearer-%d", sequence)
			token := accepted
			mu.Unlock()
			writeJSON(w, http.StatusCreated, map[string]any{"token": token})
		case rec.method == http.MethodGet && rec.path == formLoginPath:
			setCSRFCookie(w)
		case rec.method == http.MethodPost && rec.path == formLoginPath:
			setSessionCookie(w)
		case rec.method == http.MethodGet && rec.path == assetsPath:
			mu.Lock()
			ok := rec.header.Get("Authorization") == "Bearer "+accepted
			mu.Unlock()
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "token expired"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"count": 1, "results": []any{}})
		default:
			http.NotFound(w, r)
		}
	})
	opts := testCacheOptions(t)
	var events []AuthEvent
	opts.AuthObserver = func(event AuthEvent) { events = append(events, event) }
	cfg := testConfig(f.baseURL(), "")
	session, err := Login(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	store, err := authcache.Open(opts.AuthCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	identity := store.Identity("jms-auth-v1", cfg.BaseURL(), cfg.Username, cfg.Password, cfg.OTPSecret)
	snap, err := store.Load(identity)
	if err != nil {
		t.Fatal(err)
	}
	// Another process refreshed the cookie while this session still holds the
	// old one. Bearer recovery must preserve that newer cookie.
	snap.SessionID = "cookie-from-other-process"
	snap.Revision = authcache.NewRevision()
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("seed concurrent cookie = %v, %v", saved, err)
	}
	mu.Lock()
	accepted = "server-revoked"
	mu.Unlock()
	if _, err := session.ListAssets(context.Background(), "", 10); err != nil {
		t.Fatalf("ListAssets after server rejection: %v", err)
	}
	if len(events) != 2 || events[1].Kind != AuthEventRefresh ||
		!events[1].APILogin || events[1].WebLogin || events[1].Reason != "api" {
		t.Fatalf("API recovery events = %#v, want initial login plus API refresh", events)
	}
	if got := len(f.requestsTo(http.MethodPost, authLoginPath)); got != 2 {
		t.Fatalf("API login calls = %d, want 2", got)
	}
	if got := len(f.requestsTo(http.MethodPost, formLoginPath)); got != 1 {
		t.Fatalf("form login calls = %d, want unchanged at 1", got)
	}
	if got := len(f.requestsTo(http.MethodGet, assetsPath)); got != 2 {
		t.Fatalf("asset requests = %d, want 2", got)
	}
	updated, err := store.Load(identity)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SessionID != "cookie-from-other-process" ||
		updated.BearerToken != "bearer-2" {
		t.Fatalf("Bearer recovery overwrote newer cookie or saved wrong Bearer: %#v", updated)
	}
}

func TestAPIAuthenticationRetryIsBoundedAndSkips403(t *testing.T) {
	for _, mode := range []string{"always401", "expired403", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				switch {
				case rec.method == http.MethodPost && rec.path == authLoginPath:
					writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
				case rec.method == http.MethodGet && rec.path == formLoginPath:
					setCSRFCookie(w)
				case rec.method == http.MethodPost && rec.path == formLoginPath:
					setSessionCookie(w)
				case rec.method == http.MethodGet && rec.path == assetsPath:
					switch mode {
					case "always401":
						writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "no"})
					case "expired403":
						writeJSON(w, http.StatusForbidden, map[string]any{"code": "token_expired"})
					default:
						writeJSON(w, http.StatusForbidden, map[string]any{"detail": "permission denied"})
					}
				default:
					http.NotFound(w, r)
				}
			})
			opts := testCacheOptions(t)
			cfg := testConfig(f.baseURL(), "")
			session, err := Login(context.Background(), cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			_, err = session.ListAssets(context.Background(), "", 10)
			if err == nil {
				t.Fatal("ListAssets unexpectedly succeeded")
			}
			apiCalls := len(f.requestsTo(http.MethodPost, authLoginPath))
			assetCalls := len(f.requestsTo(http.MethodGet, assetsPath))
			if mode != "forbidden" {
				if apiCalls != 2 || assetCalls != 2 {
					t.Fatalf("repeated 401 caused API=%d asset=%d calls, want 2 and 2", apiCalls, assetCalls)
				}
			} else if apiCalls != 1 || assetCalls != 1 {
				t.Fatalf("403 caused API=%d asset=%d calls, want 1 and 1", apiCalls, assetCalls)
			}
		})
	}
}

func TestConcurrentRequestsAdoptInFlightBearerRefresh(t *testing.T) {
	loginStarted := make(chan struct{})
	releaseLogin := make(chan struct{})
	emptyAuthSeen := make(chan struct{}, 8)
	var mu sync.Mutex
	emptyAuthRequests := 0
	loginCalls := 0
	assetsPath := "/api/v1/perms/users/self/assets/"
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case rec.method == http.MethodPost && rec.path == authLoginPath:
			mu.Lock()
			loginCalls++
			first := loginCalls == 1
			mu.Unlock()
			if first {
				close(loginStarted)
				<-releaseLogin
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case rec.method == http.MethodGet && rec.path == assetsPath:
			if rec.header.Get("Authorization") != "Bearer "+testBearer {
				if rec.header.Get("Authorization") == "" {
					mu.Lock()
					emptyAuthRequests++
					mu.Unlock()
					select {
					case emptyAuthSeen <- struct{}{}:
					default:
					}
				}
				writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "token expired"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
		default:
			t.Errorf("unexpected request %s %s", rec.method, rec.path)
			http.NotFound(w, r)
		}
	})
	// A restored session has autoRefresh enabled from handed credentials but
	// no persistent cache, so refresh goes straight to the API login.
	session, err := RestoreSession(SessionState{
		BaseURL: f.baseURL(), BearerToken: "revoked-bearer", SessionID: testSessionID,
		Username: testUsername, Password: testPassword,
	})
	if err != nil {
		t.Fatalf("RestoreSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	firstErr := make(chan error, 1)
	go func() {
		_, err := session.ListAssets(ctx, "", 1)
		firstErr <- err
	}()
	select {
	case <-loginStarted:
	case <-ctx.Done():
		t.Fatal("first refresh did not reach API login")
	}
	// The first request has emptied the in-memory Bearer while its API login
	// is in flight. Concurrent requests must wait for and adopt that refresh
	// instead of sending no Authorization header and failing.
	const concurrent = 4
	errs := make(chan error, concurrent)
	for i := 0; i < concurrent; i++ {
		go func() {
			_, err := session.ListAssets(ctx, "", 1)
			errs <- err
		}()
	}
	for i := 0; i < concurrent; i++ {
		select {
		case <-emptyAuthSeen:
		case <-ctx.Done():
			t.Fatal("concurrent requests did not reach the empty-bearer window")
		}
	}
	close(releaseLogin)
	if err := <-firstErr; err != nil {
		t.Fatalf("first ListAssets: %v", err)
	}
	for i := 0; i < concurrent; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent ListAssets %d: %v", i, err)
		}
	}
	mu.Lock()
	gotLogins := loginCalls
	gotEmpty := emptyAuthRequests
	mu.Unlock()
	if gotLogins != 1 {
		t.Fatalf("API login calls = %d, want 1", gotLogins)
	}
	if gotEmpty != concurrent {
		t.Fatalf("empty-Authorization asset requests = %d, want %d", gotEmpty, concurrent)
	}
}

func TestConcurrentColdLoginPerformsOneAuthentication(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var apiLogins atomic.Int32
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case rec.method == http.MethodPost && rec.path == authLoginPath:
			if apiLogins.Add(1) == 1 {
				once.Do(func() {
					close(started)
					<-release
				})
			}
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case rec.method == http.MethodGet && rec.path == formLoginPath:
			setCSRFCookie(w)
		case rec.method == http.MethodPost && rec.path == formLoginPath:
			setSessionCookie(w)
		default:
			http.NotFound(w, r)
		}
	})
	opts := testCacheOptions(t)
	cfg := testConfig(f.baseURL(), "")
	first := make(chan error, 1)
	go func() {
		_, err := Login(context.Background(), cfg, opts)
		first <- err
	}()
	<-started
	secondCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := Login(secondCtx, cfg, opts)
		second <- err
	}()
	time.Sleep(80 * time.Millisecond)
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first Login: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second Login: %v", err)
	}
	if apiLogins.Load() != 1 {
		t.Fatalf("concurrent cold Login made %d API logins", apiLogins.Load())
	}
	if got := len(f.requestsTo(http.MethodPost, formLoginPath)); got != 1 {
		t.Fatalf("concurrent cold Login made %d form logins", got)
	}
}

func TestRefreshSessionReauthenticatesAndAdoptsConcurrentReplacement(t *testing.T) {
	var mu sync.Mutex
	apiSequence := 0
	sessionSequence := 0
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case rec.method == http.MethodPost && rec.path == authLoginPath:
			mu.Lock()
			apiSequence++
			token := fmt.Sprintf("bearer-%d", apiSequence)
			mu.Unlock()
			writeJSON(w, http.StatusCreated, map[string]any{"token": token})
		case rec.method == http.MethodGet && rec.path == formLoginPath:
			setCSRFCookie(w)
		case rec.method == http.MethodPost && rec.path == formLoginPath:
			mu.Lock()
			sessionSequence++
			sid := fmt.Sprintf("session-%d", sessionSequence)
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: sid, Path: "/"})
		default:
			http.NotFound(w, r)
		}
	})
	opts := testCacheOptions(t)
	var events []AuthEvent
	opts.AuthObserver = func(event AuthEvent) { events = append(events, event) }
	cfg := testConfig(f.baseURL(), "")
	sess, err := Login(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	store, err := authcache.Open(opts.AuthCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	identity := store.Identity("jms-auth-v1", cfg.BaseURL(), cfg.Username, cfg.Password, cfg.OTPSecret)
	old := sess.SessionID()
	refresher, ok := sess.(*session)
	if !ok {
		t.Fatal("Login did not return the concrete cache-capable session")
	}
	if err := refresher.RefreshSession(context.Background(), old); err != nil {
		t.Fatalf("RefreshSession: %v", err)
	}
	if len(events) != 2 || events[1].Kind != AuthEventRefresh ||
		!events[1].APILogin || !events[1].WebLogin ||
		events[1].Reason != "websocket_cookie" {
		t.Fatalf("refresh events = %#v, want one full reauthentication event", events)
	}
	if got := sess.SessionID(); got != "session-2" || got == old {
		t.Fatalf("session cookie after refresh = %q", got)
	}
	if got := len(f.requestsTo(http.MethodPost, authLoginPath)); got != 2 {
		t.Fatalf("session refresh API logins = %d, want 2 (full reauthentication)", got)
	}
	if got := len(f.requestsTo(http.MethodPost, formLoginPath)); got != 2 {
		t.Fatalf("session refresh form logins = %d, want 2", got)
	}
	records := f.records()
	if len(records) < 3 {
		t.Fatalf("recorded requests = %d, want refresh sequence", len(records))
	}
	tail := records[len(records)-3:]
	if tail[0].method != http.MethodPost || tail[0].path != authLoginPath ||
		tail[1].method != http.MethodGet || tail[1].path != formLoginPath ||
		tail[2].method != http.MethodPost || tail[2].path != formLoginPath {
		t.Fatalf("refresh order = %s %s, %s %s, %s %s; want API then form",
			tail[0].method, tail[0].path, tail[1].method, tail[1].path, tail[2].method, tail[2].path)
	}
	updated, err := store.Load(identity)
	if err != nil {
		t.Fatal(err)
	}
	if updated.BearerToken != "bearer-2" || updated.SessionID != "session-2" {
		t.Fatalf("refreshed snapshot = %#v", updated)
	}
	before := len(f.records())
	if err := refresher.RefreshSession(context.Background(), old); err != nil {
		t.Fatalf("second RefreshSession: %v", err)
	}
	if got := len(f.records()); got != before {
		t.Fatalf("refresh adopted no cached replacement: requests grew from %d to %d", before, got)
	}
	if len(events) != 2 {
		t.Fatalf("adopted refresh emitted auth events: %#v", events)
	}
	if sess.SessionID() != "session-2" {
		t.Fatalf("session did not adopt cached replacement: %q", sess.SessionID())
	}
}

func TestExpiredCachedBearerIsNotUsed(t *testing.T) {
	f := newFakeServer(t, authHandler(t, nil))
	opts := testCacheOptions(t)
	cfg := testConfig(f.baseURL(), "")
	session, err := Login(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	store, err := authcache.Open(opts.AuthCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	identity := store.Identity("jms-auth-v1", cfg.BaseURL(), cfg.Username, cfg.Password, cfg.OTPSecret)
	snap, err := store.Load(identity)
	if err != nil {
		t.Fatal(err)
	}
	snap.BearerExpiresAt = time.Now().Add(-time.Minute)
	snap.Revision = authcache.NewRevision()
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("Save = %v, %v", saved, err)
	}
	if _, err := Login(context.Background(), cfg, opts); err != nil {
		t.Fatalf("Login with expired bearer: %v", err)
	}
	if got := len(f.requestsTo(http.MethodPost, authLoginPath)); got != 2 {
		t.Fatalf("expired bearer caused %d total API logins, want 2", got)
	}
	if session == nil {
		t.Fatal("missing session")
	}
}

func TestAuthTokenExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	if got := authTokenExpiry(map[string]any{"expires_in": float64(90)}, now); !got.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("expires_in = %v", got)
	}
	if got := authTokenExpiry(map[string]any{"expires_at": "2030-01-02T03:04:05Z"}, now); got.Year() != 2030 {
		t.Fatalf("expires_at = %v", got)
	}
	if got := authTokenExpiry(map[string]any{"expiration": "not a time"}, now); !got.IsZero() {
		t.Fatalf("malformed expiration = %v, want zero", got)
	}
}

func TestCacheUnavailableStillLogsIn(t *testing.T) {
	f := newFakeServer(t, authHandler(t, nil))
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := LoginOptions{AuthCacheDir: filepath.Join(blocker, "auth")}
	if _, err := Login(context.Background(), testConfig(f.baseURL(), ""), opts); err != nil {
		t.Fatalf("Login with unavailable cache: %v", err)
	}
}
