package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	case "darwin", "linux":
		// platformdirs' current XDG mixin honors XDG_CONFIG_HOME on macOS too.
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
			return filepath.Join(xdg, appName, "config.yaml"), nil
		}
		if goos == "darwin" {
			return filepath.Join(home, "Library", "Application Support", appName, "config.yaml"), nil
		}
		return filepath.Join(home, ".config", appName, "config.yaml"), nil
	case "windows":
		appData := strings.TrimSpace(getenv("APPDATA"))
		if appData == "" {
			return "", fmt.Errorf("config: locate Windows application data directory: APPDATA is not set")
		}
		return filepath.Join(appData, appName, "config.yaml"), nil
	default:
		return "", fmt.Errorf("config: unsupported operating system %q", goos)
	}
}
