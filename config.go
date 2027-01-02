// Configuration and credential storage.
//
// jms stores servers in a single YAML file. An empty path passed to OpenStore
// selects the platform default: $XDG_CONFIG_HOME/jms/config.yaml when
// XDG_CONFIG_HOME is set, otherwise ~/Library/Application Support/jms/config.yaml
// on macOS and ~/.config/jms/config.yaml on Linux. Only Linux and macOS are
// supported. There is no discovery of ./config.yaml and no .env support.
//
// # Schema
//
// The current on-disk schema version is 2.0. Each server has an opaque random
// id (unrelated to its alias and host), a host, a username and a credential
// backend:
//
//   - BackendKeyring stores the password and optional OTP secret in the
//     operating system keyring under the fixed service "jms-cli"
//     (KeyringService), as accounts "<id>:password" and "<id>:otp". The YAML
//     contains metadata only.
//   - BackendAES stores AES-256-GCM ciphertext in the YAML with the legacy
//     "enc:v1:" prefix. The key is derived with PBKDF2-HMAC-SHA256 (200000
//     iterations) from the server's host and username. These inputs are public
//     metadata, so this protects against casual disclosure only; prefer the
//     keyring. The file is written atomically with mode 0600.
//   - BackendAuto is a write-time preference only. Add and Migrate prefer the
//     keyring and fall back to AES when the keyring is unavailable, reporting
//     the fallback in SaveReport.Warnings. It is never persisted. BackendKeyring
//     never falls back: if the keyring cannot store a secret the mutation
//     fails and the file is left unchanged.
//
// Legacy version 1.0 files (plaintext or enc:v1 values, no server ids) are
// readable. Add, Update and Migrate upgrade a legacy file to 2.0; SetDefault
// and Remove leave its schema version unchanged (a 1.0 file stays 1.0). Store.Migrate("",
// BackendAES) explicitly migrates a whole legacy file without touching the
// keyring. Note that a 2.0 keyring file cannot be read by the legacy Python
// implementation, so this is not a freely reversible upgrade.
//
// # Secret handling
//
// Load is lazy: it reads YAML metadata only and never accesses the keyring or
// decrypts a secret. Resolve is the only read path that retrieves or decrypts
// credentials, and it strictly uses the backend recorded for that server; it
// never falls back to another backend when the recorded one is unavailable.
// Mutations write new credentials under fresh server ids before atomically
// replacing the file, and only delete superseded keyring entries after the new
// config is committed. Keyring cleanup failures are reported as warnings
// rather than undoing a successful change. Error messages never contain
// secrets.

package jms

import "github.com/GCS-ZHN/jms-cli/internal/config"

// KeyringService is the fixed keyring service name used for production
// credentials. Account names are an opaque server id plus ":password" or
// ":otp".
const KeyringService = config.KeyringService

// CredentialBackend identifies where a server's secrets are stored.
type CredentialBackend string

const (
	// BackendAuto is a write-time preference, never a persisted backend. It
	// asks the store to prefer the system keyring and fall back to AES file
	// encryption when the keyring is unavailable.
	BackendAuto CredentialBackend = CredentialBackend(config.BackendAuto)
	// BackendKeyring stores secrets in the operating system keyring.
	BackendKeyring CredentialBackend = CredentialBackend(config.BackendKeyring)
	// BackendAES stores enc:v1 ciphertext in the YAML file.
	BackendAES CredentialBackend = CredentialBackend(config.BackendAES)
)

func (b CredentialBackend) toInternal() config.CredentialBackend {
	return config.CredentialBackend(b)
}

func credentialBackendFromInternal(b config.CredentialBackend) CredentialBackend {
	return CredentialBackend(b)
}

