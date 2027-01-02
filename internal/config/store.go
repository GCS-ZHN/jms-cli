package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// SaveReport describes a successful mutation. It never contains secrets.
type SaveReport struct {
	Path     string
	Backends map[string]CredentialBackend
	Warnings []string
}

// Store owns one config file and its credential backend. Load is metadata-only;
// Resolve is the only read path that can touch the system keyring.
type Store struct {
	path    string
	keyring Keyring
}

// Open resolves path (the platform default when empty) and uses the operating
// system keyring.
func Open(path string) (*Store, error) {
	return OpenWithKeyring(path, nil)
}

// OpenWithKeyring is Open with an injectable keyring. A nil keyring selects
// the operating system keyring.
func OpenWithKeyring(path string, keyring Keyring) (*Store, error) {
	if path == "" {
		resolved, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		path = resolved
	}
	if keyring == nil {
		keyring = newSystemKeyring()
	}
	return &Store{path: path, keyring: keyring}, nil
}

// Path returns the config path this store reads and writes.
func (s *Store) Path() string { return s.path }

// Load returns server metadata without resolving or decrypting any secret.
func (s *Store) Load() (*Config, error) {
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return nil, err
	}
	return metadata(raw), nil
}

// Resolve returns the named server with plaintext credentials from the
// recorded backend. It never tries another backend when the recorded one is
// unavailable.
func (s *Store) Resolve(alias string) (Server, error) {
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return Server{}, err
	}
	return s.resolveRaw(alias, raw)
}

func (s *Store) resolveRaw(alias string, raw *diskConfig) (Server, error) {
	disk, ok := raw.Servers[alias]
	if !ok || disk == nil {
		return Server{}, fmt.Errorf("%w: %s", ErrServerNotFound, alias)
	}
	server := Server{
		Name:     alias,
		ID:       disk.ID,
		Host:     disk.Host,
		Username: disk.Username,
		Backend:  disk.CredentialBackend,
	}
	if raw.Version == configVersion1 {
		server.Backend = BackendAES
	}

	switch server.Backend {
	case BackendKeyring:
		password, err := s.keyring.Get(secretAccount(disk.ID, "password"))
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) {
				return Server{}, fmt.Errorf("config: password for server %q is missing from the system keyring", alias)
			}
			return Server{}, fmt.Errorf("config: read password for server %q from the system keyring: %w", alias, err)
		}
		if password == "" {
			return Server{}, fmt.Errorf("config: password for server %q is empty in the system keyring", alias)
		}
		otp, err := s.keyring.Get(secretAccount(disk.ID, "otp"))
		if err != nil && !errors.Is(err, ErrSecretNotFound) {
			return Server{}, fmt.Errorf("config: read OTP secret for server %q from the system keyring: %w", alias, err)
		}
		server.Password = password
		server.OTPSecret = otp
		server.HasOTPSecret = otp != ""
	case BackendAES:
		password, err := decryptSecret(disk.Password, disk.Host, disk.Username)
		if err != nil {
			return Server{}, fmt.Errorf("config: decrypt credentials for server %q: %w", alias, err)
		}
		otp, err := decryptSecret(disk.OTPSecret, disk.Host, disk.Username)
		if err != nil {
			return Server{}, fmt.Errorf("config: decrypt OTP secret for server %q: %w", alias, err)
		}
		server.Password = password
		server.OTPSecret = otp
		server.HasOTPSecret = otp != ""
	default:
		return Server{}, fmt.Errorf("config: server %q has an unsupported credential backend", alias)
	}
	return server, nil
}

