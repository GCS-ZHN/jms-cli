package config

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestSystemKeyringOptional exercises the real operating-system keyring. It is
// opt-in so ordinary CI never touches a developer's login keychain/Secret
// Service. Every run uses a unique service name and removes its own entry.
func TestSystemKeyringOptional(t *testing.T) {
	if os.Getenv("JMS_TEST_KEYRING") != "1" {
		t.Skip("set JMS_TEST_KEYRING=1 to exercise the real system keyring")
	}
	service := fmt.Sprintf("jms-cli-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	keyring := &systemKeyring{service: service}
	account := "acceptance-probe"
	const want = "jms-keyring-roundtrip-not-a-real-secret"
	t.Cleanup(func() { _ = keyring.Delete(account) })

	if err := keyring.Set(account, want); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, err := keyring.Get(account)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got != want {
		t.Fatal("round-tripped secret differs")
	}
	if err := keyring.Delete(account); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := keyring.Get(account); err != ErrSecretNotFound {
		t.Fatalf("get after delete = %v, want ErrSecretNotFound", err)
	}
}
