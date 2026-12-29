package config

import (
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"
)

const appName = "jms"

// DefaultPath returns the platformdirs-compatible config path. Linux, macOS,
// and Windows are supported.
func DefaultPath() (string, error) {
	if runtime.GOOS == "windows" {
		// The Windows default comes from APPDATA; the home directory is not
		// needed.
		return defaultPathFor(runtime.GOOS, "", os.Getenv)
	}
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
			return path.Join(xdg, appName, "config.yaml"), nil
		}
		if goos == "darwin" {
			return path.Join(home, "Library", "Application Support", appName, "config.yaml"), nil
		}
		return path.Join(home, ".config", appName, "config.yaml"), nil
	case "windows":
		// Windows uses the roaming application-data directory.
		// XDG_CONFIG_HOME is a Unix convention and is intentionally ignored.
		appData := strings.TrimSpace(getenv("APPDATA"))
		if appData == "" {
			return "", fmt.Errorf("config: locate Windows application data directory: APPDATA is not set")
		}
		return windowsJoin(appData, appName, "config.yaml"), nil
	default:
		return "", fmt.Errorf("config: unsupported operating system %q", goos)
	}
}

// windowsJoin joins Windows path elements with backslashes regardless of the
// host that runs the tests. It normalizes forward slashes and redundant
// trailing separators while preserving UNC prefixes and drive roots.
func windowsJoin(base string, elem ...string) string {
	base = strings.ReplaceAll(base, "/", `\`)
	base = strings.TrimRight(base, `\`)
	for _, e := range elem {
		e = strings.Trim(e, `\/`)
		if e == "" {
			continue
		}
		base += `\` + e
	}
	return base
}