// Add creates or replaces a server. Other servers are left unchanged; the
// target entry's metadata and credentials are replaced with the supplied
// values and written to the preferred backend before the config file is
// atomically replaced.
func (s *Store) Add(server Server, setDefault bool, preferred CredentialBackend) (SaveReport, error) {
	report := SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)}
	alias := server.Name
	if alias == "" {
		return report, errors.New("config: server alias must not be empty")
	}
	if server.Host == "" {
		return report, fmt.Errorf("config: server %q is missing host", alias)
	}
	if server.Username == "" {
		return report, fmt.Errorf("config: server %q is missing username", alias)
	}
	if server.Password == "" {
		return report, fmt.Errorf("config: server %q is missing password", alias)
	}
	preferred, err := normalizeWriteBackend(preferred)
	if err != nil {
		return report, err
	}

	raw, err := readDiskConfig(s.path)
	if err != nil {
		if !errors.Is(err, ErrConfigNotFound) {
			return report, err
		}
		raw = newDiskConfig()
	}

	oldDefault := raw.Default
	oldServer, hadOld := raw.Servers[alias]
	oldKeyringID := ""
	if raw.Version == configVersion2 && hadOld && oldServer != nil && oldServer.CredentialBackend == BackendKeyring {
		oldKeyringID = oldServer.ID
	}
	taken := idsInUse(raw)
	if oldKeyringID != "" {
		taken[oldKeyringID] = struct{}{}
	}
	delete(raw.Servers, alias)

	// Other legacy servers are upgraded without moving their credentials.
	if err := s.upgradeToV2(raw, taken); err != nil {
		return report, err
	}

	record, actualBackend, warnings, err := s.prepareRecord(server, preferred, taken)
	if err != nil {
		return report, err
	}
	report.Warnings = append(report.Warnings, warnings...)
	raw.Version = configVersion2
	raw.Servers[alias] = record
	if setDefault || oldDefault == "" {
		raw.Default = alias
	} else if _, ok := raw.Servers[oldDefault]; !ok {
		raw.Default = alias
	} else {
		raw.Default = oldDefault
	}

	if err := writeDiskConfig(s.path, raw); err != nil {
		cleanupErr := s.cleanupNewKeyring(record, actualBackend)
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

// Remove deletes a server from the config, then best-effort deletes its
// keyring entries. Failed keyring cleanup is reported as a warning.
func (s *Store) Remove(alias string) (SaveReport, error) {
	report := SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)}
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return report, err
	}
	server, ok := raw.Servers[alias]
	if !ok || server == nil {
		return report, fmt.Errorf("%w: %s", ErrServerNotFound, alias)
	}
	oldBackend := server.CredentialBackend
	oldID := server.ID
	if raw.Version == configVersion1 {
		oldBackend = BackendAES
	}
	delete(raw.Servers, alias)
	if raw.Default == alias {
		if len(raw.Servers) == 0 {
			raw.Default = ""
		} else {
			raw.Default = sortedAliases(raw.Servers)[0]
		}
	}
	if err := writeDiskConfig(s.path, raw); err != nil {
		return report, err
	}
	if oldBackend == BackendKeyring && oldID != "" {
		if err := s.deleteKeyringRecord(oldID); err != nil {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("config: server %q was removed, but its keyring entries could not be deleted", alias))
		}
	}
	report.Backends = backendMap(raw)
	return report, nil
}

// SetDefault changes the default alias without resolving credentials or
// changing backend storage. A legacy v1 file remains v1 here.
func (s *Store) SetDefault(alias string) (SaveReport, error) {
	report := SaveReport{Path: s.path, Backends: make(map[string]CredentialBackend)}
	raw, err := readDiskConfig(s.path)
	if err != nil {
		return report, err
	}
	if _, ok := raw.Servers[alias]; !ok {
		return report, fmt.Errorf("%w: %s", ErrServerNotFound, alias)
	}
	raw.Default = alias
	if err := writeDiskConfig(s.path, raw); err != nil {
		return report, err
	}
	report.Backends = backendMap(raw)
	return report, nil
}

// prepareRecord stages a fresh credential record under a new opaque ID. For
// keyring writes the records exist before any config points at them.
func (s *Store) prepareRecord(server Server, preferred CredentialBackend, taken map[string]struct{}) (*diskServer, CredentialBackend, []string, error) {
	id, err := freshServerID(taken)
	if err != nil {
		return nil, "", nil, err
	}
	taken[id] = struct{}{}

	if preferred == BackendAES || preferred == BackendAuto {
		if preferred == BackendAuto {
			record, warnings, keyringErr := s.tryKeyringRecord(server, id)
			if keyringErr == nil {
				return record, BackendKeyring, warnings, nil
			}
			// Auto only falls back when the keyring itself failed; a missing
			// password field would be a programming error here.
			aesRecord, err := s.aesRecord(server, id)
			if err != nil {
				return nil, "", nil, err
			}
			fallback := fmt.Sprintf("config: system keyring unavailable; server %q will use AES file encryption", server.Name)
			if len(warnings) > 0 {
				fallback += " (" + warnings[0] + ")"
			}
			return aesRecord, BackendAES, []string{fallback}, nil
		}
		aesRecord, err := s.aesRecord(server, id)
		if err != nil {
			return nil, "", nil, err
		}
		return aesRecord, BackendAES, nil, nil
	}

	record, warnings, keyringErr := s.tryKeyringRecord(server, id)
	if keyringErr != nil {
		err := fmt.Errorf("config: store credentials for server %q in the system keyring: %w", server.Name, keyringErr)
		if len(warnings) > 0 {
			err = fmt.Errorf("%w (%s)", err, strings.Join(warnings, "; "))
		}
		return nil, "", warnings, err
	}
	return record, BackendKeyring, warnings, nil
}

