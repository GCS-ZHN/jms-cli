package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
)

// ServerUpdate describes fields to change on an existing server. Empty string
// fields keep the current value. ClearOTPSecret removes the stored OTP secret
// and cannot be combined with a non-empty OTPSecret.
type ServerUpdate struct {
	Host           string
	Username       string
	Password       string
	OTPSecret      string
	ClearOTPSecret bool
}

func validateUpdate(alias string, update ServerUpdate) error {
	if update.OTPSecret != "" && update.ClearOTPSecret {
		return fmt.Errorf("config: server %q update cannot set and clear the OTP secret at once", alias)
	}
	return nil
}

// UpdateSnapshot fingerprints the on-disk target record and the merged
// credentials that ResolveUpdate produced. It is opaque; pass it to
// UpdateIfUnchanged so a later write is refused when the entry or a kept
// credential changed while the caller was validating the merged server.
type UpdateSnapshot struct {
	fingerprint [32]byte
}

func updateSnapshot(raw *diskConfig, alias string, merged Server) UpdateSnapshot {
	disk := raw.Servers[alias]
	if disk == nil {
		return UpdateSnapshot{}
	}
	h := sha256.New()
	for _, field := range []string{
		string(raw.Version), alias,
		disk.ID, disk.Host, disk.Username, string(disk.CredentialBackend), disk.Password, disk.OTPSecret,
		merged.Host, merged.Username, merged.Password, merged.OTPSecret, string(merged.Backend),
	} {
		fmt.Fprintf(h, "%d:%s\n", len(field), field)
	}
	var snapshot UpdateSnapshot
	copy(snapshot.fingerprint[:], h.Sum(nil))
	return snapshot
}

// ResolveUpdate returns the server that Update would write, resolving only
// credentials the update keeps, plus an opaque snapshot of the state it was
// derived from. It never modifies the configuration file.
func (s *Store) ResolveUpdate(alias string, update ServerUpdate) (Server, UpdateSnapshot, error) {
	if err := validateUpdate(alias, update); err != nil {
		return Server{}, UpdateSnapshot{}, err
	}
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return Server{}, UpdateSnapshot{}, err
	}
	merged, _, err := s.mergeUpdate(raw, alias, update)
	if err != nil {
		return Server{}, UpdateSnapshot{}, err
	}
	return merged, updateSnapshot(raw, alias, merged), nil
}

// mergeUpdate applies update to the recorded entry, reading only credentials
// that stay unchanged. It returns the merged server and the old keyring record
// ID that becomes unreachable once the update commits.
func (s *Store) mergeUpdate(raw *diskConfig, alias string, update ServerUpdate) (Server, string, error) {
	disk, ok := raw.Servers[alias]
	if !ok || disk == nil {
		return Server{}, "", fmt.Errorf("%w: %s", ErrServerNotFound, alias)
	}
	oldBackend := disk.CredentialBackend
	if raw.Version == configVersion1 {
		oldBackend = BackendAES
	}
	if oldBackend != BackendKeyring && oldBackend != BackendAES {
		return Server{}, "", fmt.Errorf("config: server %q has an unsupported credential backend", alias)
	}

	merged := Server{
		Name:     alias,
		ID:       disk.ID,
		Host:     disk.Host,
		Username: disk.Username,
		Backend:  oldBackend,
	}
	if update.Host != "" {
		merged.Host = update.Host
	}
	if update.Username != "" {
		merged.Username = update.Username
	}
	if merged.Host == "" {
		return Server{}, "", fmt.Errorf("config: server %q is missing host", alias)
	}
	if merged.Username == "" {
		return Server{}, "", fmt.Errorf("config: server %q is missing username", alias)
	}

	switch {
	case update.Password != "":
		merged.Password = update.Password
	case oldBackend == BackendKeyring:
		password, err := s.keyring.Get(secretAccount(disk.ID, "password"))
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) {
				return Server{}, "", fmt.Errorf(
					"config: password for server %q is missing from the system keyring; supply a new password to update", alias)
			}
			return Server{}, "", fmt.Errorf("config: read password for server %q from the system keyring: %w", alias, err)
		}
		if password == "" {
			return Server{}, "", fmt.Errorf("config: password for server %q is empty in the system keyring", alias)
		}
		merged.Password = password
	default:
		// AES ciphertext is bound to the recorded host and username, so an
		// unchanged password is decrypted with the old metadata and later
		// re-encrypted with the new one.
		password, err := decryptSecret(disk.Password, disk.Host, disk.Username)
		if err != nil {
			return Server{}, "", fmt.Errorf("config: decrypt credentials for server %q: %w", alias, err)
		}
		if password == "" {
			return Server{}, "", fmt.Errorf("config: password for server %q is missing", alias)
		}
		merged.Password = password
	}

	switch {
	case update.ClearOTPSecret:
		merged.OTPSecret = ""
	case update.OTPSecret != "":
		merged.OTPSecret = update.OTPSecret
	case oldBackend == BackendKeyring:
		otp, err := s.keyring.Get(secretAccount(disk.ID, "otp"))
		if err != nil && !errors.Is(err, ErrSecretNotFound) {
			return Server{}, "", fmt.Errorf("config: read OTP secret for server %q from the system keyring: %w", alias, err)
		}
		merged.OTPSecret = otp
	default:
		otp, err := decryptSecret(disk.OTPSecret, disk.Host, disk.Username)
		if err != nil {
			return Server{}, "", fmt.Errorf("config: decrypt OTP secret for server %q: %w", alias, err)
		}
		merged.OTPSecret = otp
	}
	merged.HasOTPSecret = merged.OTPSecret != ""

	oldKeyringID := ""
	if oldBackend == BackendKeyring {
		oldKeyringID = disk.ID
	}
	return merged, oldKeyringID, nil
}

