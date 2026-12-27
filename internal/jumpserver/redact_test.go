package jumpserver

import (
	"errors"
	"strings"
	"testing"
)

func TestRedactorSanitizesRawEncodedAndJSONForms(t *testing.T) {
	r := newRedactor("hunter2", `p"w`)
	input := `password=hunter2&x=p%22w json={"p":"p\"w"} raw=p"w`
	out := r.sanitize(input)
	for _, secret := range []string{"hunter2", "p%22w", `p\"w`, `p"w`} {
		if strings.Contains(out, secret) {
			t.Errorf("sanitized text still contains %q: %q", secret, out)
		}
	}
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected redaction marker in %q", out)
	}
}

func TestRedactorLongestSecretFirstAndMarkerStable(t *testing.T) {
	r := newRedactor("A", "AB")
	// A short secret ("A") is a substring of the replacement marker; the
	// single-pass replacer must not corrupt it.
	if got, want := r.sanitize("AB A"), redactedMarker+" "+redactedMarker; got != want {
		t.Errorf("sanitize = %q, want %q", got, want)
	}
}

func TestRedactorEmptyAndNil(t *testing.T) {
	r := newRedactor("", "secret")
	if got := r.sanitize(""); got != "" {
		t.Errorf("sanitize empty = %q", got)
	}
	if got := r.sanitize("nothing here"); got != "nothing here" {
		t.Errorf("sanitize untouched = %q", got)
	}
	var nilRedactor *redactor
	if got := nilRedactor.sanitize("secret"); got != "secret" {
		t.Errorf("nil redactor sanitize = %q", got)
	}
	empty := newRedactor()
	if got := empty.sanitize("secret"); got != "secret" {
		t.Errorf("empty redactor sanitize = %q", got)
	}
}

func TestSnippetSanitizesBeforeTruncating(t *testing.T) {
	const secret = "secret-token"
	r := newRedactor(secret)
	raw := []byte(strings.Repeat("x", 195) + secret + "tail")
	out := r.snippet(raw, snippetLimit)
	if strings.Contains(out, "secret") {
		t.Errorf("snippet leaks secret across truncation boundary: %q", out)
	}
	if len([]rune(out)) != snippetLimit {
		t.Errorf("snippet length = %d runes, want %d", len([]rune(out)), snippetLimit)
	}
	if !strings.HasPrefix(out, strings.Repeat("x", 195)+"[RED") {
		t.Errorf("unexpected sanitized snippet prefix: %q", out[:min(len(out), 210)])
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("héllo", 2); got != "hé" {
		t.Errorf("truncateRunes = %q, want %q", got, "hé")
	}
	if got := truncateRunes("héllo", 10); got != "héllo" {
		t.Errorf("truncateRunes short = %q", got)
	}
	if got := truncateRunes("héllo", 0); got != "" {
		t.Errorf("truncateRunes zero = %q", got)
	}
}

func TestErrorClassificationHelpers(t *testing.T) {
	authErr := &AuthError{Op: "API login", StatusCode: 400, Message: "API login failed: bad"}
	if !errors.Is(authErr, ErrAuth) || errors.Is(authErr, ErrAPI) {
		t.Errorf("AuthError classification wrong: ErrAuth=%v ErrAPI=%v",
			errors.Is(authErr, ErrAuth), errors.Is(authErr, ErrAPI))
	}

	mfaErr := &MFARequiredError{Message: "MFA required"}
	if !errors.Is(mfaErr, ErrMFARequired) {
		t.Error("MFARequiredError must match ErrMFARequired")
	}
	if !errors.Is(mfaErr, ErrAuth) {
		t.Error("MFARequiredError must also match ErrAuth (Python subclass relationship)")
	}
	if errors.Is(mfaErr, ErrAPI) {
		t.Error("MFARequiredError must not match ErrAPI")
	}

	apiErr := &APIError{Method: "GET", Path: "/x/", StatusCode: 500, Message: "API GET /x/ failed"}
	if !errors.Is(apiErr, ErrAPI) || errors.Is(apiErr, ErrAuth) {
		t.Errorf("APIError classification wrong: ErrAPI=%v ErrAuth=%v",
			errors.Is(apiErr, ErrAPI), errors.Is(apiErr, ErrAuth))
	}
	var asAPI *APIError
	if !errors.As(apiErr, &asAPI) || asAPI.StatusCode != 500 {
		t.Error("errors.As did not recover *APIError")
	}

	notFound := &AssetNotFoundError{Name: "ghost"}
	if !errors.Is(notFound, ErrAssetNotFound) || errors.Is(notFound, ErrAuth) {
		t.Error("AssetNotFoundError classification wrong")
	}

	wrapped := &ConnectionTokenError{Message: "Failed to create connection token: x", Err: apiErr}
	if !errors.Is(wrapped, ErrConnectionToken) || !errors.Is(wrapped, ErrAPI) {
		t.Error("ConnectionTokenError must match ErrConnectionToken and unwrap to ErrAPI")
	}
	if errors.Is(wrapped, ErrAuth) {
		t.Error("ConnectionTokenError wrapping APIError must not match ErrAuth")
	}
	var viaWrap *APIError
	if !errors.As(wrapped, &viaWrap) || viaWrap != apiErr {
		t.Error("errors.As did not recover wrapped *APIError")
	}
}