// ServerConfig is one JumpServer configuration entry.
//
// Password and OTPSecret are populated only by Store.Resolve and by callers
// passing credentials to Store.Add or Login. Server metadata returned by
// Load leaves both empty; use HasOTPSecret to tell whether a server has an OTP
// secret configured without resolving it.
type ServerConfig struct {
	// Name is the server alias. It identifies the entry in AppConfig.Servers
	// and is the name Store.Add uses for the server it creates or replaces.
	Name string
	// ID is the opaque random server id used for keyring account names. It is
	// empty for entries loaded from a legacy 1.0 file.
	ID string
	// Host is the JumpServer IP/domain, or a full http(s):// URL.
	Host string
	// Username is the JumpServer login name.
	Username string
	// Password is the plaintext password. It is only populated by Resolve and
	// is required when adding a server.
	Password string
	// OTPSecret is the optional plaintext TOTP secret used for automatic MFA.
	// It is only populated by Resolve.
	OTPSecret string
	// Backend is the credential backend recorded for the server.
	Backend CredentialBackend
	// HasOTPSecret reports whether an OTP secret is present in data that can
	// be read without touching the keyring: it is accurate for AES-backed
	// servers. For keyring-backed servers lazy metadata cannot know whether an
	// OTP entry exists, so Load leaves it false; Resolve sets it accurately
	// after reading the recorded backend.
	HasOTPSecret bool
}

// BaseURL derives the HTTP(S) base URL from Host. A host that already starts
// with http:// or https:// is returned without trailing slashes; any other
// host gets https:// prepended.
func (s ServerConfig) BaseURL() string {
	return s.toInternal().BaseURL()
}

func (s ServerConfig) toInternal() config.Server {
	return config.Server{
		Name:         s.Name,
		ID:           s.ID,
		Host:         s.Host,
		Username:     s.Username,
		Password:     s.Password,
		OTPSecret:    s.OTPSecret,
		Backend:      s.Backend.toInternal(),
		HasOTPSecret: s.HasOTPSecret,
	}
}

func serverConfigFromInternal(s config.Server) ServerConfig {
	return ServerConfig{
		Name:         s.Name,
		ID:           s.ID,
		Host:         s.Host,
		Username:     s.Username,
		Password:     s.Password,
		OTPSecret:    s.OTPSecret,
		Backend:      credentialBackendFromInternal(s.Backend),
		HasOTPSecret: s.HasOTPSecret,
	}
}

// AppConfig is the resolved metadata view of a configuration file. Servers are
// keyed by alias. Values never contain passwords or OTP secrets.
type AppConfig struct {
	// Version is the on-disk schema version, for example "2.0" or "1.0".
	Version string
	// Default is the default server alias, or empty when none is configured.
	Default string
	// Servers maps server alias to server metadata.
	Servers map[string]ServerConfig
}

func appConfigFromInternal(c *config.Config) *AppConfig {
	if c == nil {
		return nil
	}
	out := &AppConfig{
		Version: c.Version,
		Default: c.Default,
		Servers: make(map[string]ServerConfig, len(c.Servers)),
	}
	for alias, server := range c.Servers {
		out.Servers[alias] = serverConfigFromInternal(server)
	}
	return out
}

// SaveReport describes a successful configuration mutation. It never contains
// secrets.
type SaveReport struct {
	// Path is the configuration file that was written.
	Path string
	// Backends maps every server alias in the resulting file to its credential
	// backend.
	Backends map[string]CredentialBackend
	// Warnings lists non-fatal problems, for example a keyring fallback to AES
	// or a keyring entry that could not be cleaned up after a committed change.
	Warnings []string
}

func saveReportFromInternal(r config.SaveReport) SaveReport {
	backends := make(map[string]CredentialBackend, len(r.Backends))
	for alias, backend := range r.Backends {
		backends[alias] = credentialBackendFromInternal(backend)
	}
	return SaveReport{
		Path:     r.Path,
		Backends: backends,
		Warnings: append([]string(nil), r.Warnings...),
	}
}

// Keyring is the small part of an operating-system credential store that a
// Store uses. The default implementation wraps the system keyring. Custom
// implementations can be injected with OpenStoreWithKeyring, for example an
// in-memory store for tests or an alternative secret manager.
//
// Get must return ErrSecretNotFound when the account has no entry. Account
// names are opaque to callers: production stores use "<id>:password" and
// "<id>:otp", but a custom implementation should treat them as opaque strings.
type Keyring interface {
	// Set stores secret under account, replacing any existing value.
	Set(account, secret string) error
	// Get returns the secret for account, or ErrSecretNotFound when absent.
	Get(account string) (string, error)
	// Delete removes account. Deleting a missing account is not an error.
	Delete(account string) error
}

