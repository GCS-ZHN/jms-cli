package config

import (
	"errors"
	"fmt"

	"github.com/zalando/go-keyring"
)

// KeyringService is the fixed service name used for production credentials.
// Account names are opaque server IDs plus a field suffix.
const KeyringService = "jms-cli"

// Keyring is the small part of the operating-system keyring this package uses.
// It is injectable so failure and fallback paths can be tested without
// touching a real keychain.
type Keyring interface {
	Set(account, secret string) error
	Get(account string) (string, error)
	Delete(account string) error
}

type systemKeyring struct {
	service string
}

func newSystemKeyring() Keyring {
	return &systemKeyring{service: KeyringService}
}

func (k *systemKeyring) Set(account, secret string) error {
	return keyring.Set(k.service, account, secret)
}

func (k *systemKeyring) Get(account string) (string, error) {
	value, err := keyring.Get(k.service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrSecretNotFound
	}
	return value, err
}

func (k *systemKeyring) Delete(account string) error {
	err := keyring.Delete(k.service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

func secretAccount(serverID, field string) string {
	return serverID + ":" + field
}

func safeKeyringError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("system keyring access failed: %w", err)
}
