package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUpdateAESChangesFieldsAndPreservesOtherServers(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	prod := Server{Name: "prod", Host: "old.example.test", Username: "alice", Password: "old-password", OTPSecret: "OLDOTP"}
	if _, err := store.Add(prod, true, BackendAES); err != nil {
		t.Fatal(err)
	}
	backup := Server{Name: "backup", Host: "backup.example.test", Username: "bob", Password: "backup-password"}
	if _, err := store.Add(backup, false, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	oldID := before.Servers["prod"].ID
	oldBackup := *before.Servers["backup"]

	report, err := store.Update("prod", ServerUpdate{
		Host:      "new.example.test",
		Username:  "carol",
		Password:  "new-password",
		OTPSecret: "NEWOTP",
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendAES || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v", report)
	}
	after, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != configVersion2 || after.Default != "prod" {
		t.Fatalf("version/default = %q/%q, want 2.0/prod", after.Version, after.Default)
	}
	updated := after.Servers["prod"]
	if updated == nil {
		t.Fatal("updated server missing")
	}
	if updated.ID == oldID || updated.ID == "" {
		t.Fatalf("updated server id = %q, want a fresh non-empty id", updated.ID)
	}
	if updated.Host != "new.example.test" || updated.Username != "carol" || updated.CredentialBackend != BackendAES {
		t.Fatalf("updated metadata = %+v", updated)
	}
	if !strings.HasPrefix(updated.Password, "enc:v1:") || !strings.HasPrefix(updated.OTPSecret, "enc:v1:") {
		t.Fatalf("updated credentials are not encrypted: %+v", updated)
	}
	if got := *after.Servers["backup"]; got != oldBackup {
		t.Fatalf("other server changed: %+v, want %+v", got, oldBackup)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Host != "new.example.test" || resolved.Username != "carol" ||
		resolved.Password != "new-password" || resolved.OTPSecret != "NEWOTP" ||
		!resolved.HasOTPSecret || resolved.Backend != BackendAES {
		t.Fatalf("resolved updated server = %+v", resolved)
	}
	resolvedBackup, err := store.Resolve("backup")
	if err != nil {
		t.Fatal(err)
	}
	if resolvedBackup.Password != backup.Password {
		t.Fatalf("backup password = %q, want preserved", resolvedBackup.Password)
	}
	if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
		t.Fatalf("AES update touched the keyring (%d,%d,%d)", sets, gets, deletes)
	}
}

func TestUpdateKeepsUnspecifiedFieldsAndReencrypts(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	const (
		password = "kept-password"
		otp      = "KEPTOTP"
	)
	if _, err := store.Add(Server{
		Name: "prod", Host: "old.example.test", Username: "alice", Password: password, OTPSecret: otp,
	}, true, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	oldCiphertext := before.Servers["prod"].Password
	oldOTPCiphertext := before.Servers["prod"].OTPSecret

	// Changing host and username re-encrypts kept secrets with the new key.
	if _, err := store.Update("prod", ServerUpdate{Host: "moved.example.test", Username: "dana"}); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Host != "moved.example.test" || resolved.Username != "dana" ||
		resolved.Password != password || resolved.OTPSecret != otp || !resolved.HasOTPSecret {
		t.Fatalf("resolved after metadata update = %+v", resolved)
	}
	after, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Servers["prod"].Password == oldCiphertext {
		t.Fatal("kept password ciphertext was copied instead of re-encrypted for new metadata")
	}
	if after.Servers["prod"].OTPSecret == oldOTPCiphertext {
		t.Fatal("kept OTP ciphertext was copied instead of re-encrypted for new metadata")
	}

	// Clearing the OTP secret keeps the password and removes the inline secret.
	if _, err := store.Update("prod", ServerUpdate{ClearOTPSecret: true}); err != nil {
		t.Fatal(err)
	}
	resolved, err = store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != password || resolved.OTPSecret != "" || resolved.HasOTPSecret {
		t.Fatalf("resolved after clearing OTP = %+v", resolved)
	}
	after, err = readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Servers["prod"].OTPSecret != "" {
		t.Fatalf("cleared OTP ciphertext remained: %q", after.Servers["prod"].OTPSecret)
	}

	// Setting OTP while keeping a password stored in AES works too.
	if _, err := store.Update("prod", ServerUpdate{OTPSecret: "ADDEDOTP"}); err != nil {
		t.Fatal(err)
	}
	resolved, err = store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != password || resolved.OTPSecret != "ADDEDOTP" || !resolved.HasOTPSecret {
		t.Fatalf("resolved after setting OTP = %+v", resolved)
	}
	if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
		t.Fatalf("AES update touched the keyring (%d,%d,%d)", sets, gets, deletes)
	}
}

func TestUpdateRejectsSetAndClearOTP(t *testing.T) {
	store, path := testStore(t, newFakeKeyring())
	if _, err := store.Add(Server{Name: "prod", Host: "host.test", Username: "alice", Password: "pw"}, true, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	update := ServerUpdate{OTPSecret: "NEWOTP", ClearOTPSecret: true}
	if _, err := store.Update("prod", update); err == nil || !strings.Contains(err.Error(), "set and clear") {
		t.Fatalf("Update error = %v, want set-and-clear rejection", err)
	}
	if _, _, err := store.ResolveUpdate("prod", update); err == nil || !strings.Contains(err.Error(), "set and clear") {
		t.Fatalf("ResolveUpdate error = %v, want set-and-clear rejection", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("rejected update modified the config file")
	}
}

func TestUpdateKeyringStagesFreshIDAndCleansOld(t *testing.T) {
	keyring := newFakeKeyring()
	keyring.data["unrelated-note"] = "keep-me"
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.example.test", Username: "alice", Password: "old-keyring-pw", OTPSecret: "OLDKEYOTP",
	}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(Server{
		Name: "other", Host: "other.example.test", Username: "bob", Password: "other-keyring-pw", OTPSecret: "OTHEROTP",
	}, false, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	oldID := cfg.Servers["prod"].ID
	otherID := cfg.Servers["other"].ID

	report, err := store.Update("prod", ServerUpdate{Password: "new-keyring-pw", OTPSecret: "NEWKEYOTP"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendKeyring || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v", report)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != "2.0" || cfg.Default != "prod" {
		t.Fatalf("version/default = %q/%q, want 2.0/prod", cfg.Version, cfg.Default)
	}
	newID := cfg.Servers["prod"].ID
	if newID == "" || newID == oldID {
		t.Fatalf("updated keyring server id = %q, want fresh id (old %q)", newID, oldID)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "new-keyring-pw" || resolved.OTPSecret != "NEWKEYOTP" || !resolved.HasOTPSecret || resolved.Backend != BackendKeyring {
		t.Fatalf("resolved updated server = %+v", resolved)
	}
	entries := keyring.snapshot()
	for _, account := range []string{secretAccount(oldID, "password"), secretAccount(oldID, "otp")} {
		if _, ok := entries[account]; ok {
			t.Fatalf("superseded keyring account %q was not deleted", account)
		}
	}
	if entries[secretAccount(newID, "password")] != "new-keyring-pw" || entries[secretAccount(newID, "otp")] != "NEWKEYOTP" {
		t.Fatalf("new keyring entries = %v", entries)
	}
	if entries[secretAccount(otherID, "password")] != "other-keyring-pw" || entries[secretAccount(otherID, "otp")] != "OTHEROTP" {
		t.Fatalf("other server keyring entries changed: %v", entries)
	}
	if entries["unrelated-note"] != "keep-me" {
		t.Fatalf("unrelated keyring entry changed: %v", entries)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Servers["prod"].Password != "" || raw.Servers["prod"].OTPSecret != "" {
		t.Fatal("keyring server stored inline secrets")
	}

	// Clearing OTP keeps the password in the keyring and deletes the OTP entry.
	secondID := newID
	if _, err := store.Update("prod", ServerUpdate{ClearOTPSecret: true}); err != nil {
		t.Fatal(err)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	finalID := cfg.Servers["prod"].ID
	if finalID == "" || finalID == secondID {
		t.Fatalf("id after clearing OTP = %q, want fresh id (old %q)", finalID, secondID)
	}
	resolved, err = store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "new-keyring-pw" || resolved.OTPSecret != "" || resolved.HasOTPSecret {
		t.Fatalf("resolved after clearing OTP = %+v", resolved)
	}
	entries = keyring.snapshot()
	for _, account := range []string{secretAccount(secondID, "password"), secretAccount(secondID, "otp")} {
		if _, ok := entries[account]; ok {
			t.Fatalf("superseded keyring account %q survived clearing OTP", account)
		}
	}
	if entries[secretAccount(finalID, "password")] != "new-keyring-pw" {
		t.Fatalf("password entry after clearing OTP = %v", entries)
	}
	if _, ok := entries[secretAccount(finalID, "otp")]; ok {
		t.Fatalf("OTP entry remained after clearing: %v", entries)
	}
	if entries["unrelated-note"] != "keep-me" || entries[secretAccount(otherID, "password")] != "other-keyring-pw" {
		t.Fatalf("unrelated keyring entries were modified: %v", entries)
	}
}

func TestUpdateKeyringFailureLeavesOldConfigAndCredentials(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.example.test", Username: "alice", Password: "old-keyring-pw", OTPSecret: "OLDKEYOTP",
	}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	oldEntries := keyring.snapshot()
	keyring.setErr = func(string, string) error { return errors.New("keyring locked") }

	if _, err := store.Update("prod", ServerUpdate{Password: "new-keyring-pw"}); err == nil || !strings.Contains(err.Error(), "keyring") {
		t.Fatalf("Update error = %v, want keyring failure", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("failed keyring update modified the config file")
	}
	if got := keyring.snapshot(); len(got) != len(oldEntries) {
		t.Fatalf("failed keyring update changed entries: %v, want %v", got, oldEntries)
	}
	for account, want := range oldEntries {
		if got := keyring.snapshot()[account]; got != want {
			t.Fatalf("keyring account %q = %q, want %q", account, got, want)
		}
	}
	keyring.setErr = nil
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "old-keyring-pw" || resolved.OTPSecret != "OLDKEYOTP" || resolved.Backend != BackendKeyring {
		t.Fatalf("old credentials no longer resolve: %+v", resolved)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Servers["prod"].CredentialBackend != BackendKeyring || strings.Contains(string(after), "enc:v1:") {
		t.Fatal("failed keyring update silently downgraded the backend to AES")
	}
}

func TestUpdateKeyringMissingKeptSecretAndRecovery(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.example.test", Username: "alice", Password: "old-keyring-pw", OTPSecret: "OLDKEYOTP",
	}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	oldID := cfg.Servers["prod"].ID
	delete(keyring.data, secretAccount(oldID, "password"))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Keeping a missing password is an explicit failure.
	if _, err := store.Update("prod", ServerUpdate{Host: "new.example.test"}); err == nil || !strings.Contains(err.Error(), "missing from the system keyring") {
		t.Fatalf("Update error = %v, want missing keyring password", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("failed update modified the config file")
	}

	// Supplying a new password while keeping the intact OTP entry recovers
	// without needing the missing password.
	report, err := store.Update("prod", ServerUpdate{Password: "recovered-pw"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["prod"] != BackendKeyring || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v", report)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "recovered-pw" || resolved.OTPSecret != "OLDKEYOTP" || !resolved.HasOTPSecret {
		t.Fatalf("recovered server = %+v", resolved)
	}
	cfg, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	newID := cfg.Servers["prod"].ID
	entries := keyring.snapshot()
	if entries[secretAccount(newID, "password")] != "recovered-pw" || entries[secretAccount(newID, "otp")] != "OLDKEYOTP" {
		t.Fatalf("recovered keyring entries = %v", entries)
	}
	if _, ok := entries[secretAccount(oldID, "otp")]; ok {
		t.Fatal("superseded OTP entry was not deleted during recovery")
	}
}

func TestUpdateKeyringCleanupWarningAndWriteFailureRollback(t *testing.T) {
	t.Run("cleanup_failure_is_a_warning", func(t *testing.T) {
		keyring := newFakeKeyring()
		store, _ := testStore(t, keyring)
		if _, err := store.Add(Server{Name: "prod", Host: "host.test", Username: "alice", Password: "old-pw"}, true, BackendKeyring); err != nil {
			t.Fatal(err)
		}
		cfg, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		oldID := cfg.Servers["prod"].ID
		keyring.deleteErr = func(string) error { return errors.New("keyring busy") }

		report, err := store.Update("prod", ServerUpdate{Password: "new-pw"})
		if err != nil {
			t.Fatal(err)
		}
		if report.Backends["prod"] != BackendKeyring || len(report.Warnings) != 1 ||
			!strings.Contains(report.Warnings[0], "previous keyring entry") {
			t.Fatalf("report = %+v, want cleanup warning", report)
		}
		if strings.Contains(strings.Join(report.Warnings, " "), "new-pw") {
			t.Fatal("warning leaked a secret")
		}
		resolved, err := store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "new-pw" {
			t.Fatalf("resolved password = %q, want new-pw", resolved.Password)
		}
		entries := keyring.snapshot()
		if _, ok := entries[secretAccount(oldID, "password")]; !ok {
			t.Fatal("failing delete did not leave the old entry behind for the warning case")
		}
	})

	t.Run("write_failure_cleans_staged_keyring_entry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not enforce directory write denial through chmod")
		}
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory write permissions")
		}
		keyring := newFakeKeyring()
		store, path := testStore(t, keyring)
		if _, err := store.Add(Server{
			Name: "prod", Host: "host.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
		}, true, BackendKeyring); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		oldEntries := keyring.snapshot()
		if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Dir(path), 0o700)

		if _, err := store.Update("prod", ServerUpdate{Password: "new-pw"}); err == nil {
			t.Fatal("write into read-only directory unexpectedly succeeded")
		}
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatal("failed update modified the config file")
		}
		entries := keyring.snapshot()
		if len(entries) != len(oldEntries) {
			t.Fatalf("staged keyring entry was not cleaned up: %v", entries)
		}
		for account, want := range oldEntries {
			if got := entries[account]; got != want {
				t.Fatalf("keyring account %q = %q, want %q", account, got, want)
			}
		}
		resolved, err := store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "old-pw" || resolved.OTPSecret != "OLDOTP" {
			t.Fatalf("old credentials no longer resolve: %+v", resolved)
		}
	})

	t.Run("write_failure_reports_failed_staged_cleanup", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not enforce directory write denial through chmod")
		}
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory write permissions")
		}
		keyring := newFakeKeyring()
		store, path := testStore(t, keyring)
		if _, err := store.Add(Server{
			Name: "prod", Host: "host.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
		}, true, BackendKeyring); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		oldEntries := keyring.snapshot()
		if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Dir(path), 0o700)
		keyring.deleteErr = func(string) error { return errors.New("delete failed") }

		_, err = store.Update("prod", ServerUpdate{Password: "new-pw"})
		if err == nil || !strings.Contains(err.Error(), "also failed to clean up staged keyring entry") {
			t.Fatalf("Update error = %v, want failed staged cleanup reported", err)
		}
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatal("failed update modified the config file")
		}
		entries := keyring.snapshot()
		for account, want := range oldEntries {
			if got := entries[account]; got != want {
				t.Fatalf("old keyring account %q = %q, want %q", account, got, want)
			}
		}
		if len(entries) != len(oldEntries)+2 {
			t.Fatalf("expected the two reported orphaned staged entries, got %v (old %v)", entries, oldEntries)
		}
		resolved, err := store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "old-pw" || resolved.OTPSecret != "OLDOTP" {
			t.Fatalf("old credentials no longer resolve: %+v", resolved)
		}
	})
}