// Store owns one configuration file and its credential backend. Each method
// reads the file and, for mutations, replaces it atomically, but a Store
// performs no in-process or cross-process locking: concurrent mutations of the
// same file (from several goroutines or processes) can overwrite each other.
// Serialize mutations in the caller when that matters.
type Store struct {
	inner *config.Store
}

// OpenStore resolves path (empty selects the platform default) and prepares a
// Store backed by the operating system keyring. Opening does not read the
// file, create directories or access the keyring; those happen on later
// calls. Load never accesses the keyring; Resolve and mutations that read or
// write keyring-backed credentials do.
func OpenStore(path string) (*Store, error) {
	inner, err := config.Open(path)
	if err != nil {
		return nil, err
	}
	return &Store{inner: inner}, nil
}

// OpenStoreWithKeyring is OpenStore with an injectable credential store. A nil
// keyring selects the operating system keyring, exactly like OpenStore. Pass a
// non-nil Keyring (for example an in-memory fake) to keep tests away from the
// production keychain.
func OpenStoreWithKeyring(path string, keyring Keyring) (*Store, error) {
	var inner *config.Store
	var err error
	if keyring == nil {
		inner, err = config.Open(path)
	} else {
		inner, err = config.OpenWithKeyring(path, keyring)
	}
	if err != nil {
		return nil, err
	}
	return &Store{inner: inner}, nil
}

// LoadConfig opens a Store for path (empty selects the platform default) using
// the system keyring and returns its metadata via Load. It never accesses the
// keyring. It is shorthand for OpenStore followed by Load.
func LoadConfig(path string) (*AppConfig, error) {
	store, err := OpenStore(path)
	if err != nil {
		return nil, err
	}
	return store.Load()
}

// Path returns the configuration file path this store reads and writes.
func (s *Store) Path() string {
	return s.inner.Path()
}

// Load returns server metadata without resolving or decrypting any secret and
// without touching the keyring. Password and OTPSecret are empty in the
// returned servers. Because it never contacts the keyring, HasOTPSecret is
// false for keyring-backed servers; Resolve reports it accurately. A missing
// file returns an error matching ErrConfigNotFound.
func (s *Store) Load() (*AppConfig, error) {
	cfg, err := s.inner.Load()
	if err != nil {
		return nil, err
	}
	return appConfigFromInternal(cfg), nil
}

// Resolve returns the named server with plaintext credentials from the
// recorded backend. It never tries another backend when the recorded one is
// unavailable. A missing alias returns ErrServerNotFound; a missing or
// unreadable keyring entry, a decryption failure or an unsupported backend
// returns a classified error.
func (s *Store) Resolve(alias string) (ServerConfig, error) {
	server, err := s.inner.Resolve(alias)
	if err != nil {
		return ServerConfig{}, err
	}
	return serverConfigFromInternal(server), nil
}

// Add creates or replaces a server. server.Name is the alias and must not be
// empty; server.Host, server.Username and server.Password are required.
//
// Other servers are left unchanged; the target entry's metadata and
// credentials are replaced with the supplied values. The target's credentials
// are written to preferred (BackendAuto, BackendKeyring or BackendAES; empty
// means BackendAuto) before the config file is atomically replaced. BackendAuto
// prefers the keyring and falls back to AES with a warning; BackendKeyring
// fails without changing the file when the keyring cannot store a secret.
// Use Update to change an existing alias in place.
//
// The first server added becomes the default. With setDefault true the new
// server becomes the default; otherwise the existing default is kept unless it
// no longer exists. Add upgrades a legacy 1.0 configuration file to 2.0.
func (s *Store) Add(server ServerConfig, setDefault bool, preferred CredentialBackend) (SaveReport, error) {
	report, err := s.inner.Add(server.toInternal(), setDefault, preferred.toInternal())
	return saveReportFromInternal(report), err
}

