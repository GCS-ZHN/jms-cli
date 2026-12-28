package jumpserver

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
)

// TestReadAuditPageUsesAuthenticatedNewestFirstGet verifies the read-only
// audit method: allowlisted endpoint, authenticated GET (Bearer + CSRF),
// display=1 and newest-first ordering by the endpoint's time field, and the
// decoded page fields.
func TestReadAuditPageUsesAuthenticatedNewestFirstGet(t *testing.T) {
	var paths []string
	handler := func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		paths = append(paths, r.URL.Path)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if got := rec.header.Get("Authorization"); got != "Bearer "+testBearer {
			t.Errorf("Authorization = %q, want Bearer test token", got)
		}
		if got := rec.header.Get("X-CSRFToken"); got != testCSRF {
			t.Errorf("X-CSRFToken = %q, want test CSRF token", got)
		}
		if got := rec.header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := rec.query.Get("display"); got != "1" {
			t.Errorf("display = %q, want 1", got)
		}
		switch r.URL.Path {
		case AuditSessionsPath:
			if got := rec.query.Get("order"); got != "-date_start" {
				t.Errorf("order = %q, want -date_start", got)
			}
			if got := rec.query.Get("limit"); got != "2" {
				t.Errorf("limit = %q, want 2", got)
			}
			if got := rec.query.Get("offset"); got != "4" {
				t.Errorf("offset = %q, want 4", got)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"results": []any{
					map[string]any{"id": "s2", "date_start": "2026-12-27T10:00:00+08:00"},
					map[string]any{"id": "s1", "date_start": "2026-12-27T09:00:00+08:00"},
				},
				"count": 5,
				"next":  "https://example.invalid/next",
			})
		case AuditLoginsPath:
			if got := rec.query.Get("order"); got != "-datetime" {
				t.Errorf("order = %q, want -datetime", got)
			}
			if got := rec.query.Get("limit"); got != "100" {
				t.Errorf("limit = %q, want 100", got)
			}
			if got := rec.query.Get("offset"); got != "0" {
				t.Errorf("offset = %q, want 0", got)
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"results": []any{},
				"count":   0,
				"next":    nil,
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
	_, sess := loginWithServer(t, "", handler)
	reader, ok := sess.(AuditReader)
	if !ok {
		t.Fatal("session does not implement AuditReader")
	}

	sessionsPage, err := reader.ReadAuditPage(context.Background(), AuditSessions, 2, 4)
	if err != nil {
		t.Fatalf("ReadAuditPage(sessions): %v", err)
	}
	if sessionsPage.Count != 5 {
		t.Errorf("sessions count = %d, want 5", sessionsPage.Count)
	}
	if !sessionsPage.Next {
		t.Error("sessions next = false, want true for a next URL")
	}
	if len(sessionsPage.Results) != 2 {
		t.Fatalf("sessions results = %d, want 2", len(sessionsPage.Results))
	}
	first, _ := sessionsPage.Results[0].(map[string]any)
	if first["id"] != "s2" {
		t.Errorf("first session id = %v, want s2", first["id"])
	}

	loginsPage, err := reader.ReadAuditPage(context.Background(), AuditLogins, 100, 0)
	if err != nil {
		t.Fatalf("ReadAuditPage(logins): %v", err)
	}
	if loginsPage.Count != 0 || loginsPage.Next || len(loginsPage.Results) != 0 {
		t.Errorf("logins page = %+v, want empty exhausted page", loginsPage)
	}
	wantPaths := []string{AuditSessionsPath, AuditLoginsPath}
	if len(paths) != len(wantPaths) || paths[0] != wantPaths[0] || paths[1] != wantPaths[1] {
		t.Errorf("audit request paths = %v, want %v", paths, wantPaths)
	}
}

// TestReadAuditPageRejectsInvalidRequestsBeforeNetwork verifies argument
// validation happens before any audit request is issued.
func TestReadAuditPageRejectsInvalidRequestsBeforeNetwork(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	reader := sess.(AuditReader)
	cases := []struct {
		name       string
		collection AuditCollection
		limit      int
		offset     int
		want       string
	}{
		{name: "unknown_collection", collection: AuditCollection("bogus"), limit: 10, want: "unknown audit collection"},
		{name: "zero_limit", collection: AuditSessions, limit: 0, want: "page size"},
		{name: "negative_limit", collection: AuditSessions, limit: -1, want: "page size"},
		{name: "large_limit", collection: AuditSessions, limit: 1001, want: "page size"},
		{name: "negative_offset", collection: AuditLogins, limit: 10, offset: -1, want: "offset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reader.ReadAuditPage(context.Background(), tc.collection, tc.limit, tc.offset)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadAuditPage error = %v, want substring %q", err, tc.want)
			}
			if errors.Is(err, ErrAPI) || errors.Is(err, ErrAuth) {
				t.Errorf("argument validation error must not classify as API/auth: %v", err)
			}
		})
	}
	for _, rec := range f.records() {
		if rec.path == AuditSessionsPath || rec.path == AuditLoginsPath {
			t.Errorf("invalid audit request reached %s", rec.path)
		}
	}
}