func TestUpdateLegacyV1UpgradesToV2(t *testing.T) {
	t.Run("plaintext_v1", func(t *testing.T) {
		keyring := newFakeKeyring()
		path := fixturePath(t, "v1_plaintext_config.yaml")
		store, err := OpenWithKeyring(path, keyring)
		if err != nil {
			t.Fatal(err)
		}
		report, err := store.Update("legacy-plain", ServerUpdate{Password: "new-pw"})
		if err != nil {
			t.Fatal(err)
		}
		if report.Backends["legacy-plain"] != BackendAES || len(report.Warnings) != 0 {
			t.Fatalf("report = %+v", report)
		}
		raw, err := readDiskConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw.Version != configVersion2 || raw.Default != "legacy-plain" {
			t.Fatalf("version/default = %q/%q", raw.Version, raw.Default)
		}
		entry := raw.Servers["legacy-plain"]
		if entry == nil || entry.CredentialBackend != BackendAES || entry.ID == "" {
			t.Fatalf("upgraded entry = %+v", entry)
		}
		if !strings.HasPrefix(entry.Password, "enc:v1:") || strings.Contains(string(mustReadFile(t, path)), "new-pw") {
			t.Fatal("updated password was not encrypted")
		}
		if entry.OTPSecret != "" {
			t.Fatalf("unexpected OTP ciphertext: %q", entry.OTPSecret)
		}
		data := string(mustReadFile(t, path))
		if strings.Contains(data, "fixture-plain-password-not-real") || strings.Contains(data, "new-pw") {
			t.Fatal("plaintext secret remained in upgraded config")
		}
		resolved, err := store.Resolve("legacy-plain")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "new-pw" || resolved.OTPSecret != "" || resolved.Backend != BackendAES {
			t.Fatalf("resolved upgraded server = %+v", resolved)
		}
		if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
			t.Fatalf("v1 update touched the keyring (%d,%d,%d)", sets, gets, deletes)
		}
	})

	t.Run("encrypted_v1_keeps_otp_and_reencrypts_for_new_host", func(t *testing.T) {
		keyring := newFakeKeyring()
		path := fixturePath(t, "v1_encrypted_config.yaml")
		store, err := OpenWithKeyring(path, keyring)
		if err != nil {
			t.Fatal(err)
		}
		before, err := store.Resolve("legacy-enc")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Update("legacy-enc", ServerUpdate{Host: "moved.example.test", Username: "erin"}); err != nil {
			t.Fatal(err)
		}
		raw, err := readDiskConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw.Version != configVersion2 || raw.Servers["legacy-enc"].CredentialBackend != BackendAES {
			t.Fatalf("upgraded entry = %+v version=%q", raw.Servers["legacy-enc"], raw.Version)
		}
		resolved, err := store.Resolve("legacy-enc")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Host != "moved.example.test" || resolved.Username != "erin" ||
			resolved.Password != before.Password || resolved.OTPSecret != before.OTPSecret ||
			!resolved.HasOTPSecret {
			t.Fatalf("resolved migrated server = %+v, want kept credentials", resolved)
		}
		if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
			t.Fatalf("v1 update touched the keyring (%d,%d,%d)", sets, gets, deletes)
		}
	})
}

