package jms_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/GCS-ZHN/jms-cli"
)

// memKeyring is an in-memory jms.Keyring used to exercise keyring-backed
// stores without touching the production system keyring.
type memKeyring struct {
	mu      sync.Mutex
	data    map[string]string
	gets    int
	sets    int
	deletes int
	setErr  error
}

var _ jms.Keyring = (*memKeyring)(nil)

func newMemKeyring() *memKeyring {
	return &memKeyring{data: make(map[string]string)}
}

func (k *memKeyring) Set(account, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sets++
	if k.setErr != nil {
		return k.setErr
	}
	k.data[account] = secret
	return nil
}

func (k *memKeyring) Get(account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets++
	secret, ok := k.data[account]
	if !ok {
		return "", jms.ErrSecretNotFound
	}
	return secret, nil
}

func (k *memKeyring) Delete(account string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deletes++
	delete(k.data, account)
	return nil
}

func (k *memKeyring) failSets(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.setErr = err
}

func (k *memKeyring) allowSets() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.setErr = nil
}

func (k *memKeyring) resetCounts() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets, k.sets, k.deletes = 0, 0, 0
}

func (k *memKeyring) counts() (gets, sets, deletes int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gets, k.sets, k.deletes
}

func (k *memKeyring) snapshot() map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make(map[string]string, len(k.data))
	for account, secret := range k.data {
		out[account] = secret
	}
	return out
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestStoreAESLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	store, err := jms.OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore(%q): %v", path, err)
	}
	if store.Path() != path {
		t.Fatalf("Path() = %q, want %q", store.Path(), path)
	}
	if _, err := store.Load(); !errors.Is(err, jms.ErrConfigNotFound) {
		t.Fatalf("Load on missing file error = %v, want ErrConfigNotFound", err)
	}
	if _, err := store.Resolve("prod"); !errors.Is(err, jms.ErrConfigNotFound) {
		t.Fatalf("Resolve on missing file error = %v, want ErrConfigNotFound", err)
	}

	const (
		password = "s3cret-pass-value"
		otp      = "JBSWY3DPEHPK3PXP"
	)
	prod := jms.ServerConfig{
		Name:      "prod",
		Host:      "jump.example.com",
		Username:  "alice",
		Password:  password,
		OTPSecret: otp,
	}
	report, err := store.Add(prod, true, jms.BackendAES)
	if err != nil {
		t.Fatalf("Add(prod): %v", err)
	}
	if report.Path != path {
		t.Errorf("report.Path = %q, want %q", report.Path, path)
	}
	if report.Backends["prod"] != jms.BackendAES {
		t.Errorf("report.Backends[prod] = %q, want aes", report.Backends["prod"])
	}
	if len(report.Warnings) != 0 {
		t.Errorf("report.Warnings = %v, want none for explicit AES", report.Warnings)
	}

	raw := readFileForTest(t, path)
	if strings.Contains(raw, password) {
		t.Error("config file contains the plaintext password")
	}
	if strings.Contains(raw, otp) {
		t.Error("config file contains the plaintext OTP secret")
	}
	if !strings.Contains(raw, "enc:v1:") {
		t.Error("config file does not contain enc:v1 ciphertext")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("config file mode = %o, want 600", perm)
		}
	}

	// Load is metadata-only and must not expose secrets.
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Version != "2.0" {
		t.Errorf("Version = %q, want 2.0", cfg.Version)
	}
	if cfg.Default != "prod" {
		t.Errorf("Default = %q, want prod", cfg.Default)
	}
	meta, ok := cfg.Servers["prod"]
	if !ok {
		t.Fatal("Load result is missing prod")
	}
	if meta.Name != "prod" || meta.Host != "jump.example.com" || meta.Username != "alice" {
		t.Errorf("Load metadata = %+v", meta)
	}
	if meta.Password != "" || meta.OTPSecret != "" {
		t.Errorf("Load exposed secrets: %+v", meta)
	}
	if !meta.HasOTPSecret {
		t.Error("Load metadata HasOTPSecret = false, want true")
	}
	if meta.Backend != jms.BackendAES {
		t.Errorf("Load metadata Backend = %q, want aes", meta.Backend)
	}
	if meta.ID == "" {
		t.Error("Load metadata ID is empty; schema 2.0 requires a server id")
	}

	// LoadConfig is the convenience wrapper around OpenStore + Load.
	convenience, err := jms.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if convenience.Version != cfg.Version || convenience.Default != cfg.Default {
		t.Errorf("LoadConfig = %+v, want matching Store.Load", convenience)
	}

	// Resolve returns plaintext credentials for the recorded AES backend.
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatalf("Resolve(prod): %v", err)
	}
	if resolved.Password != password || resolved.OTPSecret != otp {
		t.Errorf("Resolve returned wrong secrets")
	}
	if resolved.Name != "prod" || resolved.ID != meta.ID || resolved.Backend != jms.BackendAES || !resolved.HasOTPSecret {
		t.Errorf("Resolve metadata = %+v", resolved)
	}

	// BaseURL derivation through the facade.
	if got := (jms.ServerConfig{Host: "jump.example.com"}).BaseURL(); got != "https://jump.example.com" {
		t.Errorf("BaseURL(bare host) = %q", got)
	}
	if got := (jms.ServerConfig{Host: "http://jump.example.com/"}).BaseURL(); got != "http://jump.example.com" {
		t.Errorf("BaseURL(http host) = %q", got)
	}
	if got := (jms.ServerConfig{Host: "https://jump.example.com/"}).BaseURL(); got != "https://jump.example.com" {
		t.Errorf("BaseURL(https host) = %q", got)
	}

	// Adding a second server without setDefault keeps the existing default.
	beta := jms.ServerConfig{
		Name:     "beta",
		Host:     "https://jump2.example.com/",
		Username: "bob",
		Password: "beta-pass-value",
	}
	report, err = store.Add(beta, false, jms.BackendAES)
	if err != nil {
		t.Fatalf("Add(beta): %v", err)
	}
	if len(report.Backends) != 2 || report.Backends["beta"] != jms.BackendAES {
		t.Errorf("report.Backends = %v, want prod and beta on aes", report.Backends)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after beta: %v", err)
	}
	if cfg.Default != "prod" {
		t.Errorf("Default after adding beta = %q, want prod", cfg.Default)
	}
	if got := cfg.Servers["beta"].BaseURL(); got != "https://jump2.example.com" {
		t.Errorf("beta BaseURL = %q", got)
	}

	// SetDefault changes only the default.
	report, err = store.SetDefault("beta")
	if err != nil {
		t.Fatalf("SetDefault(beta): %v", err)
	}
	if report.Backends["beta"] != jms.BackendAES || report.Backends["prod"] != jms.BackendAES {
		t.Errorf("SetDefault report.Backends = %v", report.Backends)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after SetDefault: %v", err)
	}
	if cfg.Default != "beta" {
		t.Errorf("Default after SetDefault = %q, want beta", cfg.Default)
	}
	if _, err := store.SetDefault("ghost"); !errors.Is(err, jms.ErrServerNotFound) {
		t.Errorf("SetDefault(ghost) error = %v, want ErrServerNotFound", err)
	}

	// Remove keeps the remaining default and reports a missing alias.
	report, err = store.Remove("prod")
	if err != nil {
		t.Fatalf("Remove(prod): %v", err)
	}
	if len(report.Backends) != 1 || report.Backends["beta"] != jms.BackendAES {
		t.Errorf("Remove(prod) report.Backends = %v", report.Backends)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after Remove(prod): %v", err)
	}
	if _, ok := cfg.Servers["prod"]; ok {
		t.Error("prod still present after Remove")
	}
	if cfg.Default != "beta" {
		t.Errorf("Default after removing prod = %q, want beta", cfg.Default)
	}
	if _, err := store.Resolve("prod"); !errors.Is(err, jms.ErrServerNotFound) {
		t.Errorf("Resolve(removed prod) error = %v, want ErrServerNotFound", err)
	}
	if _, err := store.Remove("prod"); !errors.Is(err, jms.ErrServerNotFound) {
		t.Errorf("second Remove(prod) error = %v, want ErrServerNotFound", err)
	}
	if _, err := store.Remove("beta"); err != nil {
		t.Fatalf("Remove(beta): %v", err)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after removing all servers: %v", err)
	}
	if cfg.Default != "" || len(cfg.Servers) != 0 {
		t.Errorf("after removing all servers: Default=%q Servers=%v", cfg.Default, cfg.Servers)
	}

	// Rejected mutations leave the configuration untouched.
	if _, err := store.Add(jms.ServerConfig{Name: "bad", Host: "h.example.com", Username: "u"}, false, jms.BackendAES); err == nil {
		t.Error("Add without password succeeded, want error")
	}
	if _, err := store.Add(jms.ServerConfig{Host: "h.example.com", Username: "u", Password: "p"}, false, jms.BackendAES); err == nil {
		t.Error("Add without alias succeeded, want error")
	}
	if _, err := store.Add(jms.ServerConfig{Name: "bad", Host: "h.example.com", Username: "u", Password: "p"}, false, jms.CredentialBackend("bogus")); err == nil {
		t.Error("Add with invalid backend succeeded, want error")
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after rejected mutations: %v", err)
	}
	if len(cfg.Servers) != 0 {
		t.Errorf("rejected mutations changed servers: %v", cfg.Servers)
	}
}

func TestStoreKeyringAndFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	keyring := newMemKeyring()
	store, err := jms.OpenStoreWithKeyring(path, keyring)
	if err != nil {
		t.Fatalf("OpenStoreWithKeyring: %v", err)
	}

	const (
		password = "keyring-pass-value"
		otp      = "JBSWY3DPEHPK3PXP"
	)
	prod := jms.ServerConfig{
		Name:      "prod",
		Host:      "jump.example.com",
		Username:  "alice",
		Password:  password,
		OTPSecret: otp,
	}
	report, err := store.Add(prod, true, jms.BackendKeyring)
	if err != nil {
		t.Fatalf("Add(prod) with keyring: %v", err)
	}
	if report.Backends["prod"] != jms.BackendKeyring {
		t.Errorf("report.Backends[prod] = %q, want keyring", report.Backends["prod"])
	}
	if len(report.Warnings) != 0 {
		t.Errorf("report.Warnings = %v, want none", report.Warnings)
	}

	// Keyring mode writes metadata only: no secrets and no ciphertext.
	raw := readFileForTest(t, path)
	if strings.Contains(raw, password) || strings.Contains(raw, otp) {
		t.Error("keyring-backed config file contains a plaintext secret")
	}
	if strings.Contains(raw, "enc:v1:") {
		t.Error("keyring-backed config file contains AES ciphertext; backends must not be double-written")
	}
	entries := keyring.snapshot()
	if len(entries) != 2 {
		t.Fatalf("keyring entries = %d, want 2 (password + otp)", len(entries))
	}
	seenPassword, seenOTP := false, false
	for account, secret := range entries {
		switch {
		case strings.HasSuffix(account, ":password"):
			seenPassword = true
			if secret != password {
				t.Error("keyring password entry has the wrong value")
			}
		case strings.HasSuffix(account, ":otp"):
			seenOTP = true
			if secret != otp {
				t.Error("keyring OTP entry has the wrong value")
			}
		default:
			t.Errorf("unexpected keyring account %q", account)
		}
	}
	if !seenPassword || !seenOTP {
		t.Errorf("keyring entries = %v, want password and otp accounts", entries)
	}

	// Load is lazy: no keyring reads, and no decryption.
	keyring.resetCounts()
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if gets, _, _ := keyring.counts(); gets != 0 {
		t.Errorf("Load accessed the keyring %d times, want 0", gets)
	}
	meta := cfg.Servers["prod"]
	if meta.Backend != jms.BackendKeyring || meta.Password != "" || meta.OTPSecret != "" {
		t.Errorf("Load metadata = %+v", meta)
	}
	// Lazy metadata cannot know whether a keyring-backed server has an OTP
	// secret without reading the keyring, so HasOTPSecret is false until
	// Resolve reads it.
	if meta.HasOTPSecret {
		t.Error("keyring metadata reported HasOTPSecret=true without keyring access")
	}
	convenience, err := jms.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if convenience.Default != "prod" || convenience.Servers["prod"].Password != "" {
		t.Errorf("LoadConfig = %+v", convenience)
	}

	// Resolve reads only the recorded keyring backend.
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatalf("Resolve(prod): %v", err)
	}
	if resolved.Password != password || resolved.OTPSecret != otp || !resolved.HasOTPSecret {
		t.Errorf("Resolve returned wrong secrets or metadata: %+v", resolved)
	}
	if gets, _, _ := keyring.counts(); gets == 0 {
		t.Error("Resolve did not read the keyring")
	}

	// BackendAuto prefers the keyring and falls back to AES with a warning when
	// the keyring is unavailable.
	keyring.failSets(errors.New("keyring unavailable"))
	fallback := jms.ServerConfig{
		Name:     "fallback",
		Host:     "https://fallback.example.com",
		Username: "carol",
		Password: "fallback-pass-value",
	}
	report, err = store.Add(fallback, false, jms.BackendAuto)
	if err != nil {
		t.Fatalf("Add(fallback) with failing keyring and auto backend: %v", err)
	}
	if report.Backends["fallback"] != jms.BackendAES {
		t.Errorf("auto fallback backend = %q, want aes", report.Backends["fallback"])
	}
	if len(report.Warnings) == 0 {
		t.Error("auto fallback reported no warning")
	}
	raw = readFileForTest(t, path)
	if strings.Contains(raw, "fallback-pass-value") {
		t.Error("fallback config contains the plaintext password")
	}
	if !strings.Contains(raw, "enc:v1:") {
		t.Error("fallback config does not contain enc:v1 ciphertext")
	}
	resolved, err = store.Resolve("fallback")
	if err != nil {
		t.Fatalf("Resolve(fallback): %v", err)
	}
	if resolved.Password != "fallback-pass-value" || resolved.Backend != jms.BackendAES {
		t.Errorf("Resolve(fallback) = %+v", resolved)
	}

	// BackendKeyring never falls back: the mutation fails and the file is
	// unchanged.
	forced := jms.ServerConfig{
		Name:     "forced",
		Host:     "forced.example.com",
		Username: "dave",
		Password: "forced-pass-value",
	}
	if _, err := store.Add(forced, false, jms.BackendKeyring); err == nil {
		t.Fatal("Add with forced keyring and failing keyring succeeded, want error")
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after failed forced Add: %v", err)
	}
	if _, ok := cfg.Servers["forced"]; ok {
		t.Error("failed forced keyring Add still changed the config")
	}

	// Migrate from AES to the keyring (auto), then back to AES.
	keyring.allowSets()
	keyring.resetCounts()
	report, err = store.Migrate("fallback", jms.BackendAuto)
	if err != nil {
		t.Fatalf("Migrate(fallback, auto): %v", err)
	}
	if report.Backends["fallback"] != jms.BackendKeyring {
		t.Errorf("migrated fallback backend = %q, want keyring", report.Backends["fallback"])
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Migrate(fallback) warnings = %v", report.Warnings)
	}
	resolved, err = store.Resolve("fallback")
	if err != nil {
		t.Fatalf("Resolve(fallback) after migrate: %v", err)
	}
	if resolved.Password != "fallback-pass-value" || resolved.Backend != jms.BackendKeyring {
		t.Errorf("Resolve(fallback) after migrate = %+v", resolved)
	}

	report, err = store.Migrate("prod", jms.BackendAES)
	if err != nil {
		t.Fatalf("Migrate(prod, aes): %v", err)
	}
	if report.Backends["prod"] != jms.BackendAES {
		t.Errorf("migrated prod backend = %q, want aes", report.Backends["prod"])
	}
	resolved, err = store.Resolve("prod")
	if err != nil {
		t.Fatalf("Resolve(prod) after migrate: %v", err)
	}
	if resolved.Password != password || resolved.OTPSecret != otp {
		t.Error("Resolve(prod) after migrate returned wrong secrets")
	}
	raw = readFileForTest(t, path)
	if !strings.Contains(raw, "enc:v1:") || strings.Contains(raw, password) {
		t.Error("prod was not migrated to AES ciphertext")
	}

	// Migrate every remaining keyring server to AES; superseded entries are
	// deleted after the atomic write succeeds.
	report, err = store.Migrate("", jms.BackendAES)
	if err != nil {
		t.Fatalf("Migrate(all, aes): %v", err)
	}
	for alias, backend := range report.Backends {
		if backend != jms.BackendAES {
			t.Errorf("server %q backend = %q after migrate all, want aes", alias, backend)
		}
	}
	if entries := keyring.snapshot(); len(entries) != 0 {
		t.Errorf("keyring entries remain after migrating all servers to AES: %v", entries)
	}
	for _, alias := range []string{"prod", "fallback"} {
		resolved, err := store.Resolve(alias)
		if err != nil {
			t.Fatalf("Resolve(%s) after migrate all: %v", alias, err)
		}
		if resolved.Backend != jms.BackendAES {
			t.Errorf("Resolve(%s).Backend = %q, want aes", alias, resolved.Backend)
		}
	}
	if _, err := store.Migrate("ghost", jms.BackendAES); !errors.Is(err, jms.ErrServerNotFound) {
		t.Errorf("Migrate(ghost) error = %v, want ErrServerNotFound", err)
	}

	// Removing keyring-backed servers cleans up their entries. Re-keyring one
	// server first to prove Remove deletes from the keyring.
	if _, err := store.Migrate("fallback", jms.BackendKeyring); err != nil {
		t.Fatalf("Migrate(fallback, keyring): %v", err)
	}
	if entries := keyring.snapshot(); len(entries) != 1 {
		t.Fatalf("keyring entries after re-keyring fallback = %d, want 1", len(entries))
	}
	report, err = store.Remove("fallback")
	if err != nil {
		t.Fatalf("Remove(fallback): %v", err)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Remove(fallback) warnings = %v", report.Warnings)
	}
	if entries := keyring.snapshot(); len(entries) != 0 {
		t.Errorf("keyring entries remain after Remove(fallback): %v", entries)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after Remove(fallback): %v", err)
	}
	if cfg.Default != "prod" {
		t.Errorf("Default after removing non-default fallback = %q, want prod", cfg.Default)
	}
}

func TestStoreKeyringMissingSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	keyring := newMemKeyring()
	store, err := jms.OpenStoreWithKeyring(path, keyring)
	if err != nil {
		t.Fatalf("OpenStoreWithKeyring: %v", err)
	}
	server := jms.ServerConfig{
		Name:     "prod",
		Host:     "jump.example.com",
		Username: "alice",
		Password: "keyring-pass-value",
	}
	if _, err := store.Add(server, true, jms.BackendKeyring); err != nil {
		t.Fatalf("Add(prod) with keyring: %v", err)
	}

	// Simulate a keyring entry that disappeared after the config was written.
	removed := false
	for account := range keyring.snapshot() {
		if strings.HasSuffix(account, ":password") {
			if err := keyring.Delete(account); err != nil {
				t.Fatalf("delete password entry: %v", err)
			}
			removed = true
		}
	}
	if !removed {
		t.Fatal("keyring contained no password entry to remove")
	}

	_, err = store.Resolve("prod")
	if err == nil {
		t.Fatal("Resolve succeeded with a missing keyring password")
	}
	if errors.Is(err, jms.ErrSecretNotFound) {
		// Matches the documented inherited behavior: Resolve reports a
		// descriptive error rather than wrapping the low-level sentinel.
		t.Errorf("Resolve error %v unexpectedly matches ErrSecretNotFound", err)
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Errorf("Resolve error %q does not explain the missing secret", err.Error())
	}

	// Resolve must not fall back to AES or any other backend.
	raw := readFileForTest(t, path)
	if strings.Contains(raw, "enc:v1:") {
		t.Error("keyring-only config contains AES fallback ciphertext")
	}
	if _, err := store.Resolve("prod"); err == nil {
		t.Error("second Resolve recovered a missing secret")
	}
}

