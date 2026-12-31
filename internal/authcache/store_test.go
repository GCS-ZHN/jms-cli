package authcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "auth"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store
}

func testSnapshot(t *testing.T, store *Store, alias string) Snapshot {
	t.Helper()
	identity := store.Identity("https://jump.example.com", alias, "password")
	epoch, err := store.Epoch()
	if err != nil {
		t.Fatalf("Epoch: %v", err)
	}
	return Snapshot{
		Server: alias, BaseURL: "https://jump.example.com", Username: alias,
		SessionID: "session-secret", CSRFToken: "csrf-secret",
		BearerToken: "bearer-secret", Revision: NewRevision(),
		CookieRevision: NewRevision(), Epoch: epoch, Identity: identity,
	}
}

func TestRoundTripAndPermissions(t *testing.T) {
	store := openTestStore(t)
	snap := testSnapshot(t, store, "prod")
	saved, err := store.Save(snap)
	if err != nil || !saved {
		t.Fatalf("Save = %v, %v; want true, nil", saved, err)
	}
	got, err := store.Load(snap.Identity)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.SessionID != snap.SessionID || got.BearerToken != snap.BearerToken ||
		got.CSRFToken != snap.CSRFToken || got.Server != "prod" ||
		got.Epoch != snap.Epoch {
		t.Fatalf("loaded snapshot mismatch: %#v", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(store.dir, store.fileName(snap.Identity)))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("record mode = %o, want 600", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(store.dir)
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("directory mode = %o, want 700", dirInfo.Mode().Perm())
		}
	}
	statuses, err := StatusList(store.dir)
	if err != nil || len(statuses) != 1 {
		t.Fatalf("StatusList = %v, %v", statuses, err)
	}
	if !statuses[0].Session || !statuses[0].Bearer {
		t.Fatalf("status did not report both states: %#v", statuses[0])
	}
}

func TestIdentityIsStableAndSeparatesAccounts(t *testing.T) {
	store := openTestStore(t)
	a := store.Identity("https://jump.example.com", "alice", "one")
	b := store.Identity("https://jump.example.com", "alice", "two")
	if a == "" || a != store.Identity("https://jump.example.com", "alice", "one") {
		t.Fatal("identity is not stable")
	}
	if a == b {
		t.Fatal("credential change did not change identity")
	}
}

func TestCorruptAndWrongKeyAreMisses(t *testing.T) {
	store := openTestStore(t)
	snap := testSnapshot(t, store, "prod")
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("Save = %v, %v", saved, err)
	}
	record := filepath.Join(store.dir, store.fileName(snap.Identity))
	if err := os.WriteFile(record, []byte("not an encrypted record"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(snap.Identity); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load corrupt error = %v, want ErrNotFound", err)
	}
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("Save after corrupt = %v, %v", saved, err)
	}
	key := make([]byte, keySize)
	if _, err := os.ReadFile(filepath.Join(store.dir, "key")); err != nil {
		t.Fatal(err)
	}
	for i := range key {
		key[i] = byte(i + 1)
	}
	if err := os.WriteFile(filepath.Join(store.dir, "key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	other, err := Open(store.dir)
	if err != nil {
		t.Fatalf("Open with replacement key: %v", err)
	}
	if _, err := other.Load(snap.Identity); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load with wrong key = %v, want ErrNotFound", err)
	}
}

func TestClearRetiresPendingWriters(t *testing.T) {
	store := openTestStore(t)
	pending := testSnapshot(t, store, "prod")
	if saved, err := store.Save(pending); err != nil || !saved {
		t.Fatalf("initial Save = %v, %v", saved, err)
	}
	other := testSnapshot(t, store, "other")
	if saved, err := store.Save(other); err != nil || !saved {
		t.Fatalf("second Save = %v, %v", saved, err)
	}
	removed, err := store.Clear("prod")
	if err != nil || removed != 1 {
		t.Fatalf("Clear = %d, %v; want 1, nil", removed, err)
	}
	if _, err := store.Load(pending.Identity); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cleared record Load = %v, want ErrNotFound", err)
	}
	if _, err := store.Load(other.Identity); err != nil {
		t.Fatalf("other server record was removed: %v", err)
	}
	if saved, err := store.Save(pending); err != nil || saved {
		t.Fatalf("stale Save = %v, %v; want false, nil", saved, err)
	}
	epoch, err := store.Epoch()
	if err != nil {
		t.Fatal(err)
	}
	pending.Epoch = epoch
	pending.Revision = NewRevision()
	if saved, err := store.Save(pending); err != nil || !saved {
		t.Fatalf("Save with current epoch = %v, %v", saved, err)
	}
}

func TestLockSerializesAndHonorsContext(t *testing.T) {
	store := openTestStore(t)
	release, err := store.Lock(context.Background(), "identity")
	if err != nil {
		t.Fatalf("first Lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := store.Lock(ctx, "identity"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended Lock error = %v, want deadline", err)
	}
	release()
	releaseAgain, err := store.Lock(context.Background(), "identity")
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	releaseAgain()
}

func TestDefaultDirAndMissingStatus(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cache")
	t.Setenv("XDG_CACHE_HOME", root)
	// Windows resolves the user cache through LOCALAPPDATA when XDG is not
	// consulted; point both at the same isolated root.
	t.Setenv("LOCALAPPDATA", root)
	dir, err := DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "jms", "auth"); dir != want {
		t.Fatalf("DefaultDir = %q, want %q", dir, want)
	}
	statuses, err := StatusList(dir)
	if err != nil || len(statuses) != 0 {
		t.Fatalf("StatusList(missing) = %v, %v", statuses, err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatusList created cache directory: %v", err)
	}
	if removed, err := ClearDir(dir, ""); err != nil || removed != 0 {
		t.Fatalf("ClearDir(missing) = %d, %v", removed, err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ClearDir created cache directory: %v", err)
	}
}

func TestRejectsSymlinkCacheDirectory(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "auth")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Open(link); err == nil {
		t.Fatal("Open accepted a symlink cache directory")
	}
	if _, err := StatusList(link); err == nil {
		t.Fatal("StatusList accepted a symlink cache directory")
	}
}
