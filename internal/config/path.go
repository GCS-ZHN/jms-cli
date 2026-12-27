package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

const appName = "jms"

// DefaultPath returns the platformdirs-compatible config path. Only Linux and
// macOS are supported by this Go implementation.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: locate home directory: %w", err)
	}
	return defaultPathFor(runtime.GOOS, home, os.Getenv)
}

// defaultPathFor is the testable form of DefaultPath.
func defaultPathFor(goos, home string, getenv func(string) string) (string, error) {
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", appName, "config.yaml"), nil
	case "linux":
		base := getenv("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		return filepath.Join(base, appName, "config.yaml"), nil
	default:
		return "", fmt.Errorf("config: unsupported operating system %q", goos)
	}
}
