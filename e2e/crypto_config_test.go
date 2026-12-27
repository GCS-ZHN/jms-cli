package e2e

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/pbkdf2"
)

// This file contains an INDEPENDENT implementation of the v1 AES-256-GCM
// credential format (matching src/jms/config/crypto.py) and a generic reader
// for config YAML, so the harness can verify encrypted configs written by the
// CLI without trusting the CLI's own code.

const encPrefix = "enc:v1:"

func deriveV1Key(host, username string) []byte {
	salt := "jms-credential-v1:" + host + ":" + username
	return pbkdf2.Key([]byte(host+"|"+username), []byte(salt), 200_000, 32, sha256.New)
}

func encryptV1(t *testing.T, plaintext, host, username string) string {
	t.Helper()
	if plaintext == "" {
		return ""
	}
	block, err := aes.NewCipher(deriveV1Key(host, username))
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("nonce: %v", err)
	}
	ct := gcm.Seal(nil, nonce, []byte(plaintext), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(append(nonce, ct...))
}

func decryptV1(t *testing.T, value, host, username string) (string, error) {
	t.Helper()
	if !strings.HasPrefix(value, encPrefix) {
		return value, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, encPrefix))
	if err != nil {
		return "", fmt.Errorf("base64: %w", err)
	}
	block, err := aes.NewCipher(deriveV1Key(host, username))
	if err != nil {
		return "", fmt.Errorf("aes: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("gcm: %w", err)
	}
	if len(raw) < gcm.NonceSize() {
		return "", fmt.Errorf("ciphertext too short")
	}
	pt, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	return string(pt), nil
}

// parsedConfig is a flexible view of a config.yaml (v1 or v2).
type parsedConfig struct {
	Version any                     `yaml:"version"`
	Default string                  `yaml:"default"`
	Servers map[string]parsedServer `yaml:"servers"`
}

type parsedServer struct {
	ID                string `yaml:"id"`
	Host              string `yaml:"host"`
	Username          string `yaml:"username"`
	CredentialBackend string `yaml:"credential_backend"`
	Password          string `yaml:"password"`
	OTPSecret         string `yaml:"otp_secret"`
}

func parseConfigFile(t *testing.T, path string) parsedConfig {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config %s: %v", path, err)
	}
	return parseConfigText(t, string(data))
}

func parseConfigText(t *testing.T, data string) parsedConfig {
	t.Helper()
	var cfg parsedConfig
	if err := yaml.Unmarshal([]byte(data), &cfg); err != nil {
		t.Fatalf("parse config YAML: %v\n%s", err, data)
	}
	return cfg
}

func versionMajor(v any) string {
	s := strings.TrimSpace(fmt.Sprint(v))
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	return s
}
