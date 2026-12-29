// Package authcache stores JumpServer Web authentication state for reuse by
// later processes. Records are owner-only and encrypted with a random local
// key; the package never stores account passwords or connection tokens.
package authcache

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	formatVersion = 1
	keySize       = 32
	nonceSize     = 12
	recordMagic   = "JMSC1"
	maxRecordSize = 1 << 20
)

// ErrNotFound reports that no usable authentication snapshot exists.
var ErrNotFound = errors.New("authcache: snapshot not found")

// Snapshot is the authentication material shared across invocations. Empty
// fields are absent. Expiry times are zero when the server did not provide a
// usable expiry.
type Snapshot struct {
	Server           string    `json:"server"`
	BaseURL          string    `json:"base_url"`
	Username         string    `json:"username"`
	SessionID        string    `json:"session_id,omitempty"`
	SessionExpiresAt time.Time `json:"session_expires_at,omitempty"`
	CSRFToken        string    `json:"csrf_token,omitempty"`
	BearerToken      string    `json:"bearer_token,omitempty"`
	BearerExpiresAt  time.Time `json:"bearer_expires_at,omitempty"`
	Revision         string    `json:"revision"`
	CookieRevision   string    `json:"cookie_revision,omitempty"`
	SavedAt          time.Time `json:"saved_at"`
	// Epoch is the store generation observed when the snapshot was loaded or
	// created. A save after Clear uses an old epoch and is discarded.
	Epoch string `json:"-"`
	// Identity is the cache identity used to authenticate the record. It is
	// not persisted inside the encrypted payload.
	Identity string `json:"-"`
}

// Status is the non-secret metadata exposed for management commands.
type Status struct {
	Server      string
	BaseURL     string
	Username    string
	Session     bool
	Bearer      bool
	BearerUntil time.Time
	SavedAt     time.Time
}

// Store is an opened authentication cache directory.
type Store struct {
	dir string
	key [keySize]byte

	mu       sync.Mutex
	channels map[string]chan struct{}
	// LockTimeout bounds waiting for another process to finish logging in.
	LockTimeout time.Duration
}

// DefaultDir resolves the per-user cache directory. XDG_CACHE_HOME takes
// precedence when set; otherwise the platform user cache directory is used.
func DefaultDir() (string, error) {
	base := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME"))
	if base == "" {
		var err error
		base, err = os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("authcache: locate user cache directory: %w", err)
		}
	}
	if base == "" {
		return "", errors.New("authcache: user cache directory is empty")
	}
	return filepath.Join(base, "jms", "auth"), nil
}

// Open prepares the cache directory and encryption key. It creates missing
// state with owner-only permissions and rejects unsafe existing state.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("authcache: resolve directory: %w", err)
	}
	s := &Store{
		dir:         abs,
		channels:    make(map[string]chan struct{}),
		LockTimeout: 5 * time.Minute,
	}
	if err := os.MkdirAll(parentOf(abs), 0o700); err != nil {
		return nil, fmt.Errorf("authcache: create parent directory: %w", err)
	}
	if err := s.ensureDirectory(); err != nil {
		return nil, err
	}
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return nil, err
	}
	defer unlock()
	key, err := s.readPrivateFile("key", keySize)
	switch {
	case errors.Is(err, os.ErrNotExist):
		key = make([]byte, keySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("authcache: generate encryption key: %w", err)
		}
		if err := s.writePrivateFile("key", key); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case len(key) != keySize:
		return nil, errors.New("authcache: invalid encryption key")
	}
	copy(s.key[:], key)
	if _, err := s.currentEpoch(); err != nil {
		return nil, err
	}
	return s, nil
}

func parentOf(path string) string { return filepath.Dir(path) }