func TestResolveUpdateDoesNotWrite(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{
		Name: "prod", Host: "old.example.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
	}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entriesBefore := keyring.snapshot()
	merged, snapshot, err := store.ResolveUpdate("prod", ServerUpdate{Host: "new.example.test", Username: "carol", Password: "new-pw"})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.fingerprint == ([32]byte{}) {
		t.Fatal("ResolveUpdate returned an empty snapshot")
	}
	if merged.Host != "new.example.test" || merged.Username != "carol" ||
		merged.Password != "new-pw" || merged.OTPSecret != "OLDOTP" || !merged.HasOTPSecret ||
		merged.Backend != BackendKeyring {
		t.Fatalf("merged server = %+v", merged)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("ResolveUpdate modified the config file")
	}
	if got := keyring.snapshot(); len(got) != len(entriesBefore) {
		t.Fatalf("ResolveUpdate changed keyring entries: %v", got)
	}
	for account, want := range entriesBefore {
		if got := keyring.snapshot()[account]; got != want {
			t.Fatalf("ResolveUpdate changed keyring account %q", account)
		}
	}
}

func TestUpdateErrors(t *testing.T) {
	t.Run("missing_config", func(t *testing.T) {
		store, _ := testStore(t, newFakeKeyring())
		if _, err := store.Update("prod", ServerUpdate{Password: "pw"}); !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("Update error = %v, want ErrConfigNotFound", err)
		}
		if _, _, err := store.ResolveUpdate("prod", ServerUpdate{Password: "pw"}); !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("ResolveUpdate error = %v, want ErrConfigNotFound", err)
		}
	})

	t.Run("unknown_alias", func(t *testing.T) {
		store, path := testStore(t, newFakeKeyring())
		if _, err := store.Add(Server{Name: "prod", Host: "host.test", Username: "alice", Password: "pw"}, true, BackendAES); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Update("nosuch", ServerUpdate{Password: "pw"}); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("Update error = %v, want ErrServerNotFound", err)
		}
		if _, _, err := store.ResolveUpdate("nosuch", ServerUpdate{Password: "pw"}); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("ResolveUpdate error = %v, want ErrServerNotFound", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatal("update of unknown alias modified the config file")
		}
	})
}