func TestStoreLegacyV1Migration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const (
		password = "legacy-secret-value"
		otp      = "JBSWY3DPEHPK3PXP"
	)
	legacy := "version: 1.0\n" +
		"default: legacy\n" +
		"servers:\n" +
		"  legacy:\n" +
		"    host: legacy.example.com\n" +
		"    username: bob\n" +
		"    password: " + password + "\n" +
		"    otp_secret: " + otp + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	keyring := newMemKeyring()
	store, err := jms.OpenStoreWithKeyring(path, keyring)
	if err != nil {
		t.Fatalf("OpenStoreWithKeyring: %v", err)
	}

	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if cfg.Version != "1.0" {
		t.Errorf("legacy Version = %q, want 1.0", cfg.Version)
	}
	if cfg.Default != "legacy" {
		t.Errorf("legacy Default = %q, want legacy", cfg.Default)
	}
	meta := cfg.Servers["legacy"]
	if meta.Backend != jms.BackendAES {
		t.Errorf("legacy metadata Backend = %q, want aes", meta.Backend)
	}
	if !meta.HasOTPSecret {
		t.Error("legacy metadata HasOTPSecret = false, want true")
	}
	if meta.Password != "" || meta.OTPSecret != "" {
		t.Error("legacy Load exposed secrets")
	}
	if meta.ID != "" {
		t.Errorf("legacy metadata ID = %q, want empty before upgrade", meta.ID)
	}

	resolved, err := store.Resolve("legacy")
	if err != nil {
		t.Fatalf("Resolve legacy: %v", err)
	}
	if resolved.Password != password || resolved.OTPSecret != otp {
		t.Error("Resolve legacy returned wrong secrets")
	}

	// SetDefault leaves a legacy 1.0 file as 1.0.
	if _, err := store.SetDefault("legacy"); err != nil {
		t.Fatalf("SetDefault legacy: %v", err)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after SetDefault legacy: %v", err)
	}
	if cfg.Version != "1.0" {
		t.Errorf("Version after SetDefault on legacy file = %q, want 1.0", cfg.Version)
	}

	// Migrating a legacy file to AES upgrades it in place without any keyring
	// access or plaintext secrets left on disk.
	report, err := store.Migrate("", jms.BackendAES)
	if err != nil {
		t.Fatalf("Migrate legacy to AES: %v", err)
	}
	if report.Backends["legacy"] != jms.BackendAES {
		t.Errorf("report.Backends[legacy] = %q, want aes", report.Backends["legacy"])
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Migrate legacy warnings = %v", report.Warnings)
	}
	if gets, sets, deletes := keyring.counts(); gets != 0 || sets != 0 || deletes != 0 {
		t.Errorf("legacy AES migration touched the keyring: gets=%d sets=%d deletes=%d", gets, sets, deletes)
	}
	raw := readFileForTest(t, path)
	if strings.Contains(raw, password) {
		t.Error("migrated config still contains the plaintext password")
	}
	if strings.Contains(raw, otp) {
		t.Error("migrated config still contains the plaintext OTP secret")
	}
	if !strings.Contains(raw, "enc:v1:") {
		t.Error("migrated config does not contain enc:v1 ciphertext")
	}

	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after migration: %v", err)
	}
	if cfg.Version != "2.0" {
		t.Errorf("Version after migration = %q, want 2.0", cfg.Version)
	}
	if cfg.Servers["legacy"].ID == "" {
		t.Error("server ID is empty after upgrading to schema 2.0")
	}
	resolved, err = store.Resolve("legacy")
	if err != nil {
		t.Fatalf("Resolve after migration: %v", err)
	}
	if resolved.Password != password || resolved.OTPSecret != otp {
		t.Error("Resolve after migration returned wrong secrets")
	}
}