// tryKeyringRecord writes password (and optional OTP) into the keyring. It
// rolls back anything written before returning an error.
func (s *Store) tryKeyringRecord(server Server, id string) (*diskServer, []string, error) {
	passwordAccount := secretAccount(id, "password")
	otpAccount := secretAccount(id, "otp")
	if err := s.keyring.Set(passwordAccount, server.Password); err != nil {
		return nil, nil, err
	}
	var warnings []string
	if server.OTPSecret != "" {
		if err := s.keyring.Set(otpAccount, server.OTPSecret); err != nil {
			if cleanupErr := s.keyring.Delete(passwordAccount); cleanupErr != nil {
				warnings = append(warnings, "partial keyring cleanup failed")
			}
			return nil, warnings, err
		}
	}
	record := &diskServer{
		ID:                id,
		Host:              server.Host,
		Username:          server.Username,
		CredentialBackend: BackendKeyring,
	}
	return record, warnings, nil
}

func (s *Store) aesRecord(server Server, id string) (*diskServer, error) {
	password, err := encryptSecret(server.Password, server.Host, server.Username)
	if err != nil {
		return nil, fmt.Errorf("config: encrypt password for server %q: %w", server.Name, err)
	}
	otp, err := encryptSecret(server.OTPSecret, server.Host, server.Username)
	if err != nil {
		return nil, fmt.Errorf("config: encrypt OTP secret for server %q: %w", server.Name, err)
	}
	return &diskServer{
		ID:                id,
		Host:              server.Host,
		Username:          server.Username,
		CredentialBackend: BackendAES,
		Password:          password,
		OTPSecret:         otp,
	}, nil
}

// upgradeToV2 converts legacy entries and plaintext AES values for a write
// without moving credentials to the keyring. Real v2 AES ciphertext is left
// untouched.
func (s *Store) upgradeToV2(raw *diskConfig, taken map[string]struct{}) error {
	for _, alias := range sortedAliases(raw.Servers) {
		disk := raw.Servers[alias]
		if disk == nil {
			continue
		}
		legacy := raw.Version == configVersion1
		if legacy || disk.CredentialBackend != BackendKeyring {
			if disk.ID == "" || legacy {
				id, err := freshServerID(taken)
				if err != nil {
					return err
				}
				disk.ID = id
				taken[id] = struct{}{}
			}
			if disk.CredentialBackend == "" || legacy {
				disk.CredentialBackend = BackendAES
			}
			if !isEncrypted(disk.Password) {
				encrypted, err := encryptSecret(disk.Password, disk.Host, disk.Username)
				if err != nil {
					return fmt.Errorf("config: encrypt password for server %q: %w", alias, err)
				}
				disk.Password = encrypted
			}
			if disk.OTPSecret != "" && !isEncrypted(disk.OTPSecret) {
				encrypted, err := encryptSecret(disk.OTPSecret, disk.Host, disk.Username)
				if err != nil {
					return fmt.Errorf("config: encrypt OTP secret for server %q: %w", alias, err)
				}
				disk.OTPSecret = encrypted
			}
		}
	}
	raw.Version = configVersion2
	return nil
}

func normalizeWriteBackend(backend CredentialBackend) (CredentialBackend, error) {
	switch backend {
	case "", BackendAuto:
		return BackendAuto, nil
	case BackendKeyring, BackendAES:
		return backend, nil
	default:
		return "", fmt.Errorf("config: invalid credential backend %q", backend)
	}
}

func freshServerID(taken map[string]struct{}) (string, error) {
	for range 8 {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("config: generate server id: %w", err)
		}
		id := hex.EncodeToString(buf)
		if _, exists := taken[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("config: could not generate a unique server id")
}

func idsInUse(raw *diskConfig) map[string]struct{} {
	ids := make(map[string]struct{}, len(raw.Servers))
	for _, server := range raw.Servers {
		if server != nil && server.ID != "" {
			ids[server.ID] = struct{}{}
		}
	}
	return ids
}

func backendMap(raw *diskConfig) map[string]CredentialBackend {
	backends := make(map[string]CredentialBackend, len(raw.Servers))
	for alias, server := range raw.Servers {
		if server == nil {
			continue
		}
		backend := server.CredentialBackend
		if raw.Version == configVersion1 {
			backend = BackendAES
		}
		backends[alias] = backend
	}
	return backends
}

func (s *Store) deleteKeyringRecord(id string) error {
	var failures []error
	for _, field := range []string{"password", "otp"} {
		if err := s.keyring.Delete(secretAccount(id, field)); err != nil && !errors.Is(err, ErrSecretNotFound) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Store) cleanupNewKeyring(record *diskServer, backend CredentialBackend) error {
	if backend != BackendKeyring || record == nil {
		return nil
	}
	return s.deleteKeyringRecord(record.ID)
}
