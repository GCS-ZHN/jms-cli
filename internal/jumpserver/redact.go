package jumpserver

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"
)

const (
	// redactedMarker replaces any known credential in error text.
	redactedMarker = "[REDACTED]"
	// snippetLimit bounds response-body excerpts embedded in errors, matching
	// the Python reference's 200-character slices.
	snippetLimit = 200
	// errorTextLimit bounds transport error text embedded in errors.
	errorTextLimit = 500
)

// redactor removes known credentials from arbitrary text before it is
// embedded in an error message. It is populated only during Login (single
// goroutine) and is read-only afterwards, so sessions can share it across
// concurrent API calls.
type redactor struct {
	mu sync.RWMutex
	// secrets is kept sorted longest-first so a single-pass replacement
	// prefers the longest match at any position.
	secrets []string
}

// newRedactor returns a redactor that hides the given secrets.
func newRedactor(secrets ...string) *redactor {
	r := &redactor{}
	for _, secret := range secrets {
		r.add(secret)
	}
	return r
}

// add registers a secret and common derived encodings of it. It must not be
// called concurrently with sanitize/snippet.
func (r *redactor) add(secret string) {
	if r == nil || secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	candidates := []string{secret}
	// The same secret may be echoed URL-encoded (forms) or JSON-escaped.
	if encoded := url.QueryEscape(secret); encoded != "" && encoded != secret {
		candidates = append(candidates, encoded)
	}
	if marshaled, err := json.Marshal(secret); err == nil && len(marshaled) >= 2 {
		inner := string(marshaled[1 : len(marshaled)-1])
		if inner != "" && inner != secret {
			candidates = append(candidates, inner)
		}
	}
	for _, candidate := range candidates {
		if containsString(r.secrets, candidate) {
			continue
		}
		r.secrets = append(r.secrets, candidate)
	}
	sort.SliceStable(r.secrets, func(i, j int) bool {
		return len(r.secrets[i]) > len(r.secrets[j])
	})
}

// sanitize replaces every known secret in s with the redaction marker.
func (r *redactor) sanitize(s string) string {
	if s == "" || r == nil {
		return s
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.secrets) == 0 {
		return s
	}
	pairs := make([]string, 0, len(r.secrets)*2)
	for _, secret := range r.secrets {
		pairs = append(pairs, secret, redactedMarker)
	}
	// strings.Replacer performs a single left-to-right pass and never
	// re-scans replacement text, so short secrets cannot corrupt the marker.
	return strings.NewReplacer(pairs...).Replace(s)
}

// snippet sanitizes raw and truncates it to limit runes. Sanitization happens
// before truncation so a secret straddling the cutoff is still removed.
func (r *redactor) snippet(raw []byte, limit int) string {
	return truncateRunes(r.sanitize(string(raw)), limit)
}

// truncateRunes returns at most limit runes of s.
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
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
