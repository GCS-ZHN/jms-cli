package config

import (
	"errors"
	"fmt"
)

// Migrate moves credentials to preferred for one server (or all when alias is
// empty). Auto prefers the system keyring and falls back to AES. Legacy AES
// entries already in the file can be promoted without a separate export step.
//
// All target credentials are resolved and staged under fresh record IDs before
// the file changes. A failure leaves the old config and its credentials
// untouched; only after a successful atomic write are superseded keyring
// entries deleted.
func (s *Store) Migrate(alias string, preferred CredentialBackend) (SaveReport, error) {
	report := SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)}
	preferred, err := normalizeWriteBackend(preferred)
	if err != nil {
		return report, err
	}
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return report, err
	}
	targets := sortedAliases(raw.Servers)
	if alias != "" {
		if _, ok := raw.Servers[alias]; !ok {
			return report, fmt.Errorf("%w: %s", ErrServerNotFound, alias)
		}
		targets = []string{alias}
	}

	taken := idsInUse(raw)
	originalVersion := raw.Version
	changed := originalVersion == configVersion1
	// A v1 file cannot be written as v2 without giving every entry an ID and
	// encrypting inline plaintext. This is local file work only: it moves no
	// credential into or out of the keyring.
	if originalVersion == configVersion1 {
		if err := s.upgradeToV2(raw, taken); err != nil {
			return report, err
		}
	}

	var stagedKeyring []string
	var supersededKeyring []string
	cleanupStaged := func() error {
		var failures []error
		for _, id := range stagedKeyring {
			if err := s.deleteKeyringRecord(id); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	fail := func(err error) (SaveReport, error) {
		if cleanupErr := cleanupStaged(); cleanupErr != nil {
			return report, fmt.Errorf("%w (also failed to clean up staged keyring entries)", err)
		}
		return report, err
	}

	for _, target := range targets {
		disk := raw.Servers[target]
		if disk == nil {
			continue
		}
		current := disk.CredentialBackend
		switch {
		case current == BackendKeyring && preferred != BackendAES:
			// Already in the preferred store. Auto/Keyring both leave it alone.
			continue
		case current == BackendAES && preferred == BackendAES:
			// Already using the fallback backend.
			continue
		}

		resolved, err := s.resolveRaw(target, raw)
		if err != nil {
			return fail(fmt.Errorf("config: migrate server %q: %w", target, err))
		}
		record, actual, warnings, err := s.prepareRecord(resolved, preferred, taken)
		if err != nil {
			return fail(fmt.Errorf("config: migrate server %q: %w", target, err))
		}
		report.Warnings = append(report.Warnings, warnings...)

		if current == BackendAES && actual == BackendAES {
			// Auto could not reach the keyring and the server already uses
			// AES. Keep the existing ciphertext and ID rather than rewriting
			// the same credential for no benefit. A legacy v1 file was
			// upgraded above.
			continue
		}

		raw.Servers[target] = record
		changed = true
		if actual == BackendKeyring {
			stagedKeyring = append(stagedKeyring, record.ID)
		}
		if current == BackendKeyring && actual != BackendKeyring {
			supersededKeyring = append(supersededKeyring, disk.ID)
		}
	}

	if !changed {
		report.Backends = backendMap(raw)
		return report, nil
	}
	raw.Version = configVersion2
	if err := writeDiskConfig(s.path, raw); err != nil {
		return fail(err)
	}

	// The new config is committed, so old keyring entries are no longer
	// reachable. Cleanup is best-effort and reported without undoing success.
	for _, id := range supersededKeyring {
		if err := s.deleteKeyringRecord(id); err != nil {
			report.Warnings = append(report.Warnings,
				"config: a superseded keyring entry could not be deleted after migration")
		}
	}
	report.Backends = backendMap(raw)
	return report, nil
}
