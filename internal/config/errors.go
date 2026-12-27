package config

import "errors"

var (
	// ErrConfigNotFound means no configuration file exists at the resolved path.
	ErrConfigNotFound = errors.New("config file not found")
	// ErrServerNotFound means the requested server alias is not configured.
	ErrServerNotFound = errors.New("server not found")
	// ErrSecretNotFound means the recorded backend has no password entry.
	ErrSecretNotFound = errors.New("secret not found")
)