// ServerUpdate describes the fields of an existing server to change. Empty
// string fields keep the current value. ClearOTPSecret removes the stored OTP
// secret and cannot be combined with a non-empty OTPSecret.
type ServerUpdate struct {
	// Host is the replacement JumpServer host; empty keeps the current host.
	Host string
	// Username is the replacement login name; empty keeps the current one.
	Username string
	// Password is a new plaintext password; empty keeps the current password.
	Password string
	// OTPSecret is a new plaintext TOTP secret; empty keeps the current one.
	OTPSecret string
	// ClearOTPSecret removes a configured OTP secret so later logins ask for
	// a manual MFA code. It cannot be combined with a non-empty OTPSecret.
	ClearOTPSecret bool
}

func (u ServerUpdate) toInternal() config.ServerUpdate {
	return config.ServerUpdate{
		Host:           u.Host,
		Username:       u.Username,
		Password:       u.Password,
		OTPSecret:      u.OTPSecret,
		ClearOTPSecret: u.ClearOTPSecret,
	}
}

// Update changes fields of an existing server in place. Empty fields in update
// keep their current value; ClearOTPSecret removes the stored OTP secret. The
// alias, default selection and recorded credential backend are preserved, and
// a legacy 1.0 configuration file is upgraded to 2.0 (an AES entry stays AES;
// use Migrate to move backends and SetDefault to change the default).
//
// Only credentials that the update keeps are resolved from the recorded
// backend, so a keyring server whose old password entry is missing can be
// recovered by supplying a new password. Kept AES secrets are decrypted with
// the old metadata and re-encrypted when host or username changes. The
// resulting credentials are staged under a fresh server id before the file is
// atomically replaced; superseded keyring entries are deleted only after
// commit, with cleanup failures reported as warnings. Any failure leaves the
// old configuration and its credentials intact.
//
// A missing alias returns ErrServerNotFound and a missing config file returns
// ErrConfigNotFound. Supplying both OTPSecret and ClearOTPSecret is an error.
func (s *Store) Update(alias string, update ServerUpdate) (SaveReport, error) {
	report, err := s.inner.Update(alias, update.toInternal())
	return saveReportFromInternal(report), err
}

// Remove deletes the named server from the config and then best-effort deletes
// its keyring entries. Failed keyring cleanup is reported as a warning, not an
// error. If the removed server was the default, the default becomes the
// alphabetically first remaining alias, or empty when no servers remain. A
// missing alias returns ErrServerNotFound. Remove leaves the schema version
// unchanged: a legacy 1.0 file stays 1.0.
func (s *Store) Remove(alias string) (SaveReport, error) {
	report, err := s.inner.Remove(alias)
	return saveReportFromInternal(report), err
}

// SetDefault changes the default server alias without resolving credentials or
// changing backend storage. A legacy 1.0 file remains 1.0. A missing alias
// returns ErrServerNotFound.
func (s *Store) SetDefault(alias string) (SaveReport, error) {
	report, err := s.inner.SetDefault(alias)
	return saveReportFromInternal(report), err
}

// Migrate moves stored credentials to preferred (BackendAuto, BackendKeyring
// or BackendAES; empty means BackendAuto) for one server, or for every server
// when alias is empty. BackendAuto prefers the system keyring and falls back
// to AES; legacy AES entries already in the file can be promoted without a
// separate export step.
//
// Target credentials are resolved and staged under fresh server ids before the
// file changes. A failure leaves the old config and its credentials untouched;
// only after a successful atomic write are superseded keyring entries deleted,
// with cleanup failures reported as warnings. A missing alias returns
// ErrServerNotFound. Migrate upgrades a legacy 1.0 configuration file to 2.0.
func (s *Store) Migrate(alias string, preferred CredentialBackend) (SaveReport, error) {
	report, err := s.inner.Migrate(alias, preferred.toInternal())
	return saveReportFromInternal(report), err
}