func (s *Store) ensureDirectory() error {
	if err := os.Mkdir(s.dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("authcache: create directory: %w", err)
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return fmt.Errorf("authcache: inspect directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("authcache: cache directory is not a real directory")
	}
	if err := rejectReparsePoint(s.dir, info); err != nil {
		return fmt.Errorf("authcache: %w", err)
	}
	if err := checkOwner(s.dir, info); err != nil {
		return fmt.Errorf("authcache: %w", err)
	}
	if err := securePrivatePath(s.dir, true); err != nil {
		return fmt.Errorf("authcache: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(s.dir, 0o700); err != nil {
			return fmt.Errorf("authcache: restrict directory permissions: %w", err)
		}
	}
	return nil
}

func (s *Store) path(parts ...string) string {
	all := append([]string{s.dir}, parts...)
	return filepath.Join(all...)
}

func (s *Store) fileName(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:]) + ".rec"
}

func (s *Store) lockName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "." + hex.EncodeToString(sum[:]) + ".lock"
}

// Lock serializes work for key across goroutines and processes. The returned
// function must be called exactly once. Waiting is context-aware and bounded
// by LockTimeout.
func (s *Store) Lock(ctx context.Context, key string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := s.LockTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	s.mu.Lock()
	ch := s.channels[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.channels[key] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-waitCtx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("authcache: timed out waiting for authentication lock: %w", waitCtx.Err())
	}
	releaseChannel := func() { <-ch }

	name := s.lockName(key)
	f, err := s.openLockFile(name)
	if err != nil {
		releaseChannel()
		return nil, err
	}
	locked := false
	for {
		var busy bool
		busy, err = tryLockFile(f)
		if err != nil {
			_ = f.Close()
			releaseChannel()
			return nil, fmt.Errorf("authcache: lock authentication state: %w", err)
		}
		if !busy {
			locked = true
			break
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			_ = f.Close()
			releaseChannel()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("authcache: timed out waiting for authentication lock: %w", waitCtx.Err())
		case <-timer.C:
		}
	}
	return func() {
		if locked {
			_ = unlockFile(f)
		}
		_ = f.Close()
		releaseChannel()
	}, nil
}

func (s *Store) openLockFile(name string) (*os.File, error) {
	path := s.path(name)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, errors.New("authcache: unsafe lock file")
		}
		if err := rejectReparsePoint(path, info); err != nil {
			return nil, fmt.Errorf("authcache: lock file: %w", err)
		}
		if err := checkOwner(path, info); err != nil {
			return nil, fmt.Errorf("authcache: lock file: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("authcache: inspect lock file: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("authcache: open lock file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("authcache: secure lock file: %w", err)
	}
	if err := securePrivatePath(path, false); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("authcache: lock file: %w", err)
	}
	return f, nil
}

