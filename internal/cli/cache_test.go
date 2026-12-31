package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/authcache"
)

func seedCache(t *testing.T, dir, alias string) {
	t.Helper()
	store, err := authcache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := store.Epoch()
	if err != nil {
		t.Fatal(err)
	}
	identity := store.Identity("test", alias)
	snap := authcache.Snapshot{
		Server: alias, BaseURL: "https://jump.example.com", Username: "alice",
		SessionID: "session-secret", BearerToken: "bearer-secret",
		Revision: authcache.NewRevision(), CookieRevision: authcache.NewRevision(),
		Epoch: epoch, Identity: identity,
	}
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("Save = %v, %v", saved, err)
	}
}

func TestCacheStatusAndClearCommands(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "jms", "auth")
	t.Setenv("XDG_CACHE_HOME", root)
	// Windows resolves the user cache through LOCALAPPDATA when XDG is not
	// consulted; point both at the same isolated root.
	t.Setenv("LOCALAPPDATA", root)
	seedCache(t, dir, "prod")
	seedCache(t, dir, "staging")
	h := newHarness(t)

	if code := h.run("cache", "status"); code != ExitOK {
		t.Fatalf("cache status exit = %d, stderr=%q", code, h.errOut())
	}
	out := h.out()
	for _, want := range []string{"SERVER", "prod", "staging", "https://jump.example.com", "alice", "cookie", "api"} {
		if !strings.Contains(out, want) {
			t.Errorf("cache status output missing %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"session-secret", "bearer-secret"} {
		if strings.Contains(out, secret) || strings.Contains(h.errOut(), secret) {
			t.Errorf("cache status leaked %q", secret)
		}
	}

	if code := h.run("cache", "status", "prod"); code != ExitOK {
		t.Fatalf("filtered status exit = %d", code)
	}
	if strings.Contains(h.out(), "staging") || !strings.Contains(h.out(), "prod") {
		t.Fatalf("filtered status output:\n%s", h.out())
	}

	if code := h.run("cache", "clear", "prod"); code != ExitOK {
		t.Fatalf("cache clear exit = %d, stderr=%q", code, h.errOut())
	}
	if got := h.out(); !strings.Contains(got, "Cleared 1") {
		t.Fatalf("cache clear output = %q", got)
	}
	if code := h.run("cache", "status"); code != ExitOK {
		t.Fatalf("status after clear exit = %d", code)
	}
	if strings.Contains(h.out(), "prod") || !strings.Contains(h.out(), "staging") {
		t.Fatalf("status after filtered clear:\n%s", h.out())
	}
}