func TestUpdatePreservesOtherServersOnV2(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{Name: "one", Host: "one.test", Username: "alice", Password: "pw-one"}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(Server{Name: "two", Host: "two.test", Username: "bob", Password: "pw-two"}, false, BackendAES); err != nil {
		t.Fatal(err)
	}
	before, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	oneBefore := *before.Servers["one"]
	twoBefore := *before.Servers["two"]
	if _, err := store.Update("one", ServerUpdate{Password: "pw-one-new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update("two", ServerUpdate{OTPSecret: "TWOOTP"}); err != nil {
		t.Fatal(err)
	}
	after, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Default != "one" {
		t.Fatalf("default = %q, want one", after.Default)
	}
	oneAfter := after.Servers["one"]
	if oneAfter.ID == oneBefore.ID || oneAfter.Host != oneBefore.Host || oneAfter.Username != oneBefore.Username {
		t.Fatalf("one entry unexpected after update: before=%+v after=%+v", oneBefore, oneAfter)
	}
	twoAfter := after.Servers["two"]
	if twoAfter.ID == twoBefore.ID || twoAfter.Host != twoBefore.Host || twoAfter.Username != twoBefore.Username {
		t.Fatalf("two entry unexpected after OTP update: before=%+v after=%+v", twoBefore, twoAfter)
	}
	// Updating "two" only adds OTP; its AES ciphertext for the unchanged
	// password is rewritten under the fresh id but must resolve to the same
	// password.
	resolvedTwo, err := store.Resolve("two")
	if err != nil {
		t.Fatal(err)
	}
	if resolvedTwo.Password != "pw-two" || resolvedTwo.OTPSecret != "TWOOTP" {
		t.Fatalf("resolved two = %+v", resolvedTwo)
	}
	resolvedOne, err := store.Resolve("one")
	if err != nil {
		t.Fatal(err)
	}
	if resolvedOne.Password != "pw-one-new" {
		t.Fatalf("resolved one = %+v", resolvedOne)
	}
}

func TestUpdateIfUnchangedRejectsConcurrentChanges(t *testing.T) {
	t.Run("target_record_changed", func(t *testing.T) {
		store, path := testStore(t, newFakeKeyring())
		if _, err := store.Add(Server{
			Name: "prod", Host: "old.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
		}, true, BackendAES); err != nil {
			t.Fatal(err)
		}
		update := ServerUpdate{Password: "validated-pw"}
		merged, snapshot, err := store.ResolveUpdate("prod", update)
		if err != nil {
			t.Fatal(err)
		}
		if merged.Password != "validated-pw" {
			t.Fatalf("resolved password = %q, want validated-pw", merged.Password)
		}

		// Another writer changes the target after validation started.
		if _, err := store.Update("prod", ServerUpdate{Host: "concurrent.test"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateIfUnchanged("prod", update, snapshot); err == nil || !strings.Contains(err.Error(), "changed while validating") {
			t.Fatalf("UpdateIfUnchanged error = %v, want changed-while-validating", err)
		}
		raw, err := readDiskConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw.Servers["prod"].Host != "concurrent.test" {
			t.Fatalf("failed update overwrote the concurrent host change: %+v", raw.Servers["prod"])
		}
		resolved, err := store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "old-pw" || resolved.OTPSecret != "OLDOTP" {
			t.Fatalf("failed update wrote the validated password: %+v", resolved)
		}

		// Re-resolving against the new state allows a fresh validated update.
		_, fresh, err := store.ResolveUpdate("prod", update)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateIfUnchanged("prod", update, fresh); err != nil {
			t.Fatal(err)
		}
		resolved, err = store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Host != "concurrent.test" || resolved.Password != "validated-pw" || resolved.OTPSecret != "OLDOTP" {
			t.Fatalf("fresh validated update = %+v", resolved)
		}
	})

	t.Run("kept_keyring_secret_changed", func(t *testing.T) {
		keyring := newFakeKeyring()
		store, path := testStore(t, keyring)
		if _, err := store.Add(Server{
			Name: "prod", Host: "old.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
		}, true, BackendKeyring); err != nil {
			t.Fatal(err)
		}
		cfg, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		id := cfg.Servers["prod"].ID
		update := ServerUpdate{Host: "moved.test"}
		merged, snapshot, err := store.ResolveUpdate("prod", update)
		if err != nil {
			t.Fatal(err)
		}
		if merged.Password != "old-pw" || merged.OTPSecret != "OLDOTP" {
			t.Fatalf("resolved kept credentials = %+v", merged)
		}
		// The keyring secret rotates without a config write.
		if err := keyring.Set(secretAccount(id, "password"), "externally-rotated-pw"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateIfUnchanged("prod", update, snapshot); err == nil || !strings.Contains(err.Error(), "changed while validating") {
			t.Fatalf("UpdateIfUnchanged error = %v, want changed-while-validating", err)
		}
		raw, err := readDiskConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if raw.Servers["prod"].Host != "old.test" || raw.Servers["prod"].ID != id {
			t.Fatalf("failed update modified the config: %+v", raw.Servers["prod"])
		}
		resolved, err := store.Resolve("prod")
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Password != "externally-rotated-pw" || resolved.OTPSecret != "OLDOTP" {
			t.Fatalf("failed update reverted the keyring secret: %+v", resolved)
		}
	})

	t.Run("empty_snapshot_rejected", func(t *testing.T) {
		store, _ := testStore(t, newFakeKeyring())
		if _, err := store.Add(Server{Name: "prod", Host: "host.test", Username: "alice", Password: "pw"}, true, BackendAES); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateIfUnchanged("prod", ServerUpdate{Password: "new-pw"}, UpdateSnapshot{}); err == nil ||
			!strings.Contains(err.Error(), "requires a snapshot") {
			t.Fatalf("UpdateIfUnchanged error = %v, want missing-snapshot rejection", err)
		}
	})
}

func TestUpdateV1MultiServerUpgrade(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	legacy := "version: 1.0\n" +
		"default: one\n" +
		"servers:\n" +
		"  one:\n" +
		"    host: one.test\n" +
		"    username: a\n" +
		"    password: one-plain-secret\n" +
		"  two:\n" +
		"    host: two.test\n" +
		"    username: b\n" +
		"    password: two-plain-secret\n" +
		"    otp_secret: TWOOTP\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := store.Update("two", ServerUpdate{Host: "two-new.test", Username: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Backends["one"] != BackendAES || report.Backends["two"] != BackendAES {
		t.Fatalf("report backends = %v, want aes for both", report.Backends)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Version != configVersion2 || raw.Default != "one" {
		t.Fatalf("version/default = %q/%q, want 2.0/one", raw.Version, raw.Default)
	}
	for alias, entry := range raw.Servers {
		if entry == nil || entry.ID == "" || entry.CredentialBackend != BackendAES || !strings.HasPrefix(entry.Password, "enc:v1:") {
			t.Fatalf("server %q was not upgraded to AES v2: %+v", alias, entry)
		}
	}
	data := string(mustReadFile(t, path))
	for _, secret := range []string{"one-plain-secret", "two-plain-secret", "TWOOTP"} {
		if strings.Contains(data, secret) {
			t.Fatalf("upgraded config still contains plaintext %q:\n%s", secret, data)
		}
	}
	one, err := store.Resolve("one")
	if err != nil {
		t.Fatal(err)
	}
	if one.Host != "one.test" || one.Username != "a" || one.Password != "one-plain-secret" || one.OTPSecret != "" {
		t.Fatalf("other legacy server changed: %+v", one)
	}
	two, err := store.Resolve("two")
	if err != nil {
		t.Fatal(err)
	}
	if two.Host != "two-new.test" || two.Username != "c" || two.Password != "two-plain-secret" || two.OTPSecret != "TWOOTP" || !two.HasOTPSecret {
		t.Fatalf("updated legacy server = %+v", two)
	}
	if sets, gets, deletes := keyring.counts(); sets != 0 || gets != 0 || deletes != 0 {
		t.Fatalf("v1 multi-server update touched the keyring (%d,%d,%d)", sets, gets, deletes)
	}
}

func TestUpdateAESRecoveryFromCorruptPassword(t *testing.T) {
	store, path := testStore(t, newFakeKeyring())
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.test", Username: "alice", Password: "good-password", OTPSecret: "GOODOTP",
	}, true, BackendAES); err != nil {
		t.Fatal(err)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	raw.Servers["prod"].Password = "enc:v1:AAAA"
	if err := writeDiskConfig(path, raw); err != nil {
		t.Fatal(err)
	}
	update := ServerUpdate{Host: "moved.test"}
	if _, err := store.Update("prod", update); err == nil || !strings.Contains(err.Error(), "decrypt credentials") {
		t.Fatalf("Update keeping corrupt password error = %v, want decrypt failure", err)
	}
	if _, _, err := store.ResolveUpdate("prod", update); err == nil || !strings.Contains(err.Error(), "decrypt credentials") {
		t.Fatalf("ResolveUpdate keeping corrupt password error = %v, want decrypt failure", err)
	}

	// Supplying a new password recovers the entry while keeping and
	// re-encrypting the intact OTP secret for the moved host.
	if _, err := store.Update("prod", ServerUpdate{Host: "moved.test", Password: "recovered-password"}); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Host != "moved.test" || resolved.Username != "alice" ||
		resolved.Password != "recovered-password" || resolved.OTPSecret != "GOODOTP" || !resolved.HasOTPSecret {
		t.Fatalf("recovered server = %+v", resolved)
	}
}

func TestUpdateAESCorruptOTPWhileKept(t *testing.T) {
	store, path := testStore(t, newFakeKeyring())
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.test", Username: "alice", Password: "good-password", OTPSecret: "GOODOTP",
	}, true, BackendAES); err != nil {
		t.Fatal(err)
	}
	raw, err := readDiskConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	raw.Servers["prod"].OTPSecret = "enc:v1:AAAA"
	if err := writeDiskConfig(path, raw); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = store.ResolveUpdate("prod", ServerUpdate{Host: "moved.test"})
	if err == nil || !strings.Contains(err.Error(), "decrypt OTP secret") {
		t.Fatalf("ResolveUpdate keeping corrupt OTP error = %v, want OTP decrypt failure", err)
	}
	if _, err := store.Update("prod", ServerUpdate{Host: "moved.test"}); err == nil || !strings.Contains(err.Error(), "decrypt OTP secret") {
		t.Fatalf("Update keeping corrupt OTP error = %v, want OTP decrypt failure", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatal("failed OTP decrypt update modified the config file")
	}
	// Clearing the corrupt OTP does not need to decrypt it.
	if _, err := store.Update("prod", ServerUpdate{ClearOTPSecret: true}); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Password != "good-password" || resolved.OTPSecret != "" || resolved.HasOTPSecret {
		t.Fatalf("resolved after clearing corrupt OTP = %+v", resolved)
	}
}

func TestUpdateKeyringPartialStagingReportsCleanupFailure(t *testing.T) {
	keyring := newFakeKeyring()
	store, path := testStore(t, keyring)
	if _, err := store.Add(Server{
		Name: "prod", Host: "prod.test", Username: "alice", Password: "old-pw", OTPSecret: "OLDOTP",
	}, true, BackendKeyring); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	oldEntries := keyring.snapshot()
	keyring.setErr = func(account, _ string) error {
		if strings.HasSuffix(account, ":otp") {
			return errors.New("otp write failed")
		}
		return nil
	}
	keyring.deleteErr = func(string) error { return errors.New("delete failed") }

	_, err = store.Update("prod", ServerUpdate{Password: "new-pw", OTPSecret: "NEWOTP"})
	if err == nil || !strings.Contains(err.Error(), "otp write failed") ||
		!strings.Contains(err.Error(), "partial keyring cleanup failed") {
		t.Fatalf("Update error = %v, want OTP staging failure and cleanup warning in the error", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatal("failed partial keyring staging modified the config file")
	}
	entries := keyring.snapshot()
	for account, want := range oldEntries {
		if got := entries[account]; got != want {
			t.Fatalf("old keyring account %q = %q, want %q", account, got, want)
		}
	}
	if len(entries) != len(oldEntries)+1 {
		t.Fatalf("expected exactly one reported orphaned staged entry, got entries %v (old %v)", entries, oldEntries)
	}
	// The same reported cleanup applies to Add's explicit keyring path.
	if _, err := store.Add(Server{
		Name: "other", Host: "other.test", Username: "bob", Password: "pw", OTPSecret: "OTP",
	}, false, BackendKeyring); err == nil || !strings.Contains(err.Error(), "partial keyring cleanup failed") {
		t.Fatalf("Add error = %v, want cleanup warning in the error", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatal("failed Add modified the config file")
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