func (s *Store) readPrivateFile(name string, limit int64) ([]byte, error) {
	path := s.path(name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authcache: unsafe %s file", name)
	}
	if err := rejectReparsePoint(path, info); err != nil {
		return nil, fmt.Errorf("authcache: %s: %w", name, err)
	}
	if err := checkOwner(path, info); err != nil {
		return nil, fmt.Errorf("authcache: %s: %w", name, err)
	}
	if err := securePrivatePath(path, false); err != nil {
		return nil, fmt.Errorf("authcache: %s: %w", name, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("authcache: restrict %s permissions: %w", name, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("authcache: %s file is too large", name)
	}
	return data, nil
}

func (s *Store) writePrivateFile(name string, data []byte) error {
	path := s.path(name)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("authcache: unsafe destination %s", name)
		}
		if err := rejectReparsePoint(path, info); err != nil {
			return fmt.Errorf("authcache: %s: %w", name, err)
		}
		if err := checkOwner(path, info); err != nil {
			return fmt.Errorf("authcache: %s: %w", name, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("authcache: inspect %s: %w", name, err)
	}
	tmp := s.path("." + name + "." + randomToken() + ".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("authcache: create %s: %w", name, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := securePrivatePath(tmp, false); err != nil {
		cleanup()
		return fmt.Errorf("authcache: secure %s: %w", name, err)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("authcache: write %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("authcache: sync %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("authcache: close %s: %w", name, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("authcache: replace %s: %w", name, err)
	}
	if dir, err := os.Open(s.dir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func randomToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// NewRevision returns an opaque revision used to coordinate concurrent
// refreshes of the same cached authentication state.
func NewRevision() string { return randomToken() }

// Epoch returns the current store generation. A successful Save must carry
// the epoch observed after any Clear.
func (s *Store) Epoch() (string, error) {
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.currentEpoch()
}

func (s *Store) currentEpoch() (string, error) {
	if _, err := os.Lstat(s.path("epoch")); err == nil {
		// fall through to the owner and mode checks in readPrivateFile
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("authcache: inspect epoch: %w", err)
	}
	value, err := s.readPrivateFile("epoch", keySize)
	if err == nil {
		if len(value) != keySize {
			return "", errors.New("authcache: invalid store epoch")
		}
		return hex.EncodeToString(value), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	value = make([]byte, keySize)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("authcache: generate store epoch: %w", err)
	}
	if err := s.writePrivateFile("epoch", value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

// Identity derives a stable, non-reversible cache identity from canonical
// fields using this store's encryption key.
func (s *Store) Identity(parts ...string) string {
	mac := hmac.New(sha256.New, s.key[:])
	for _, part := range parts {
		_, _ = fmt.Fprintf(mac, "%d:", len(part))
		_, _ = mac.Write([]byte(part))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// Load returns the decrypted snapshot for identity. Missing, corrupt, or
// undecryptable records are reported as ErrNotFound.
func (s *Store) Load(identity string) (Snapshot, error) {
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	raw, err := s.readPrivateFile(s.fileName(identity), maxRecordSize)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Snapshot{}, ErrNotFound
		}
		return Snapshot{}, err
	}
	payload, err := s.openRecord(s.fileName(identity), raw)
	if err != nil {
		return Snapshot{}, ErrNotFound
	}
	var snap Snapshot
	if err := json.Unmarshal(payload, &snap); err != nil {
		return Snapshot{}, ErrNotFound
	}
	snap.Identity = identity
	epoch, err := s.currentEpoch()
	if err != nil {
		return Snapshot{}, ErrNotFound
	}
	snap.Epoch = epoch
	return snap, nil
}

// Save encrypts and atomically stores snap. It reports false without an error
// when a concurrent Clear invalidated the snapshot's epoch.
func (s *Store) Save(snap Snapshot) (bool, error) {
	if snap.Identity == "" {
		return false, errors.New("authcache: snapshot has no identity")
	}
	if snap.Revision == "" {
		snap.Revision = NewRevision()
	}
	snap.SavedAt = time.Now().UTC()
	payload, err := json.Marshal(snap)
	if err != nil {
		return false, fmt.Errorf("authcache: encode snapshot: %w", err)
	}
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return false, err
	}
	defer unlock()
	epoch, err := s.currentEpoch()
	if err != nil {
		return false, err
	}
	if snap.Epoch == "" || snap.Epoch != epoch {
		return false, nil
	}
	name := s.fileName(snap.Identity)
	sealed, err := s.sealRecord(name, payload)
	if err != nil {
		return false, err
	}
	if err := s.writePrivateFile(name, sealed); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) sealRecord(name string, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, fmt.Errorf("authcache: initialize cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("authcache: initialize GCM: %w", err)
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("authcache: generate nonce: %w", err)
	}
	out := make([]byte, 0, len(recordMagic)+nonceSize+len(plaintext)+gcm.Overhead())
	out = append(out, recordMagic...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, []byte(recordMagic+":"+name))
	return out, nil
}

func (s *Store) openRecord(name string, raw []byte) ([]byte, error) {
	if len(raw) < len(recordMagic)+nonceSize || string(raw[:len(recordMagic)]) != recordMagic {
		return nil, errors.New("authcache: unknown record format")
	}
	block, err := aes.NewCipher(s.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := raw[len(recordMagic) : len(recordMagic)+nonceSize]
	return gcm.Open(nil, nonce, raw[len(recordMagic)+nonceSize:], []byte(recordMagic+":"+name))
}

// Clear removes cached authentication snapshots, optionally restricted to
// one server alias, and retires in-flight saves by rotating the epoch.
func (s *Store) Clear(serverAlias string) (int, error) {
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return 0, err
	}
	defer unlock()
	if _, err := s.readPrivateFile("epoch", keySize); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("authcache: read epoch: %w", err)
	}
	// Rotate first: even if deletion fails or the process dies, an older
	// in-flight login cannot save credentials after Clear has begun.
	next := make([]byte, keySize)
	if _, err := rand.Read(next); err != nil {
		return 0, fmt.Errorf("authcache: generate store epoch: %w", err)
	}
	if err := s.writePrivateFile("epoch", next); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, fmt.Errorf("authcache: list records: %w", err)
	}
	removed := 0
	if serverAlias == "" {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".rec") {
				if err := os.Remove(s.path(entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
					return removed, fmt.Errorf("authcache: remove record: %w", err)
				}
				removed++
			}
		}
	} else {
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".rec") {
				continue
			}
			raw, err := s.readPrivateFile(entry.Name(), maxRecordSize)
			if err != nil {
				continue
			}
			plain, err := s.openRecord(entry.Name(), raw)
			if err != nil {
				continue
			}
			var snap Snapshot
			if json.Unmarshal(plain, &snap) != nil || snap.Server != serverAlias {
				continue
			}
			if err := os.Remove(s.path(entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, fmt.Errorf("authcache: remove record: %w", err)
			}
			removed++
		}
	}
	return removed, nil
}

// ClearDir opens an existing cache directory, removing matching snapshots and
// retiring pending saves. A missing cache is already clear and is not created.
func ClearDir(dir, serverAlias string) (int, error) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return 0, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}
	if _, err := os.Lstat(abs); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	store, err := Open(abs)
	if err != nil {
		return 0, err
	}
	return store.Clear(serverAlias)
}

// StatusList returns metadata for usable records without creating the cache.
// Missing or unreadable stores yield an empty list.
func StatusList(dir string) ([]Status, error) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("authcache: cache directory is not a real directory")
	}
	if err := rejectReparsePoint(abs, info); err != nil {
		return nil, fmt.Errorf("authcache: %w", err)
	}
	if err := checkOwner(abs, info); err != nil {
		return nil, fmt.Errorf("authcache: %w", err)
	}
	if err := securePrivatePath(abs, true); err != nil {
		return nil, fmt.Errorf("authcache: %w", err)
	}
	s := &Store{dir: abs, channels: make(map[string]chan struct{}), LockTimeout: 5 * time.Minute}
	unlock, err := s.Lock(context.Background(), "__store__")
	if err != nil {
		return nil, err
	}
	defer unlock()
	key, err := s.readPrivateFile("key", keySize)
	if err != nil || len(key) != keySize {
		return nil, nil
	}
	copy(s.key[:], key)
	if _, err := s.readPrivateFile("epoch", keySize); err != nil {
		return nil, nil
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var result []Status
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".rec") {
			continue
		}
		raw, err := s.readPrivateFile(entry.Name(), maxRecordSize)
		if err != nil {
			continue
		}
		plain, err := s.openRecord(entry.Name(), raw)
		if err != nil {
			continue
		}
		var snap Snapshot
		if json.Unmarshal(plain, &snap) != nil {
			continue
		}
		now := time.Now()
		sessionValid := snap.SessionID != "" && (snap.SessionExpiresAt.IsZero() || snap.SessionExpiresAt.After(now))
		bearerValid := snap.BearerToken != "" && (snap.BearerExpiresAt.IsZero() || snap.BearerExpiresAt.After(now))
		if !sessionValid && !bearerValid {
			continue
		}
		result = append(result, Status{
			Server: snap.Server, BaseURL: snap.BaseURL, Username: snap.Username,
			Session: sessionValid, Bearer: bearerValid,
			BearerUntil: snap.BearerExpiresAt, SavedAt: snap.SavedAt,
		})
	}
	return result, nil
}