// Update changes fields of an existing server in place. It preserves the
// alias, default selection and recorded credential backend (v1 entries are
// upgraded to v2 using AES), resolves only credentials that are kept, and
// stages the resulting credentials under a fresh server id before atomically
// replacing the file. Superseded keyring entries are deleted only after the
// new configuration is committed, with cleanup failures reported as warnings.
//
// A missing alias returns ErrServerNotFound and a missing config file returns
// ErrConfigNotFound. A failure while reading kept credentials or staging the
// new record leaves the old config and its credentials untouched.
func (s *Store) Update(alias string, update ServerUpdate) (SaveReport, error) {
	return s.update(alias, update, nil)
}

// UpdateIfUnchanged is Update, but it commits only when the target entry and
// the merged credentials still match the snapshot returned by ResolveUpdate.
// A caller that validates the merged server (the CLI authenticates against
// JumpServer) uses this to avoid writing a server that changed after it was
// validated. A changed target returns an error and leaves the file untouched.
func (s *Store) UpdateIfUnchanged(alias string, update ServerUpdate, expected UpdateSnapshot) (SaveReport, error) {
	if expected.fingerprint == ([32]byte{}) {
		return SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)},
			fmt.Errorf("config: server %q update requires a snapshot from ResolveUpdate", alias)
	}
	return s.update(alias, update, &expected)
}

func (s *Store) update(alias string, update ServerUpdate, expected *UpdateSnapshot) (SaveReport, error) {
	report := SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)}
	if err := validateUpdate(alias, update); err != nil {
		return report, err
	}
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return report, err
	}
	merged, oldKeyringID, err := s.mergeUpdate(raw, alias, update)
	if err != nil {
		return report, err
	}
	if expected != nil {
		if current := updateSnapshot(raw, alias, merged); current != *expected {
			return report, fmt.Errorf("config: server %q changed while validating", alias)
		}
	}
	taken := idsInUse(raw)
	if oldKeyringID != "" {
		taken[oldKeyringID] = struct{}{}
	}
	delete(raw.Servers, alias)
	// Other legacy entries are upgraded without moving their credentials.
	if err := s.upgradeToV2(raw, taken); err != nil {
		return report, err
	}
	record, actual, warnings, err := s.prepareRecord(merged, merged.Backend, taken)
	if err != nil {
		return report, err
	}
	report.Warnings = append(report.Warnings, warnings...)
	raw.Version = configVersion2
	raw.Servers[alias] = record

	if err := writeDiskConfig(s.path, raw); err != nil {
		cleanupErr := s.cleanupNewKeyring(record, actual)
		if cleanupErr != nil {
			return report, fmt.Errorf("%w (also failed to clean up staged keyring entry)", err)
		}
		return report, err
	}

	if oldKeyringID != "" {
		if err := s.deleteKeyringRecord(oldKeyringID); err != nil {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("config: server %q was updated, but its previous keyring entry could not be removed", alias))
		}
	}
	report.Backends = backendMap(raw)
	return report, nil
}
