package mcp

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// redactedMarker replaces any known credential in an error message, matching
// the convention used by internal/jumpserver.
const redactedMarker = "[REDACTED]"

// secretScrubber removes credentials known to one tool call from error text.
//
// The underlying packages already produce secret-free errors. This is a second
// line of defense for the MCP surface: passwords, OTP secrets and session IDs
// resolved during the call are registered here and scrubbed from any error
// text before it is returned to the client. A scrubber belongs to a single
// tool invocation and is not shared or accessed concurrently.
type secretScrubber struct {
	// secrets is sorted longest-first so a single-pass replacement prefers the
	// longest match at any position.
	secrets []string
}

// newSecretScrubber returns an empty scrubber.
func newSecretScrubber() *secretScrubber {
	return &secretScrubber{}
}

// add registers secrets and common derived encodings. Empty strings are
// ignored.
func (s *secretScrubber) add(secrets ...string) {
	if s == nil {
		return
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		candidates := []string{secret}
		// The same secret may be echoed URL-encoded (form login) or
		// JSON-escaped (API payloads).
		if encoded := url.QueryEscape(secret); encoded != "" && encoded != secret {
			candidates = append(candidates, encoded)
		}
		if marshaled, err := json.Marshal(secret); err == nil && len(marshaled) >= 2 {
			if inner := string(marshaled[1 : len(marshaled)-1]); inner != "" && inner != secret {
				candidates = append(candidates, inner)
			}
		}
		for _, candidate := range candidates {
			if !containsString(s.secrets, candidate) {
				s.secrets = append(s.secrets, candidate)
			}
		}
	}
	sort.SliceStable(s.secrets, func(i, j int) bool {
		return len(s.secrets[i]) > len(s.secrets[j])
	})
}

// clean replaces every registered secret in text with the redaction marker.
// It never re-scans replacement text, so short secrets cannot corrupt the
// marker.
func (s *secretScrubber) clean(text string) string {
	if text == "" || s == nil || len(s.secrets) == 0 {
		return text
	}
	pairs := make([]string, 0, len(s.secrets)*2)
	for _, secret := range s.secrets {
		pairs = append(pairs, secret, redactedMarker)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// containsString reports whether list contains want.
func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
