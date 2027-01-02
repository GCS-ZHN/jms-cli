//go:build !windows

package update

// RunHelperFromEnvironment is a no-op outside Windows, where replacement is
// synchronous and needs no later process.
func RunHelperFromEnvironment() (bool, error) { return false, nil }

// WaitForPending is a no-op outside Windows.
func WaitForPending() error { return nil }

// TakeNotification consumes a completed update message, if any.
func TakeNotification() string { return "" }
