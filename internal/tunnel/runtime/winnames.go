package runtime

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Windows named-pipe naming helpers. These functions are platform-independent
// so their format and validation rules can be unit tested on any host, even
// though only the Windows endpoint implementation creates pipes.
const (
	// windowsPipePrefix is the local named-pipe namespace prefix for owner
	// control pipes. Remote pipe paths (\\server\pipe\...) are never accepted.
	windowsPipePrefix = `\\.\pipe\jms-tunnel-`
	// windowsReadinessPipePrefix is the prefix for the parent-created readiness
	// pipe used during daemon startup.
	windowsReadinessPipePrefix = `\\.\pipe\jms-tunnel-ready-`
	// windowsPipeNameMax is the documented maximum named-pipe name length.
	windowsPipeNameMax = 256
)

// isHexString reports whether s is a non-empty lowercase hexadecimal string.
func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isUNCPath reports whether path is a UNC or Windows device path. Both the
// backslash form (\server\share, \\.\pipe\x) and the forward-slash spelling
// (//server/share) are rejected. Separators are normalized so the check has the
// same meaning on every host and can be unit tested anywhere.
func isUNCPath(path string) bool {
	normalized := strings.ReplaceAll(path, "/", `\`)
	return strings.HasPrefix(normalized, `\\`)
}

// tunnelPipeName builds an unpredictable per-owner pipe name from a random
// nonce. The global pipe namespace exposes no target identity; the handshake
// still compares the complete target key. nonce must be at least 16 random
// bytes.
func tunnelPipeName(nonce []byte) (string, error) {
	if len(nonce) < 16 {
		return "", errors.New("pipe nonce must be at least 16 bytes")
	}
	name := windowsPipePrefix + hex.EncodeToString(nonce)
	if err := validateTunnelPipeName(name); err != nil {
		return "", err
	}
	return name, nil
}

// validateTunnelPipeName checks that name is a local jms tunnel pipe with the
// exact generated shape, so a corrupted or foreign endpoint descriptor can
// never make the client connect to another local pipe or a remote SMB pipe.
func validateTunnelPipeName(name string) error {
	if len(name) > windowsPipeNameMax {
		return errors.New("pipe name exceeds the Windows named-pipe length limit")
	}
	rest, ok := strings.CutPrefix(name, windowsPipePrefix)
	if !ok {
		return errors.New("not a local jms tunnel pipe name")
	}
	// rest is exactly 32 hex characters (128 random bits).
	if len(rest) != 32 || !isHexString(rest) {
		return errors.New("malformed jms tunnel pipe name")
	}
	return nil
}

// readinessPipeName builds the parent-side readiness pipe name from a random
// nonce. At least 16 random bytes are required.
func readinessPipeName(nonce []byte) (string, error) {
	if len(nonce) < 16 {
		return "", errors.New("readiness pipe nonce must be at least 16 bytes")
	}
	name := windowsReadinessPipePrefix + hex.EncodeToString(nonce)
	if err := validateReadinessPipeName(name); err != nil {
		return "", err
	}
	return name, nil
}

// validateReadinessPipeName checks that name is a local jms readiness pipe.
func validateReadinessPipeName(name string) error {
	if len(name) > windowsPipeNameMax {
		return errors.New("readiness pipe name exceeds the Windows named-pipe length limit")
	}
	rest, ok := strings.CutPrefix(name, windowsReadinessPipePrefix)
	if !ok {
		return errors.New("not a local jms readiness pipe name")
	}
	if !isHexString(rest) {
		return errors.New("malformed jms readiness pipe name")
	}
	return nil
}

// windowsEndpointNames derives the endpoint descriptor file and the lock file
// for a target key. Unlike the Unix socket names, Windows has no small path
// limit, so the full 64-hex target key is used and short-prefix collisions are
// impossible.
func windowsEndpointNames(targetKey string) (endpointName, lockName string, err error) {
	if len(targetKey) != 64 || !isHexString(targetKey) {
		return "", "", fmt.Errorf("target key must be 64 hexadecimal characters, got %d", len(targetKey))
	}
	return "t-" + targetKey + ".pipe", "t-" + targetKey + ".lock", nil
}

// endpointTargetKeyFromName extracts the full target key from an endpoint
// descriptor base name ("t-<64 hex>.pipe").
func endpointTargetKeyFromName(base string) (string, error) {
	rest, ok := strings.CutPrefix(base, "t-")
	if !ok {
		return "", errors.New("not a jms tunnel endpoint name")
	}
	key, ok := strings.CutSuffix(rest, ".pipe")
	if !ok || len(key) != 64 || !isHexString(key) {
		return "", errors.New("malformed jms tunnel endpoint name")
	}
	return key, nil
}
