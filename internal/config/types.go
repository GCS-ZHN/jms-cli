// Package config owns the on-disk configuration, platform paths and
// credential backends. Secrets are resolved lazily through a Store.
package config

import "strings"

// CredentialBackend identifies where a server's secrets are stored.
type CredentialBackend string

const (
	// BackendAuto is a write-time preference, never a persisted backend.
	// It asks the store to prefer the system keyring and fall back to AES.
	BackendAuto CredentialBackend = "auto"
	// BackendKeyring stores secrets in the operating system keyring.
	BackendKeyring CredentialBackend = "keyring"
	// BackendAES stores enc:v1 ciphertext in the YAML file.
	BackendAES CredentialBackend = "aes"
)

// Server is one JumpServer configuration entry. Password and OTPSecret are
// populated only by Store.Resolve; metadata-only loads leave them empty.
type Server struct {
	Name         string
	ID           string
	Host         string
	Username     string
	Password     string
	OTPSecret    string
	Backend      CredentialBackend
	HasOTPSecret bool
}

// Config is the resolved view of a configuration file.
type Config struct {
	Version string
	Default string
	Servers map[string]Server
}

// BaseURL derives the HTTP(S) base URL from Host.
func (s Server) BaseURL() string {
	host := strings.TrimRight(s.Host, "/")
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return host
	}
	return "https://" + host
}
