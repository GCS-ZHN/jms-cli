package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "acceptance", name))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testStore(t *testing.T, keyring Keyring) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	store, err := OpenWithKeyring(path, keyring)
	if err != nil {
		t.Fatal(err)
	}
	return store, path
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestDefaultPathFor(t *testing.T) {
	home := "/home/alice"
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	withXDG := env(map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg"})
	empty := env(nil)

	got, err := defaultPathFor("darwin", home, withXDG)
	if err != nil || got != "/tmp/xdg/jms/config.yaml" {
		t.Fatalf("darwin XDG path = %q, %v", got, err)
	}
	got, err = defaultPathFor("linux", home, withXDG)
	if err != nil || got != "/tmp/xdg/jms/config.yaml" {
		t.Fatalf("linux XDG path = %q, %v", got, err)
	}
	got, err = defaultPathFor("darwin", home, empty)
	if err != nil || got != "/home/alice/Library/Application Support/jms/config.yaml" {
		t.Fatalf("darwin default path = %q, %v", got, err)
	}
	got, err = defaultPathFor("linux", home, empty)
	if err != nil || got != "/home/alice/.config/jms/config.yaml" {
		t.Fatalf("linux default path = %q, %v", got, err)
	}

	// Windows uses APPDATA, ignores XDG_CONFIG_HOME, and does not need the
	// home directory argument.
	windowsHome := `C:\Users\alice`
	windowsEnv := env(map[string]string{
		"APPDATA":         `C:\Users\alice\AppData\Roaming`,
		"XDG_CONFIG_HOME": `D:\xdg`,
	})
	got, err = defaultPathFor("windows", windowsHome, windowsEnv)
	if want := `C:\Users\alice\AppData\Roaming\jms\config.yaml`; err != nil || got != want {
		t.Fatalf("windows APPDATA path = %q, %v; want %q", got, err, want)
	}
	// A drive-root APPDATA keeps its root separator.
	got, err = defaultPathFor("windows", windowsHome, env(map[string]string{"APPDATA": `C:\`}))
	if want := `C:\jms\config.yaml`; err != nil || got != want {
		t.Fatalf("windows root APPDATA path = %q, %v; want %q", got, err, want)
	}
	// Mixed separators and trailing separators normalize to a native path.
	got, err = defaultPathFor("windows", `unused`, env(map[string]string{"APPDATA": `C:/Users/alice/AppData/Roaming/`}))
	if want := `C:\Users\alice\AppData\Roaming\jms\config.yaml`; err != nil || got != want {
		t.Fatalf("windows normalized APPDATA path = %q, %v; want %q", got, err, want)
	}
	// Missing or blank APPDATA is an error even when XDG_CONFIG_HOME is set.
	for _, appData := range []string{"", "  "} {
		if got, err := defaultPathFor("windows", windowsHome, env(map[string]string{
			"APPDATA":         appData,
			"XDG_CONFIG_HOME": `D:\xdg`,
		})); err == nil {
			t.Fatalf("windows APPDATA %q = %q, want error", appData, got)
		}
	}
	if _, err := defaultPathFor("plan9", home, empty); err == nil {
		t.Fatal("unsupported operating system must fail")
	}
}

func TestWriteDiskConfigAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	first := newDiskConfig()
	first.Servers["one"] = &diskServer{
		ID: "one-id", Host: "one.test", Username: "alice",
		CredentialBackend: BackendAES, Password: "enc:v1:AAAA",
	}
	if err := writeDiskConfig(path, first); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// An invalid update is rejected before the existing file is replaced.
	invalid := cloneDiskConfig(first)
	invalid.Default = "missing"
	if err := writeDiskConfig(path, invalid); err == nil {
		t.Fatal("writeDiskConfig accepted an invalid update")
	}
	afterInvalid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterInvalid) != string(before) {
		t.Fatal("invalid update changed the existing config")
	}

	// A valid update replaces the file and leaves no temporary files behind.
	second := cloneDiskConfig(first)
	second.Default = "one"
	if err := writeDiskConfig(path, second); err != nil {
		t.Fatalf("replacement write: %v", err)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatalf("read replacement: %v", err)
	}
	if raw.Default != "one" || raw.Servers["one"] == nil || raw.Servers["one"].Host != "one.test" {
		t.Fatalf("replacement config = %+v", raw)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".config-") {
			t.Fatalf("leftover temporary file %q", entry.Name())
		}
	}
}

func TestAESFixtureCompatibility(t *testing.T) {
	raw, err := readDiskConfig(fixturePath(t, "v1_encrypted_config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	server := raw.Servers["legacy-enc"]
	password, err := decryptSecret(server.Password, server.Host, server.Username)
	if err != nil {
		t.Fatal(err)
	}
	if password != "fixture-enc-password-not-real" {
		t.Fatalf("password = %q", password)
	}
	otp, err := decryptSecret(server.OTPSecret, server.Host, server.Username)
	if err != nil || otp != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("otp = %q, %v", otp, err)
	}

	encrypted, err := encryptSecret("new secret", server.Host, server.Username)
	if err != nil {
		t.Fatal(err)
	}
	if !isEncrypted(encrypted) || strings.Contains(encrypted, "new secret") {
		t.Fatalf("bad ciphertext %q", encrypted)
	}
	decrypted, err := decryptSecret(encrypted, server.Host, server.Username)
	if err != nil || decrypted != "new secret" {
		t.Fatalf("round trip = %q, %v", decrypted, err)
	}
	if plain, err := decryptSecret("plaintext", "host", "user"); err != nil || plain != "plaintext" {
		t.Fatalf("plaintext passthrough = %q, %v", plain, err)
	}
	if _, err := decryptSecret(encrypted, "other-host", server.Username); err == nil {
		t.Fatal("wrong key must fail")
	}
	if _, err := decryptSecret("enc:v1:not-base64", "host", "user"); err == nil {
		t.Fatal("invalid base64 must fail")
	}
}

func TestLoadIsMetadataOnly(t *testing.T) {
	cases := []struct {
		fixture, alias, version string
		backend                 CredentialBackend
		hasOTP                  bool
	}{
		{"v1_encrypted_config.yaml", "legacy-enc", "1.0", BackendAES, true},
		{"v1_plaintext_config.yaml", "legacy-plain", "1.0", BackendAES, false},
		{"v2_aes_config.yaml", "v2-aes", "2.0", BackendAES, true},
		{"v2_keyring_config.yaml", "v2-keyring", "2.0", BackendKeyring, false},
	}
	for _, tc := range cases {
		keyring := newFakeKeyring()
		store, err := OpenWithKeyring(fixturePath(t, tc.fixture), keyring)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := store.Load()
		if err != nil {
			t.Fatalf("%s: %v", tc.fixture, err)
		}
		server := cfg.Servers[tc.alias]
		if cfg.Version != tc.version || server.Backend != tc.backend || server.HasOTPSecret != tc.hasOTP {
			t.Fatalf("%s: got version=%q backend=%q hasOTP=%v", tc.fixture, cfg.Version, server.Backend, server.HasOTPSecret)
		}
		if server.Password != "" || server.OTPSecret != "" {
			t.Fatalf("%s: metadata Load exposed secrets", tc.fixture)
		}
		if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
			t.Fatalf("%s: Load touched keyring (%d,%d,%d)", tc.fixture, sets, gets, deletes)
		}
	}
}

func TestResolveLegacyAndAES(t *testing.T) {
	store, err := OpenWithKeyring(fixturePath(t, "v1_encrypted_config.yaml"), newFakeKeyring())
	if err != nil {
		t.Fatal(err)
	}
	server, err := store.Resolve("legacy-enc")
	if err != nil {
		t.Fatal(err)
	}
	if server.Password != "fixture-enc-password-not-real" || server.OTPSecret != "JBSWY3DPEHPK3PXP" || server.Backend != BackendAES {
		t.Fatalf("unexpected legacy resolution: %+v", server)
	}
	if _, err := store.Resolve("does-not-exist"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("missing alias error = %v", err)
	}
}

func TestKeyringPreferredAndLazyMetadata(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	server := Server{Name: "prod", Host: "jump.example.test", Username: "alice", Password: "pw-secret", OTPSecret: "JBSWY3DPEHPK3PXP"}
	report, err := store.Add(server, false, BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendKeyring || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, path); mode != 0o600 {
			t.Fatalf("mode = %o", mode)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, forbidden := range []string{"pw-secret", "JBSWY3DPEHPK3PXP", "password:", "otp_secret:"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("keyring config contains %q:\n%s", forbidden, text)
		}
	}
	if !strings.Contains(text, "version: 2.0") || !strings.Contains(text, "credential_backend: keyring") {
		t.Fatalf("unexpected config:\n%s", text)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	id := cfg.Servers["prod"].ID
	if id == "" {
		t.Fatal("missing server id")
	}
	if _, gets, _ := keyring.counts(); gets != 0 {
		t.Fatalf("Load read keyring %d times", gets)
	}
	if _, ok := keyring.snapshot()[secretAccount(id, "password")]; !ok {
		t.Fatal("password is not keyed by opaque server id")
	}
	for account := range keyring.snapshot() {
		if strings.Contains(account, "prod") || strings.Contains(account, "jump.example.test") {
			t.Fatalf("keyring account leaks server metadata: %q", account)
		}
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != server.Password || resolved.OTPSecret != server.OTPSecret || !resolved.HasOTPSecret {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestAutoFallbackToAES(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.setErr = func(string, string) error { return errors.New("keyring locked") }
	store, path := testStore(t, keyring)
	server := Server{Name: "prod", Host: "jump.example.test", Username: "alice", Password: "pw-secret", OTPSecret: "JBSWY3DPEHPK3PXP"}
	report, err := store.Add(server, false, BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendAES || len(report.Warnings) == 0 {
		t.Fatalf("report = %+v", report)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "pw-secret") || !strings.Contains(string(data), "enc:v1:") {
		t.Fatalf("fallback is not encrypted:\n%s", data)
	}
	if len(keyring.snapshot()) != 0 {
		t.Fatal("fallback left a keyring copy behind")
	}
	keyring.resetCounts()
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != server.Password || resolved.OTPSecret != server.OTPSecret {
		t.Fatalf("resolved = %+v", resolved)
	}
	if _, gets, _ := keyring.counts(); gets != 0 {
		t.Fatal("AES fallback read the keyring")
	}
}

func TestFallbackCleansPartialKeyringEntry(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.setErr = func(account, _ string) error {
		if strings.HasSuffix(account, ":otp") {
			return errors.New("OTP write failed")
		}
		return nil
	}
	store, _ := testStore(t, keyring)
	server := Server{Name: "prod", Host: "host.test", Username: "alice", Password: "pw", OTPSecret: "OTP"}
	report, err := store.Add(server, false, BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendAES {
		t.Fatalf("backend = %q", report.Backends["prod"])
	}
	if len(keyring.snapshot()) != 0 {
		t.Fatal("partial keyring password was not cleaned up")
	}

	failing := newFakeKeyring()
	failing.setErr = func(string, string) error { return errors.New("keyring unavailable") }
	explicit, path := testStore(t, failing)
	_, err = explicit.Add(server, false, BackendKeyring)
	if err == nil {
		t.Fatal("explicit keyring write must fail when the keyring is unavailable")
	}
	if len(failing.snapshot()) != 0 {
		t.Fatal("failed explicit write left a keyring entry")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("failed explicit write created config: %v", statErr)
	}
}

func TestAddPreservesOtherCredentials(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	first := Server{Name: "one", Host: "one.test", Username: "alice", Password: "first-password", OTPSecret: "FIRSTOTP"}
	if _, err := store.Add(first, false, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	oldCiphertext := before.Servers["one"].Password
	oldID := before.Servers["one"].ID
	second := Server{Name: "two", Host: "two.test", Username: "bob", Password: "second-password"}
	if _, err := store.Add(second, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	after, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Servers["one"].Password != oldCiphertext || after.Servers["one"].ID != oldID {
		t.Fatal("untouched credential was rewritten")
	}
	if after.Servers["two"].CredentialBackend != BackendKeyring || after.Servers["two"].Password != "" {
		t.Fatalf("second server = %+v", after.Servers["two"])
	}
	resolved, err := store.Resolve("one")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != first.Password || resolved.OTPSecret != first.OTPSecret {
		t.Fatalf("first server changed: %+v", resolved)
	}
}

func TestKeyringMissingDoesNotDowngrade(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{Name: "prod", Host: "host.test", Username: "alice", Password: "pw"}, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	cfg, _ := store.Load()
	id := cfg.Servers["prod"].ID
	if err := keyring.Delete(secretAccount(id, "password")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Resolve("prod"); err == nil || !strings.Contains(err.Error(), "missing from the system keyring") {
		t.Fatalf("resolve error = %v", err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "enc:v1:") {
		t.Fatal("config unexpectedly fell back to AES on read")
	}
}

func TestSetDefaultDoesNotResolve(t *testing.T) {
	path := fixturePath(t, "v1_encrypted_config.yaml")
	keyring := newFakeKeyring()
	store, err := OpenWithKeyring(path, keyring)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetDefault("legacy-enc"); err != nil {
		t.Fatal(err)
	}
	if _, gets, _ := keyring.counts(); gets != 0 {
		t.Fatal("SetDefault read keyring")
	}
	after, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeRaw, _ := parseDiskConfig(before)
	if after.Version != configVersion1 || after.Servers["legacy-enc"].Password != beforeRaw.Servers["legacy-enc"].Password {
		t.Fatal("SetDefault mutated or resolved secret fields")
	}
}

func TestRemoveDeletesKeyringAfterCommit(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	first := Server{Name: "one", Host: "one.test", Username: "alice", Password: "pw-one", OTPSecret: "OTP1"}
	second := Server{Name: "two", Host: "two.test", Username: "bob", Password: "pw-two"}
	if _, err := store.Add(first, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(second, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	cfg, _ := store.Load()
	oldID := cfg.Servers["one"].ID
	report, err := store.Remove("one")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) != 0 {
		t.Fatalf("warnings = %v", report.Warnings)
	}
	remaining := keyring.snapshot()
	for account := range remaining {
		if strings.HasPrefix(account, oldID+":") {
			t.Fatalf("removed server key remains: %q", account)
		}
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.Servers["one"]; exists {
		t.Fatal("removed server still in config")
	}
	if cfg.Default != "two" {
		t.Fatalf("default = %q", cfg.Default)
	}

	keyring.deleteErr = func(string) error { return errors.New("keyring busy") }
	report, err = store.Remove("two")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) != 1 {
		t.Fatalf("cleanup warning missing: %+v", report)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestAddWriteFailureRollsBackNewKeyringEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce directory write denial through chmod")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permissions")
	}
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	old := Server{Name: "prod", Host: "host.test", Username: "alice", Password: "old-password"}
	if _, err := store.Add(old, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	changed := Server{Name: "prod", Host: "host.test", Username: "alice", Password: "new-password"}
	if _, err := store.Add(changed, false, BackendAuto); err == nil {
		t.Fatal("write into read-only directory unexpectedly succeeded")
	}
	keys := keyring.snapshot()
	if len(keys) != 1 {
		t.Fatalf("staged keyring entries were not cleaned up: %d keys", len(keys))
	}
	for _, value := range keys {
		if value != old.Password {
			t.Fatal("old credential was replaced before commit")
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.Resolve("prod")
	if err != nil || resolved.Password != old.Password {
		t.Fatalf("old credential no longer resolves: %+v, %v", resolved, err)
	}
}

// Credential operations may only touch the exact accounts named by the current
// config's opaque server IDs. This guards against broad or by-service cleanup.
func TestKeyringDeletesOnlyOwnedAccounts(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.data["another-user:password"] = "not-ours-password"
	keyring.data["another-user:otp"] = "not-ours-otp"
	keyring.data["unrelated-note"] = "keep-me"
	store, _ := testStore(t, keyring)
	server := Server{Name: "prod", Host: "host.test", Username: "alice", Password: "ours", OTPSecret: "OURSOTP"}
	if _, err := store.Add(server, false, BackendAuto); err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	ownID := cfg.Servers["prod"].ID
	if ownID == "another-user" {
		t.Fatal("generated id collided with unrelated account")
	}
	if _, err := store.Remove("prod"); err != nil {
		t.Fatal(err)
	}
	left := keyring.snapshot()
	for account, want := range map[string]string{
		"another-user:password": "not-ours-password",
		"another-user:otp":      "not-ours-otp",
		"unrelated-note":        "keep-me",
	} {
		if got, ok := left[account]; !ok || got != want {
			t.Fatalf("unrelated account %q was modified or removed", account)
		}
	}
	for account := range left {
		if strings.HasPrefix(account, ownID+":") {
			t.Fatalf("owned account %q survived removal", account)
		}
	}
}

func TestMigrateV1ToKeyringAndBack(t *testing.T) {
	keyring := newFakeKeyring()
	path := fixturePath(t, "v1_encrypted_config.yaml")
	store, err := OpenWithKeyring(path, keyring)
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.Migrate("", BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["legacy-enc"] != BackendKeyring || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v", report)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Version != configVersion2 || raw.Servers["legacy-enc"].CredentialBackend != BackendKeyring {
		t.Fatalf("config not migrated: %+v", raw.Servers["legacy-enc"])
	}
	if raw.Servers["legacy-enc"].Password != "" || raw.Servers["legacy-enc"].OTPSecret != "" {
		t.Fatal("inline secret remained after keyring migration")
	}
	resolved, err := store.Resolve("legacy-enc")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "fixture-enc-password-not-real" || resolved.OTPSecret != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("migrated resolution = %+v", resolved)
	}

	report, err = store.Migrate("legacy-enc", BackendAES)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["legacy-enc"] != BackendAES {
		t.Fatalf("report = %+v", report)
	}
	if len(keyring.snapshot()) != 0 {
		t.Fatal("old keyring entries were not removed")
	}
	resolved, err = store.Resolve("legacy-enc")
	if err != nil || resolved.Password != "fixture-enc-password-not-real" {
		t.Fatalf("AES resolution after migration = %+v, %v", resolved, err)
	}
}

func TestMigrateAutoFallbackAndExplicitFailure(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.setErr = func(string, string) error { return errors.New("keyring unavailable") }
	path := fixturePath(t, "v1_encrypted_config.yaml")
	store, err := OpenWithKeyring(path, keyring)
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.Migrate("", BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["legacy-enc"] != BackendAES || len(report.Warnings) == 0 {
		t.Fatalf("fallback report = %+v", report)
	}
	raw, _ := readDiskConfig(path)
	if raw.Version != configVersion2 || raw.Servers["legacy-enc"].CredentialBackend != BackendAES {
		t.Fatalf("fallback config = %+v", raw.Servers["legacy-enc"])
	}

	path = fixturePath(t, "v1_encrypted_config.yaml")
	before, _ := os.ReadFile(path)
	store, _ = OpenWithKeyring(path, keyring)
	if _, err := store.Migrate("", BackendKeyring); err == nil {
		t.Fatal("explicit keyring migration must fail")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("failed migration changed the config")
	}
	if len(keyring.snapshot()) != 0 {
		t.Fatal("failed migration left staged entries")
	}
}

func TestMigrateFailureCleansEarlierStagedEntries(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	first := Server{Name: "one", Host: "one.test", Username: "alice", Password: "pw-one"}
	second := Server{Name: "two", Host: "two.test", Username: "bob", Password: "pw-two"}
	if _, err := store.Add(first, false, BackendAES); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(second, false, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	attempts := 0
	keyring.setErr = func(account, _ string) error {
		if strings.HasSuffix(account, ":password") {
			attempts++
		}
		if attempts >= 2 {
			return errors.New("second server failed")
		}
		return nil
	}
	if _, err := store.Migrate("", BackendKeyring); err == nil {
		t.Fatal("migration unexpectedly succeeded")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("failed multi-server migration changed config")
	}
	if len(keyring.snapshot()) != 0 {
		t.Fatalf("staged entries leaked: %v", keyring.snapshot())
	}
}

func TestConfigValidation(t *testing.T) {
	cases := map[string]string{
		"unsupported version": "version: 3.0\nservers: {}\n",
		"missing host":        "version: 1.0\nservers:\n  x:\n    username: a\n    password: p\n",
		"missing username":    "version: 1.0\nservers:\n  x:\n    host: h\n    password: p\n",
		"missing password":    "version: 1.0\nservers:\n  x:\n    host: h\n    username: a\n",
		"bad v2 backend":      "version: 2.0\nservers:\n  x:\n    id: abc\n    host: h\n    username: a\n    credential_backend: auto\n",
		"duplicate ids":       "version: 2.0\nservers:\n  x:\n    id: abc\n    host: h\n    username: a\n    credential_backend: keyring\n  y:\n    id: abc\n    host: h\n    username: b\n    credential_backend: keyring\n",
		"dual storage":        "version: 2.0\nservers:\n  x:\n    id: abc\n    host: h\n    username: a\n    credential_backend: keyring\n    password: enc:v1:AAAA\n",
		"missing default":     "version: 2.0\ndefault: nope\nservers: {}\n",
		"bad id":              "version: 2.0\nservers:\n  x:\n    id: 'bad:id'\n    host: h\n    username: a\n    credential_backend: keyring\n",
		"not yaml mapping":    "- just\n- a list\n",
	}
	for name, data := range cases {
		if _, err := parseDiskConfig([]byte(data)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
