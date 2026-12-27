//go:build !linux && !darwin

package e2e

import (
	"errors"
	"os"
)

func openPTY() (*os.File, *os.File, error) {
	return nil, nil, errors.New("interactive PTY tests are only implemented on linux and darwin")
}
