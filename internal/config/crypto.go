package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

const (
	// encryptionPrefix marks the legacy file-encryption format. The algorithm
	// is retained for compatibility with existing Python-written configs.
	encryptionPrefix = "enc:v1:"
	// kdfIterations matches the Python reference's PBKDF2 work factor.
	kdfIterations = 200_000
	keyLength     = 32
	nonceLength   = 12
)

// deriveKey derives the AES-256 key from host and username exactly as the
// Python reference does. These inputs are public metadata, so this protects
// against casual disclosure only; keyring storage is the preferred backend.
func deriveKey(host, username string) []byte {
	password := []byte(host + "|" + username)
	salt := []byte("jms-credential-v1:" + host + ":" + username)
	return pbkdf2.Key(password, salt, kdfIterations, keyLength, sha256.New)
}

// encryptSecret encrypts a non-empty secret into the enc:v1 format.
func encryptSecret(plaintext, host, username string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	block, err := aes.NewCipher(deriveKey(host, username))
	if err != nil {
		return "", fmt.Errorf("config: initialize AES: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("config: initialize AES-GCM: %w", err)
	}
	nonce := make([]byte, nonceLength)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("config: generate nonce: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, []byte(plaintext), nil)
	payload := append(nonce, ciphertext...)
	return encryptionPrefix + base64.StdEncoding.EncodeToString(payload), nil
}

// decryptSecret decrypts an enc:v1 value. Plaintext is returned unchanged for
// compatibility with old config files. Error text never includes the value.
func decryptSecret(value, host, username string) (string, error) {
	if value == "" || !strings.HasPrefix(value, encryptionPrefix) {
		return value, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, encryptionPrefix))
	if err != nil {
		return "", errors.New("config: encrypted credential is not valid base64")
	}
	// AES-GCM adds a 16-byte authentication tag after the nonce.
	if len(raw) < nonceLength+16 {
		return "", errors.New("config: encrypted credential is truncated")
	}
	block, err := aes.NewCipher(deriveKey(host, username))
	if err != nil {
		return "", fmt.Errorf("config: initialize AES: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("config: initialize AES-GCM: %w", err)
	}
	plaintext, err := gcm.Open(nil, raw[:nonceLength], raw[nonceLength:], nil)
	if err != nil {
		return "", errors.New("config: credential decryption failed")
	}
	return string(plaintext), nil
}

func isEncrypted(value string) bool {
	return strings.HasPrefix(value, encryptionPrefix)
}