func TestStoreLegacyV1RemoveKeepsVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	legacy := "version: 1.0\n" +
		"default: first\n" +
		"servers:\n" +
		"  first:\n" +
		"    host: first.example.com\n" +
		"    username: a\n" +
		"    password: first-secret\n" +
		"  second:\n" +
		"    host: second.example.com\n" +
		"    username: b\n" +
		"    password: second-secret\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	keyring := newMemKeyring()
	store, err := jms.OpenStoreWithKeyring(path, keyring)
	if err != nil {
		t.Fatalf("OpenStoreWithKeyring: %v", err)
	}

	report, err := store.Remove("first")
	if err != nil {
		t.Fatalf("Remove(first) on legacy file: %v", err)
	}
	if len(report.Backends) != 1 || report.Backends["second"] != jms.BackendAES {
		t.Errorf("Remove(first) report.Backends = %v, want only second on aes", report.Backends)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load after legacy Remove: %v", err)
	}
	if cfg.Version != "1.0" {
		t.Errorf("Version after Remove on legacy file = %q, want 1.0", cfg.Version)
	}
	if cfg.Default != "second" {
		t.Errorf("Default after removing legacy default = %q, want second", cfg.Default)
	}
	if _, ok := cfg.Servers["first"]; ok {
		t.Error("first is still present after Remove")
	}
	resolved, err := store.Resolve("second")
	if err != nil {
		t.Fatalf("Resolve(second) after legacy Remove: %v", err)
	}
	if resolved.Password != "second-secret" {
		t.Error("Resolve(second) after legacy Remove returned the wrong password")
	}
	if gets, sets, deletes := keyring.counts(); gets != 0 || sets != 0 || deletes != 0 {
		t.Errorf("legacy Remove touched the keyring: gets=%d sets=%d deletes=%d", gets, sets, deletes)
	}
}

func TestStoreUpdateLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	keyring := newMemKeyring()
	store, err := jms.OpenStoreWithKeyring(path, keyring)
	if err != nil {
		t.Fatalf("OpenStoreWithKeyring: %v", err)
	}
	prod := jms.ServerConfig{
		Name:      "prod",
		Host:      "old.example.com",
		Username:  "alice",
		Password:  "old-password",
		OTPSecret: "OLDOTP",
	}
	if _, err := store.Add(prod, true, jms.BackendKeyring); err != nil {
		t.Fatalf("Add(prod): %v", err)
	}
	backup := jms.ServerConfig{
		Name:     "backup",
		Host:     "backup.example.com",
		Username: "bob",
		Password: "backup-password",
	}
	if _, err := store.Add(backup, false, jms.BackendAES); err != nil {
		t.Fatalf("Add(backup): %v", err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	oldID := cfg.Servers["prod"].ID

	report, err := store.Update("prod", jms.ServerUpdate{
		Host:      "new.example.com",
		Username:  "carol",
		Password:  "new-password",
		OTPSecret: "NEWOTP",
	})
	if err != nil {
		t.Fatalf("Update(prod): %v", err)
	}
	if report.Path != path || report.Backends["prod"] != jms.BackendKeyring || len(report.Warnings) != 0 {
		t.Fatalf("Update report = %+v", report)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatalf("Load after Update: %v", err)
	}
	if cfg.Version != "2.0" || cfg.Default != "prod" {
		t.Fatalf("version/default after Update = %q/%q", cfg.Version, cfg.Default)
	}
	if cfg.Servers["prod"].ID == "" || cfg.Servers["prod"].ID == oldID {
		t.Fatalf("server id after Update = %q, want a fresh id (old %q)", cfg.Servers["prod"].ID, oldID)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatalf("Resolve(prod) after Update: %v", err)
	}
	if resolved.Host != "new.example.com" || resolved.Username != "carol" ||
		resolved.Password != "new-password" || resolved.OTPSecret != "NEWOTP" ||
		!resolved.HasOTPSecret || resolved.Backend != jms.BackendKeyring {
		t.Fatalf("Resolve(prod) after Update = %+v", resolved)
	}
	entries := keyring.snapshot()
	for account := range entries {
		if strings.HasPrefix(account, oldID+":") {
			t.Errorf("superseded keyring account %q survived Update", account)
		}
	}
	if entries[resolved.ID+":password"] != "new-password" || entries[resolved.ID+":otp"] != "NEWOTP" {
		t.Errorf("new keyring entries = %v", entries)
	}
	resolvedBackup, err := store.Resolve("backup")
	if err != nil {
		t.Fatalf("Resolve(backup) after Update: %v", err)
	}
	if resolvedBackup.Password != "backup-password" || resolvedBackup.Backend != jms.BackendAES {
		t.Fatalf("Resolve(backup) changed after Update: %+v", resolvedBackup)
	}

	// Empty fields keep current values; ClearOTPSecret removes the OTP secret.
	if _, err := store.Update("prod", jms.ServerUpdate{ClearOTPSecret: true}); err != nil {
		t.Fatalf("Update(prod, clear OTP): %v", err)
	}
	resolved, err = store.Resolve("prod")
	if err != nil {
		t.Fatalf("Resolve(prod) after clearing OTP: %v", err)
	}
	if resolved.Host != "new.example.com" || resolved.Username != "carol" ||
		resolved.Password != "new-password" || resolved.OTPSecret != "" || resolved.HasOTPSecret {
		t.Fatalf("Resolve(prod) after clearing OTP = %+v", resolved)
	}

	// A missing alias is ErrServerNotFound; contradictory OTP updates fail.
	if _, err := store.Update("nosuch", jms.ServerUpdate{Password: "pw"}); !errors.Is(err, jms.ErrServerNotFound) {
		t.Errorf("Update(nosuch) error = %v, want ErrServerNotFound", err)
	}
	before := readFileForTest(t, path)
	if _, err := store.Update("prod", jms.ServerUpdate{OTPSecret: "X", ClearOTPSecret: true}); err == nil {
		t.Fatal("Update accepted both OTPSecret and ClearOTPSecret")
	}
	if after := readFileForTest(t, path); after != before {
		t.Error("rejected Update modified the config file")
	}
}

func TestOpenStoreDefaultPath(t *testing.T) {
	// OpenStore only resolves the path; it does not read or write the user's
	// configuration or access the keyring, so this is safe in tests.
	store, err := jms.OpenStore("")
	if err != nil {
		t.Skipf("platform default config path unavailable: %v", err)
	}
	path := store.Path()
	if path == "" {
		t.Fatal("OpenStore(\"\").Path() is empty")
	}
	if filepath.Base(path) != "config.yaml" {
		t.Errorf("default config path = %q, want a config.yaml file", path)
	}
	if !filepath.IsAbs(path) {
		t.Errorf("default config path = %q, want an absolute path", path)
	}
}
