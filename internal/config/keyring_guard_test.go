package config

import (
	"runtime"
	"testing"
)

func TestKeyringIntegrationGuard(t *testing.T) {
	if keyringIntegrationSupported("windows") {
		t.Fatal("real OS keyring integration must skip on Windows")
	}
	if !keyringIntegrationSupported("darwin") || !keyringIntegrationSupported("linux") {
		t.Fatal("real OS keyring integration must stay enabled on macOS and Linux")
	}
	if runtime.GOOS != "windows" && !keyringIntegrationSupported(runtime.GOOS) {
		t.Fatalf("real OS keyring integration is not supported on current host %s", runtime.GOOS)
	}
}
