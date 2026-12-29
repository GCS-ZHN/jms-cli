//go:build windows

package cli

// runHiddenDaemon is unavailable on Windows: no tunnel owner runtime is
// compiled into this platform's CLI.
func runHiddenDaemon([]string, Deps) (handled bool, code int) {
	return false, ExitOK
}
