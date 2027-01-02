package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestSystemKeyringIntegration runs the full Store workflow against the real
// operating-system keyring. It is a REAL integration test (not a fake): it runs
// by default on a desktop where a usable keyring is available and skips
// cleanly under CI/CD or when no usable keyring is present.
//
// Isolation:
//   - CI/CD is detected first, before any keychain access, and skips.
//   - On Linux a D-Bus session bus is required; otherwise it skips.
//   - Every run uses a unique, throwaway test service
//     `jms-cli-test-<pid>-<nanos>` and NEVER the production `jms-cli` service.
//   - The real HOME is preserved (never overridden).
//   - Only exact accounts created by this run are cleaned up (via t.Cleanup,
//     best-effort); there is no DeleteAll, service-wide enumeration, or
//     selector based on user input.
//   - The config file is a temp file under t.TempDir(); the user's real config
//     is never read or written.
//
// Credentials are obvious non-real dummy values; they are only ever stored
// under the unique test service.
//
// Workflow covered: Add(BackendKeyring) -> Resolve from real keyring ->
// Migrate(BackendAES) [old keyring accounts removed] -> Resolve from AES ->
// Migrate(BackendKeyring) [fresh opaque ID, YAML metadata-only again, real
// keyring Resolve returns the original dummy credentials, new exact accounts
// tracked] -> Update(keyring) [metadata and both secrets replaced under a
// fresh ID, superseded exact accounts removed] -> Update(clear OTP) [password
// kept under a fresh ID, OTP account removed] -> Remove [final keyring
// accounts deleted] -> separate keyring-backed Add + Remove. Both migration
// directions and the keyring Update staging/cleanup path are exercised against
// the real OS keyring.
func TestSystemKeyringIntegration(t *testing.T) {
	if name, ok := ciMarkerEnv(); ok {
		t.Skipf("real OS keyring integration skipped under CI/CD (%s is set); no keychain access attempted", name)
	}
	if !keyringIntegrationSupported(runtime.GOOS) {
		t.Skipf("real OS keyring integration is only covered on macOS and Linux (GOOS=%s); skipping", runtime.GOOS)
	}
	if runtime.GOOS == "linux" && os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("real OS keyring integration skipped: no D-Bus session bus (DBUS_SESSION_BUS_ADDRESS is unset); run on a desktop session")
	}

	// Unique throwaway service; never KeyringService ("jms-cli").
	service := fmt.Sprintf("jms-cli-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	keyring := &systemKeyring{service: service}

	// owned lists every exact account this test creates. t.Cleanup deletes only
	// those accounts, best-effort. It is registered before creating any entry.
	owned := make([]string, 0, 8)
	own := func(account string) { owned = append(owned, account) }
	t.Cleanup(func() {
		for _, account := range owned {
			if err := keyring.Delete(account); err != nil {
				t.Logf("cleanup: exact-account delete for %q on unique test service failed: %v", account, err)
			}
		}
	})

	// Isolated preflight on the unique test service. If the backend is
	// unavailable or unusable, skip rather than fail.
	probeAccount := "acceptance-preflight-" + testHex(t, 8)
	own(probeAccount)
	const probeValue = "jms-keyring-preflight-not-a-real-secret"
	if err := keyring.Set(probeAccount, probeValue); err != nil {
		t.Skipf("real OS keyring unavailable (preflight set failed on unique test service): %v", err)
	}
	if got, err := keyring.Get(probeAccount); err != nil || got != probeValue {
		t.Skipf("real OS keyring unavailable (preflight get failed on unique test service: %v)", err)
	}
	if err := keyring.Delete(probeAccount); err != nil {
		t.Skipf("real OS keyring unavailable for clean test teardown (preflight delete failed): %v", err)
	}
	if _, err := keyring.Get(probeAccount); !errors.Is(err, ErrSecretNotFound) {
		t.Skipf("real OS keyring preflight did not remove its probe entry cleanly (get after delete: %v)", err)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	store, err := OpenWithKeyring(cfgPath, keyring)
	if err != nil {
		t.Fatalf("OpenWithKeyring: %v", err)
	}

	alias := "keyring-it"
	dummyPassword := "dummy-keyring-password-" + testHex(t, 8)
	dummyOTP := "dummy-keyring-otp-" + testHex(t, 8)
	server := Server{
		Name:      alias,
		Host:      "keyring-it.invalid",
		Username:  "keyring-it-user",
		Password:  dummyPassword,
		OTPSecret: dummyOTP,
	}

	// 1) Add with BackendKeyring: YAML stores metadata only.
	report, err := store.Add(server, true, BackendKeyring)
	if err != nil {
		t.Fatalf("Store.Add(keyring): %v", err)
	}
	if got := report.Backends[alias]; got != BackendKeyring {
		t.Fatalf("Add report backend = %q, want %q", got, BackendKeyring)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after Add = %o, want 0600", got)
	}
	rawText := readText(t, cfgPath)
	for _, secret := range []string{dummyPassword, dummyOTP} {
		if strings.Contains(rawText, secret) {
			t.Errorf("keyring-backed YAML contains a plaintext secret")
		}
	}
	if strings.Contains(rawText, "password:") || strings.Contains(rawText, "otp_secret:") {
		t.Errorf("keyring-backed YAML unexpectedly contains a secret field:\n%s", rawText)
	}
	rawAfterAdd := readDiskForTest(t, cfgPath)
	added := rawAfterAdd.Servers[alias]
	if added == nil {
		t.Fatalf("server %q missing from config after Add", alias)
	}
	if rawAfterAdd.Default != alias {
		t.Errorf("default = %q, want %q after Add(setDefault)", rawAfterAdd.Default, alias)
	}
	if added.CredentialBackend != BackendKeyring {
		t.Errorf("credential_backend = %q, want keyring", added.CredentialBackend)
	}
	if added.Password != "" || added.OTPSecret != "" {
		t.Errorf("keyring-backed disk record carries inline secrets")
	}
	serverID := added.ID
	if serverID == "" {
		t.Fatalf("keyring-backed server has no opaque id")
	}
	passwordAccount := secretAccount(serverID, "password")
	otpAccount := secretAccount(serverID, "otp")
	own(passwordAccount)
	own(otpAccount)

	// 2) Resolve through the real keyring.
	resolved, err := store.Resolve(alias)
	if err != nil {
		t.Fatalf("Store.Resolve(keyring): %v", err)
	}
	if resolved.Backend != BackendKeyring || resolved.ID != serverID ||
		resolved.Password != dummyPassword || resolved.OTPSecret != dummyOTP ||
		!resolved.HasOTPSecret || resolved.Host != server.Host || resolved.Username != server.Username {
		t.Errorf("resolved keyring server mismatch: backend=%q id_match=%v password_match=%v otp_match=%v has_otp=%v",
			resolved.Backend, resolved.ID == serverID, resolved.Password == dummyPassword,
			resolved.OTPSecret == dummyOTP, resolved.HasOTPSecret)
	}

	// 3) Migrate keyring -> AES: new ciphertext in YAML, old exact keyring
	// entries removed after the new config commits.
	report, err = store.Migrate(alias, BackendAES)
	if err != nil {
		t.Fatalf("Store.Migrate(aes): %v", err)
	}
	if got := report.Backends[alias]; got != BackendAES {
		t.Errorf("Migrate report backend = %q, want %q", got, BackendAES)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after Migrate = %o, want 0600", got)
	}
	rawAfterMigrate := readDiskForTest(t, cfgPath)
	migrated := rawAfterMigrate.Servers[alias]
	if migrated == nil {
		t.Fatalf("server %q missing from config after Migrate", alias)
	}
	if migrated.CredentialBackend != BackendAES {
		t.Errorf("credential_backend after Migrate = %q, want aes", migrated.CredentialBackend)
	}
	if migrated.ID == "" || migrated.ID == serverID {
		t.Errorf("Migrate did not issue a fresh opaque id (old=%q new=%q)", serverID, migrated.ID)
	}
	if !strings.HasPrefix(migrated.Password, "enc:v1:") || !strings.HasPrefix(migrated.OTPSecret, "enc:v1:") {
		t.Errorf("AES-migrated secrets are not enc:v1 encrypted")
	}
	rawText = readText(t, cfgPath)
	for _, secret := range []string{dummyPassword, dummyOTP} {
		if strings.Contains(rawText, secret) {
			t.Errorf("AES-migrated YAML contains a plaintext secret")
		}
	}
	for _, account := range []string{passwordAccount, otpAccount} {
		if value, err := keyring.Get(account); !errors.Is(err, ErrSecretNotFound) {
			t.Errorf("old keyring account %q was not removed by Migrate (value length %d, err=%v)", account, len(value), err)
		}
	}
	resolvedAES, err := store.Resolve(alias)
	if err != nil {
		t.Fatalf("Store.Resolve(AES after Migrate): %v", err)
	}
	if resolvedAES.Backend != BackendAES || resolvedAES.ID != migrated.ID ||
		resolvedAES.Password != dummyPassword || resolvedAES.OTPSecret != dummyOTP {
		t.Errorf("AES-migrated server does not resolve to the original dummy credentials")
	}

	// 4) Migrate AES -> keyring: the AES record resolved above is moved back to
	// the real test keyring. Assert the YAML is metadata-only again, the opaque
	// ID is fresh, and Resolve reads the original dummy credentials from the
	// real keyring. Track the new generated ID's exact accounts for cleanup.
	report, err = store.Migrate(alias, BackendKeyring)
	if err != nil {
		t.Fatalf("Store.Migrate(keyring, AES->keyring): %v", err)
	}
	if got := report.Backends[alias]; got != BackendKeyring {
		t.Errorf("AES->keyring Migrate report backend = %q, want %q", got, BackendKeyring)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after AES->keyring Migrate = %o, want 0600", got)
	}
	rawAfterRoundTrip := readDiskForTest(t, cfgPath)
	roundTripped := rawAfterRoundTrip.Servers[alias]
	if roundTripped == nil {
		t.Fatalf("server %q missing from config after AES->keyring Migrate", alias)
	}
	if roundTripped.CredentialBackend != BackendKeyring {
		t.Errorf("credential_backend after AES->keyring Migrate = %q, want keyring", roundTripped.CredentialBackend)
	}
	if roundTripped.ID == "" || roundTripped.ID == migrated.ID || roundTripped.ID == serverID {
		t.Errorf("AES->keyring Migrate did not issue a fresh opaque id (original=%q aes=%q new=%q)", serverID, migrated.ID, roundTripped.ID)
	}
	if roundTripped.Password != "" || roundTripped.OTPSecret != "" {
		t.Errorf("AES->keyring migrated disk record still carries inline secrets (password set=%v otp set=%v)",
			roundTripped.Password != "", roundTripped.OTPSecret != "")
	}
	rawText = readText(t, cfgPath)
	for _, secret := range []string{dummyPassword, dummyOTP} {
		if strings.Contains(rawText, secret) {
			t.Errorf("AES->keyring migrated YAML contains a plaintext secret")
		}
	}
	if strings.Contains(rawText, "password:") || strings.Contains(rawText, "otp_secret:") {
		t.Errorf("AES->keyring migrated YAML unexpectedly contains a secret field:\n%s", rawText)
	}
	if strings.Contains(rawText, "enc:v1:") {
		t.Errorf("AES->keyring migrated YAML still contains AES ciphertext")
	}
	roundTripPasswordAccount := secretAccount(roundTripped.ID, "password")
	roundTripOTPAccount := secretAccount(roundTripped.ID, "otp")
	own(roundTripPasswordAccount)
	own(roundTripOTPAccount)
	// Real keyring Resolve must return the original dummy credentials.
	resolvedRoundTrip, err := store.Resolve(alias)
	if err != nil {
		t.Fatalf("Store.Resolve(real keyring after AES->keyring Migrate): %v", err)
	}
	if resolvedRoundTrip.Backend != BackendKeyring || resolvedRoundTrip.ID != roundTripped.ID ||
		resolvedRoundTrip.Password != dummyPassword || resolvedRoundTrip.OTPSecret != dummyOTP ||
		!resolvedRoundTrip.HasOTPSecret || resolvedRoundTrip.Host != server.Host || resolvedRoundTrip.Username != server.Username {
		t.Errorf("AES->keyring migrated server does not resolve from the real test keyring to the original dummy credentials")
	}
	// Confirm the freshly generated ID's exact accounts exist in the unique
	// test service.
	if value, err := keyring.Get(roundTripPasswordAccount); err != nil || value != dummyPassword {
		t.Errorf("new generated password account is not readable from the unique test service after AES->keyring Migrate (err=%v)", err)
	}
	if value, err := keyring.Get(roundTripOTPAccount); err != nil || value != dummyOTP {
		t.Errorf("new generated OTP account is not readable from the unique test service after AES->keyring Migrate (err=%v)", err)
	}

	// 5) Update the keyring-backed server in place: a fresh opaque ID is staged
	// in the real keyring, metadata and both secrets change, and the
	// superseded exact accounts are deleted only after the config commits.
	updatedPassword := "dummy-keyring-updated-password-" + testHex(t, 8)
	updatedOTP := "dummy-keyring-updated-otp-" + testHex(t, 8)
	report, err = store.Update(alias, ServerUpdate{
		Host:      "keyring-it-updated.invalid",
		Username:  "keyring-it-updated-user",
		Password:  updatedPassword,
		OTPSecret: updatedOTP,
	})
	if err != nil {
		t.Fatalf("Store.Update(keyring): %v", err)
	}
	if got := report.Backends[alias]; got != BackendKeyring {
		t.Errorf("Update report backend = %q, want %q", got, BackendKeyring)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("Update warnings = %v, want none", report.Warnings)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after Update = %o, want 0600", got)
	}
	rawAfterUpdate := readDiskForTest(t, cfgPath)
	updated := rawAfterUpdate.Servers[alias]
	if updated == nil {
		t.Fatalf("server %q missing from config after Update", alias)
	}
	if updated.ID == "" || updated.ID == roundTripped.ID || updated.ID == migrated.ID || updated.ID == serverID {
		t.Errorf("Update did not issue a fresh opaque id (previous=%q new=%q)", roundTripped.ID, updated.ID)
	}
	if updated.Host != "keyring-it-updated.invalid" || updated.Username != "keyring-it-updated-user" ||
		updated.CredentialBackend != BackendKeyring || updated.Password != "" || updated.OTPSecret != "" {
		t.Errorf("Update disk record mismatch: backend=%q host_changed=%v user_changed=%v inline_password=%v inline_otp=%v",
			updated.CredentialBackend, updated.Host == "keyring-it-updated.invalid", updated.Username == "keyring-it-updated-user",
			updated.Password != "", updated.OTPSecret != "")
	}
	rawText = readText(t, cfgPath)
	for _, secret := range []string{dummyPassword, dummyOTP, updatedPassword, updatedOTP} {
		if strings.Contains(rawText, secret) {
			t.Errorf("keyring-backed YAML after Update contains a plaintext secret")
		}
	}
	if strings.Contains(rawText, "password:") || strings.Contains(rawText, "otp_secret:") || strings.Contains(rawText, "enc:v1:") {
		t.Errorf("keyring-backed YAML after Update unexpectedly contains credential material")
	}
	for _, account := range []string{roundTripPasswordAccount, roundTripOTPAccount} {
		if value, err := keyring.Get(account); !errors.Is(err, ErrSecretNotFound) {
			t.Errorf("superseded keyring account %q was not removed by Update (value length %d, err=%v)", account, len(value), err)
		}
	}
	updatedPasswordAccount := secretAccount(updated.ID, "password")
	updatedOTPAccount := secretAccount(updated.ID, "otp")
	own(updatedPasswordAccount)
	own(updatedOTPAccount)
	if value, err := keyring.Get(updatedPasswordAccount); err != nil || value != updatedPassword {
		t.Errorf("updated password account is not readable from the unique test service (err=%v)", err)
	}
	if value, err := keyring.Get(updatedOTPAccount); err != nil || value != updatedOTP {
		t.Errorf("updated OTP account is not readable from the unique test service (err=%v)", err)
	}
	resolvedUpdate, err := store.Resolve(alias)
	if err != nil {
		t.Fatalf("Store.Resolve after keyring Update: %v", err)
	}
	if resolvedUpdate.Backend != BackendKeyring || resolvedUpdate.ID != updated.ID ||
		resolvedUpdate.Host != "keyring-it-updated.invalid" || resolvedUpdate.Username != "keyring-it-updated-user" ||
		resolvedUpdate.Password != updatedPassword || resolvedUpdate.OTPSecret != updatedOTP || !resolvedUpdate.HasOTPSecret {
		t.Errorf("keyring-backed server after Update does not resolve from the real test keyring to the updated credentials")
	}

	// Clearing the OTP secret while keeping the password rotates the ID once
	// more and removes the OTP account from the superseded record.
	report, err = store.Update(alias, ServerUpdate{ClearOTPSecret: true})
	if err != nil {
		t.Fatalf("Store.Update(clear OTP): %v", err)
	}
	if got := report.Backends[alias]; got != BackendKeyring {
		t.Errorf("clear-OTP Update report backend = %q, want %q", got, BackendKeyring)
	}
	if len(report.Warnings) != 0 {
		t.Errorf("clear-OTP Update warnings = %v, want none", report.Warnings)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after clear-OTP Update = %o, want 0600", got)
	}
	rawAfterClear := readDiskForTest(t, cfgPath)
	cleared := rawAfterClear.Servers[alias]
	if cleared == nil || cleared.ID == "" || cleared.ID == updated.ID || cleared.CredentialBackend != BackendKeyring {
		t.Fatalf("clear-OTP Update did not persist a fresh keyring record")
	}
	if cleared.Host != "keyring-it-updated.invalid" || cleared.Username != "keyring-it-updated-user" ||
		cleared.Password != "" || cleared.OTPSecret != "" {
		t.Errorf("clear-OTP Update disk record mismatch: backend=%q inline_password=%v inline_otp=%v",
			cleared.CredentialBackend, cleared.Password != "", cleared.OTPSecret != "")
	}
	for _, account := range []string{updatedPasswordAccount, updatedOTPAccount} {
		if value, err := keyring.Get(account); !errors.Is(err, ErrSecretNotFound) {
			t.Errorf("superseded keyring account %q was not removed by clear-OTP Update (value length %d, err=%v)", account, len(value), err)
		}
	}
	finalPasswordAccount := secretAccount(cleared.ID, "password")
	finalOTPAccount := secretAccount(cleared.ID, "otp")
	own(finalPasswordAccount)
	own(finalOTPAccount)
	if value, err := keyring.Get(finalPasswordAccount); err != nil || value != updatedPassword {
		t.Errorf("kept password account is not readable from the unique test service after clear-OTP Update (err=%v)", err)
	}
	if _, err := keyring.Get(finalOTPAccount); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("cleared OTP account unexpectedly exists after clear-OTP Update (err=%v)", err)
	}
	resolvedClear, err := store.Resolve(alias)
	if err != nil {
		t.Fatalf("Store.Resolve after clear-OTP Update: %v", err)
	}
	if resolvedClear.Backend != BackendKeyring || resolvedClear.ID != cleared.ID ||
		resolvedClear.Password != updatedPassword || resolvedClear.OTPSecret != "" || resolvedClear.HasOTPSecret ||
		resolvedClear.Host != "keyring-it-updated.invalid" || resolvedClear.Username != "keyring-it-updated-user" {
		t.Errorf("keyring-backed server after clear-OTP Update does not resolve from the real test keyring as expected")
	}

	// 6) Remove the now keyring-backed server:
	// metadata is removed and the newly generated exact accounts are deleted.
	report, err = store.Remove(alias)
	if err != nil {
		t.Fatalf("Store.Remove(%s): %v", alias, err)
	}
	if _, ok := report.Backends[alias]; ok {
		t.Errorf("removed server %q still reported in Backends", alias)
	}
	if rawAfterRemove := readDiskForTest(t, cfgPath); rawAfterRemove.Servers[alias] != nil {
		t.Errorf("server %q still present in config after Remove", alias)
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after Remove = %o, want 0600", got)
	}
	for _, account := range []string{finalPasswordAccount, finalOTPAccount} {
		if value, err := keyring.Get(account); !errors.Is(err, ErrSecretNotFound) {
			t.Errorf("final keyring account %q was not removed by Remove (value length %d, err=%v)", account, len(value), err)
		}
	}

	// 7) Also exercise Remove on a keyring-backed server so the real keyring
	// deletion path (exact <id>:password and <id>:otp) is covered.
	alias2 := "keyring-remove-it"
	dummyPassword2 := "dummy-keyring-remove-password-" + testHex(t, 8)
	dummyOTP2 := "dummy-keyring-remove-otp-" + testHex(t, 8)
	server2 := Server{
		Name:      alias2,
		Host:      "keyring-remove-it.invalid",
		Username:  "keyring-remove-it-user",
		Password:  dummyPassword2,
		OTPSecret: dummyOTP2,
	}
	if _, err := store.Add(server2, false, BackendKeyring); err != nil {
		t.Fatalf("Store.Add(keyring, remove phase): %v", err)
	}
	rawPhase2 := readDiskForTest(t, cfgPath)
	added2 := rawPhase2.Servers[alias2]
	if added2 == nil || added2.ID == "" || added2.CredentialBackend != BackendKeyring {
		t.Fatalf("second keyring-backed Add did not persist a valid keyring record")
	}
	passwordAccount2 := secretAccount(added2.ID, "password")
	otpAccount2 := secretAccount(added2.ID, "otp")
	own(passwordAccount2)
	own(otpAccount2)
	if value, err := keyring.Get(passwordAccount2); err != nil || value != dummyPassword2 {
		t.Errorf("second keyring-backed server password account is not readable from the unique test service (err=%v)", err)
	}
	if _, err := store.Remove(alias2); err != nil {
		t.Fatalf("Store.Remove(%s, keyring-backed): %v", alias2, err)
	}
	if rawPhase2 = readDiskForTest(t, cfgPath); rawPhase2.Servers[alias2] != nil {
		t.Errorf("keyring-backed server %q still present in config after Remove", alias2)
	}
	for _, account := range []string{passwordAccount2, otpAccount2} {
		if value, err := keyring.Get(account); !errors.Is(err, ErrSecretNotFound) {
			t.Errorf("keyring account %q was not removed by Remove (value length %d, err=%v)", account, len(value), err)
		}
	}
	if got := filePerm(t, cfgPath); got != 0o600 {
		t.Errorf("config mode after keyring-backed Remove = %o, want 0600", got)
	}

	t.Logf("real keyring integration passed on unique test service (OS %s); %d exact test accounts tracked for cleanup", runtime.GOOS, len(owned))
}

