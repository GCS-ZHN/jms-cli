package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	configVersion1 schemaVersion = "1.0"
	configVersion2 schemaVersion = "2.0"
)

// schemaVersion accepts both JSON/YAML numbers and quoted strings for the
// on-disk version and always writes a numeric 1.0 or 2.0 scalar.
type schemaVersion string

func parseSchemaVersion(value string) (schemaVersion, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return configVersion1, nil
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return "", fmt.Errorf("config: invalid schema version %q", value)
	}
	switch number {
	case 1:
		return configVersion1, nil
	case 2:
		return configVersion2, nil
	default:
		return "", fmt.Errorf("config: unsupported schema version %q", value)
	}
}

func (v *schemaVersion) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("config: version must be a scalar")
	}
	parsed, err := parseSchemaVersion(node.Value)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}

func (v schemaVersion) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: string(v)}, nil
}

type diskServer struct {
	ID                string            `yaml:"id,omitempty"`
	Host              string            `yaml:"host"`
	Username          string            `yaml:"username"`
	CredentialBackend CredentialBackend `yaml:"credential_backend,omitempty"`
	Password          string            `yaml:"password,omitempty"`
	OTPSecret         string            `yaml:"otp_secret,omitempty"`
}

type diskConfig struct {
	Version schemaVersion          `yaml:"version"`
	Default string                 `yaml:"default,omitempty"`
	Servers map[string]*diskServer `yaml:"servers"`
}

func newDiskConfig() *diskConfig {
	return &diskConfig{Version: configVersion2, Servers: make(map[string]*diskServer)}
}

func cloneDiskConfig(in *diskConfig) *diskConfig {
	out := &diskConfig{Version: in.Version, Default: in.Default, Servers: make(map[string]*diskServer, len(in.Servers))}
	for alias, server := range in.Servers {
		if server == nil {
			out.Servers[alias] = nil
			continue
		}
		copied := *server
		out.Servers[alias] = &copied
	}
	return out
}

func parseDiskConfig(data []byte) (*diskConfig, error) {
	var raw diskConfig
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config: invalid YAML: %w", err)
	}
	if raw.Version == "" {
		raw.Version = configVersion1
	}
	if raw.Servers == nil {
		raw.Servers = make(map[string]*diskServer)
	}
	if err := validateDiskConfig(&raw); err != nil {
		return nil, err
	}
	return &raw, nil
}

func validateDiskConfig(raw *diskConfig) error {
	if raw == nil {
		return errors.New("config: empty configuration")
	}
	if raw.Version != configVersion1 && raw.Version != configVersion2 {
		return fmt.Errorf("config: unsupported schema version %q", raw.Version)
	}
	if raw.Default != "" {
		if _, ok := raw.Servers[raw.Default]; !ok {
			return fmt.Errorf("config: default server %q does not exist", raw.Default)
		}
	}
	ids := make(map[string]string, len(raw.Servers))
	for alias, server := range raw.Servers {
		if strings.TrimSpace(alias) == "" {
			return errors.New("config: server alias must not be empty")
		}
		if server == nil {
			return fmt.Errorf("config: server %q has no configuration", alias)
		}
		if server.Host == "" {
			return fmt.Errorf("config: server %q is missing host", alias)
		}
		if server.Username == "" {
			return fmt.Errorf("config: server %q is missing username", alias)
		}
		switch raw.Version {
		case configVersion1:
			if server.Password == "" {
				return fmt.Errorf("config: server %q is missing password", alias)
			}
		case configVersion2:
			if err := validateServerID(server.ID); err != nil {
				return fmt.Errorf("config: server %q: %w", alias, err)
			}
			if previous, exists := ids[server.ID]; exists {
				return fmt.Errorf("config: servers %q and %q share the same id", previous, alias)
			}
			ids[server.ID] = alias
			switch server.CredentialBackend {
			case BackendKeyring:
				if server.Password != "" || server.OTPSecret != "" {
					return fmt.Errorf("config: server %q stores credentials both in keyring and inline", alias)
				}
			case BackendAES:
				if server.Password == "" {
					return fmt.Errorf("config: server %q is missing password", alias)
				}
			default:
				return fmt.Errorf("config: server %q has invalid credential backend %q", alias, server.CredentialBackend)
			}
		}
	}
	return nil
}

func validateServerID(id string) error {
	if id == "" {
		return errors.New("missing server id")
	}
	if len(id) > 128 {
		return errors.New("server id is too long")
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return errors.New("server id contains unsupported characters")
	}
	return nil
}

func readDiskConfig(path string) (*diskConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrConfigNotFound, path)
		}
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	raw, err := parseDiskConfig(data)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func writeDiskConfig(path string, raw *diskConfig) error {
	if err := validateDiskConfig(raw); err != nil {
		return err
	}
	data, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("config: encode YAML: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("config: create directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("config: set temporary file permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("config: write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("config: sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: close temporary file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("config: replace config: %w", err)
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// metadata projects the disk representation without resolving any secret or
// touching the system keyring.
func metadata(raw *diskConfig) *Config {
	cfg := &Config{
		Version: string(raw.Version),
		Default: raw.Default,
		Servers: make(map[string]Server, len(raw.Servers)),
	}
	for alias, disk := range raw.Servers {
		if disk == nil {
			continue
		}
		backend := disk.CredentialBackend
		hasOTP := disk.OTPSecret != ""
		if raw.Version == configVersion1 {
			backend = BackendAES
		}
		cfg.Servers[alias] = Server{
			Name:         alias,
			ID:           disk.ID,
			Host:         disk.Host,
			Username:     disk.Username,
			Backend:      backend,
			HasOTPSecret: hasOTP,
		}
	}
	return cfg
}

func sortedAliases(servers map[string]*diskServer) []string {
	aliases := make([]string, 0, len(servers))
	for alias := range servers {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}