// TestReadAuditPageInvalidPayload verifies that malformed audit payloads are
// rejected as redacted *APIError values instead of being silently treated as
// an empty page.
func TestReadAuditPageInvalidPayload(t *testing.T) {
	const sessionsPath = AuditSessionsPath
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "non_object_array", body: `[]`, want: "Invalid audit response from " + sessionsPath + "."},
		{name: "non_object_string", body: `"nope"`, want: "Invalid audit response from " + sessionsPath + "."},
		{name: "null_payload", body: `null`, want: "Invalid audit response from " + sessionsPath + "."},
		{name: "missing_results", body: `{"count": 0}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "null_results", body: `{"results": null, "count": 0}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "object_results", body: `{"results": {}, "count": 0}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "missing_count", body: `{"results": []}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "string_count", body: `{"results": [], "count": "3"}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "negative_count", body: `{"results": [], "count": -1}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "fractional_count", body: `{"results": [], "count": 1.5}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "bool_count", body: `{"results": [], "count": true}`, want: "Invalid audit pagination from " + sessionsPath + "."},
		{name: "null_count", body: `{"results": [], "count": null}`, want: "Invalid audit pagination from " + sessionsPath + "."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			})
			reader := sess.(AuditReader)
			_, err := reader.ReadAuditPage(context.Background(), AuditSessions, 10, 0)
			apiErr := assertAPIError(t, err, http.StatusOK, tc.want)
			if got := apiErr.Message; got != tc.want {
				t.Errorf("error message = %q, want exactly %q (rejected payload must not be echoed)", got, tc.want)
			}
		})
	}

	t.Run("invalid_json", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{not json`)
		})
		reader := sess.(AuditReader)
		_, err := reader.ReadAuditPage(context.Background(), AuditSessions, 10, 0)
		assertAPIError(t, err, http.StatusOK, "invalid JSON response")
	})

	t.Run("valid_empty_page", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			writeJSON(w, http.StatusOK, map[string]any{"results": []any{}, "count": 0, "next": nil})
		})
		reader := sess.(AuditReader)
		page, err := reader.ReadAuditPage(context.Background(), AuditSessions, 10, 0)
		if err != nil {
			t.Fatalf("ReadAuditPage: %v", err)
		}
		if len(page.Results) != 0 || page.Count != 0 || page.Next {
			t.Errorf("page = %+v, want empty exhausted page", page)
		}
	})
}

// TestReadAuditPageErrorRedaction verifies server bodies echoed by API and
// auth errors cannot leak credentials or session material.
func TestReadAuditPageErrorRedaction(t *testing.T) {
	secrets := []string{testPassword, testBearer, testSessionID, testCSRF}

	t.Run("forbidden_api_error", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"detail":"denied password=`+testPassword+
				` bearer=`+testBearer+` session=`+testSessionID+` csrf=`+testCSRF+`"}`)
		})
		reader := sess.(AuditReader)
		_, err := reader.ReadAuditPage(context.Background(), AuditLogins, 10, 0)
		apiErr := assertAPIError(t, err, http.StatusForbidden, "API GET "+AuditLoginsPath)
		if strings.Contains(apiErr.Message, "[REDACTED]") == false {
			t.Errorf("error message has no redaction marker: %q", apiErr.Message)
		}
		for _, secret := range secrets {
			if strings.Contains(apiErr.Message, secret) {
				t.Errorf("error leaks secret %q: %s", secret, apiErr.Message)
			}
		}
	})

	t.Run("unauthorized_auth_error", func(t *testing.T) {
		_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `unauthorized token=`+testBearer+` password=`+testPassword)
		})
		reader := sess.(AuditReader)
		_, err := reader.ReadAuditPage(context.Background(), AuditSessions, 10, 0)
		assertAuthError(t, err, http.StatusUnauthorized, "unauthorized (HTTP 401)")
		for _, secret := range secrets[:2] {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("auth error leaks secret %q: %s", secret, err.Error())
			}
		}
	})
}

// TestAuditCountValidation covers the count field validator directly.
func TestAuditCountValidation(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  int
		ok    bool
	}{
		{name: "zero", value: float64(0), want: 0, ok: true},
		{name: "positive", value: float64(42), want: 42, ok: true},
		{name: "int", value: 7, want: 7, ok: true},
		{name: "negative", value: float64(-1), ok: false},
		{name: "fractional", value: float64(1.5), ok: false},
		{name: "nan", value: math.NaN(), ok: false},
		{name: "inf", value: math.Inf(1), ok: false},
		{name: "too_large", value: float64(1 << 54), ok: false},
		{name: "string", value: "3", ok: false},
		{name: "bool", value: true, ok: false},
		{name: "nil", value: nil, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := auditCount(tc.value)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Errorf("auditCount(%v) = (%d, %v), want (%d, %v)", tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestAuditTruthiness covers the next-field truthiness rules.
func TestAuditTruthiness(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  bool
	}{
		{name: "nil", value: nil, want: false},
		{name: "false", value: false, want: false},
		{name: "true", value: true, want: true},
		{name: "empty_string", value: "", want: false},
		{name: "url", value: "https://example.invalid/next", want: true},
		{name: "zero", value: float64(0), want: false},
		{name: "one", value: float64(1), want: true},
		{name: "empty_array", value: []any{}, want: false},
		{name: "nonempty_array", value: []any{"x"}, want: true},
		{name: "empty_object", value: map[string]any{}, want: false},
		{name: "nonempty_object", value: map[string]any{"next": true}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := auditTruthy(tc.value); got != tc.want {
				t.Errorf("auditTruthy(%v) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}
