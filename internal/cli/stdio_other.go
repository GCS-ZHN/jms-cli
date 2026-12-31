//go:build !windows

package cli

// checkStandardStreams has no portable equivalent outside Windows; the
// Windows-specific invalid-handle case does not apply.
func checkStandardStreams() error { return nil }

// explainStandardStreamError is a no-op outside Windows.
func explainStandardStreamError(err error) error { return err }