// keyringIntegrationSupported reports whether the real OS keyring integration
// test is covered on goos. Windows must skip before any credential store is
// touched, so the guard is kept as a standalone testable decision.
func keyringIntegrationSupported(goos string) bool {
	switch goos {
	case "darwin", "linux":
		return true
	default:
		return false
	}
}

// ciMarkerEnv returns the first CI/CD marker variable that is set. The real
// keyring test refuses to touch the keychain at all when any marker is set.
func ciMarkerEnv() (string, bool) {
	for _, name := range []string{
		"CI",
		"GITHUB_ACTIONS",
		"GITLAB_CI",
		"JENKINS_URL",
		"CIRCLECI",
		"BUILDKITE",
		"TF_BUILD",
		"CODEBUILD_BUILD_ID",
		"TRAVIS",
		"DRONE",
		"TEAMCITY_VERSION",
		"AZURE_PIPELINES",
	} {
		if os.Getenv(name) != "" {
			return name, true
		}
	}
	return "", false
}

// testHex returns n random bytes as lowercase hex, used for unique test-only
// account names and dummy credentials.
func testHex(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate test randomness: %v", err)
	}
	return hex.EncodeToString(buf)
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func readDiskForTest(t *testing.T, path string) *diskConfig {
	t.Helper()
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatalf("read config %s: %v", path, err)
	}
	return raw
}

func filePerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}
