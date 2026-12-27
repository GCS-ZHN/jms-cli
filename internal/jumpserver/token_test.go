package jumpserver

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestCreateConnectionTokenPayload(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			writeJSON(w, http.StatusOK, map[string]any{"id": "tok-id", "value": "tok-val"})
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	asset := Asset{
		ID:       "asset-uuid-1",
		Name:     "web1",
		Address:  "10.0.0.1",
		Account:  "@USER",
		Protocol: "ssh",
	}
	token, err := sess.CreateConnectionToken(context.Background(), asset, "", "")
	if err != nil {
		t.Fatalf("CreateConnectionToken: %v", err)
	}
	if token.ID != "tok-id" || token.Value != "tok-val" {
		t.Errorf("token = %+v, want {tok-id tok-val}", token)
	}

	recs := f.requestsTo(http.MethodPost, tokenPath)
	if len(recs) != 1 {
		t.Fatalf("token requests = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.path != "/api/v1/authentication/connection-token/" {
		t.Errorf("token path = %q", rec.path)
	}
	if got := rec.header.Get("Authorization"); got != "Bearer "+testBearer {
		t.Errorf("Authorization = %q, want Bearer %s", got, testBearer)
	}
	if got := rec.header.Get("X-CSRFToken"); got != testCSRF {
		t.Errorf("X-CSRFToken = %q, want %s", got, testCSRF)
	}
	if got := rec.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	payload := decodeJSON[map[string]any](t, rec.body)
	wantPayload := map[string]any{
		"asset":          "asset-uuid-1",
		"account":        "@USER",
		"protocol":       "ssh",
		"connect_method": "web_cli",
	}
	if !reflect.DeepEqual(payload, wantPayload) {
		t.Errorf("payload = %v, want %v", payload, wantPayload)
	}
	// Field order mirrors the Python reference.
	const wantRaw = `{"asset":"asset-uuid-1","account":"@USER","protocol":"ssh","connect_method":"web_cli"}`
	if got := string(rec.body); got != wantRaw {
		t.Errorf("raw payload = %s, want %s", got, wantRaw)
	}
}

func TestCreateConnectionTokenExplicitValues(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			writeJSON(w, http.StatusOK, map[string]any{"id": "tok-id", "value": "tok-val"})
			return
		}
		http.NotFound(w, r)
	})
	asset := Asset{ID: "asset-uuid-1", Account: "gcszhn"}
	cases := []struct {
		name          string
		protocol      string
		connectMethod string
		wantProtocol  string
		wantMethod    string
	}{
		{name: "sftp terminal pair", protocol: "ssh", connectMethod: "web_sftp", wantProtocol: "ssh", wantMethod: "web_sftp"},
		{name: "protocol kept unchanged", protocol: "sftp", connectMethod: "", wantProtocol: "sftp", wantMethod: "web_cli"},
		{name: "connect method kept with default protocol", protocol: "", connectMethod: "web_sftp", wantProtocol: "ssh", wantMethod: "web_sftp"},
	}
	for i, tc := range cases {
		if _, err := sess.CreateConnectionToken(context.Background(), asset, tc.protocol, tc.connectMethod); err != nil {
			t.Fatalf("%s: CreateConnectionToken: %v", tc.name, err)
		}
		recs := f.requestsTo(http.MethodPost, tokenPath)
		if len(recs) != i+1 {
			t.Fatalf("%s: token requests = %d, want %d", tc.name, len(recs), i+1)
		}
		payload := decodeJSON[map[string]any](t, recs[i].body)
		if payload["protocol"] != tc.wantProtocol {
			t.Errorf("%s: protocol = %v, want %s", tc.name, payload["protocol"], tc.wantProtocol)
		}
		if payload["connect_method"] != tc.wantMethod {
			t.Errorf("%s: connect_method = %v, want %s", tc.name, payload["connect_method"], tc.wantMethod)
		}
		if payload["account"] != "gcszhn" {
			t.Errorf("%s: account = %v, want gcszhn", tc.name, payload["account"])
		}
		if payload["asset"] != "asset-uuid-1" {
			t.Errorf("%s: asset = %v, want asset-uuid-1", tc.name, payload["asset"])
		}
	}
}

func TestCreateConnectionTokenValidation(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		t.Errorf("unexpected token request for invalid input: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	cases := []struct {
		name        string
		asset       Asset
		wantErrPart string
	}{
		{
			name:        "missing asset id",
			asset:       Asset{Account: "@USER"},
			wantErrPart: "asset is missing an id",
		},
		{
			name:        "empty account is not replaced by display name",
			asset:       Asset{ID: "asset-1", Name: "Display User", Protocol: "ssh"},
			wantErrPart: "asset account alias is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sess.CreateConnectionToken(context.Background(), tc.asset, "", "")
			var tokenErr *ConnectionTokenError
			if !errors.As(err, &tokenErr) {
				t.Fatalf("expected *ConnectionTokenError, got %T: %v", err, err)
			}
			if !errors.Is(err, ErrConnectionToken) {
				t.Errorf("errors.Is(err, ErrConnectionToken) = false")
			}
			if errors.Is(err, ErrAPI) || errors.Is(err, ErrAuth) {
				t.Errorf("validation failure must not match API/auth sentinels: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrPart)
			}
		})
	}
	if n := len(f.requestsTo(http.MethodPost, tokenPath)); n != 0 {
		t.Errorf("token requests = %d, want 0", n)
	}
}

func TestCreateConnectionToken401Wrapped(t *testing.T) {
	_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "bad token"})
			return
		}
		http.NotFound(w, r)
	})
	_, err := sess.CreateConnectionToken(context.Background(),
		Asset{ID: "asset-1", Account: "@USER"}, "", "")
	var tokenErr *ConnectionTokenError
	if !errors.As(err, &tokenErr) {
		t.Fatalf("expected *ConnectionTokenError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrConnectionToken) {
		t.Errorf("errors.Is(err, ErrConnectionToken) = false")
	}
	if !errors.Is(err, ErrAuth) {
		t.Errorf("errors.Is(err, ErrAuth) = false through ConnectionTokenError.Unwrap")
	}
	if errors.Is(err, ErrAPI) {
		t.Errorf("401 token failure must not match ErrAPI: %v", err)
	}
	if errors.Is(err, ErrMFARequired) || errors.Is(err, ErrAssetNotFound) {
		t.Errorf("unexpected classification: %v", err)
	}
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("error does not unwrap to *AuthError: %v", err)
	}
	if authErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("AuthError.StatusCode = %d, want 401", authErr.StatusCode)
	}
	if !strings.HasPrefix(err.Error(),
		"Failed to create connection token: API POST /api/v1/authentication/connection-token/ unauthorized (HTTP 401)") {
		t.Errorf("unexpected message: %q", err.Error())
	}
	assertSecretFree(t, err, testBearer, testPassword, testSessionID, testCSRF)
}

func TestCreateConnectionToken403Wrapped(t *testing.T) {
	_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "forbidden"})
			return
		}
		http.NotFound(w, r)
	})
	_, err := sess.CreateConnectionToken(context.Background(),
		Asset{ID: "asset-1", Account: "@USER"}, "", "")
	if !errors.Is(err, ErrConnectionToken) {
		t.Errorf("errors.Is(err, ErrConnectionToken) = false: %v", err)
	}
	if !errors.Is(err, ErrAPI) {
		t.Errorf("errors.Is(err, ErrAPI) = false: %v", err)
	}
	if errors.Is(err, ErrAuth) {
		t.Errorf("403 token failure must not match ErrAuth: %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error does not unwrap to *APIError: %v", err)
	}
	if apiErr.StatusCode != http.StatusForbidden {
		t.Errorf("APIError.StatusCode = %d, want 403", apiErr.StatusCode)
	}
	if !strings.HasPrefix(err.Error(),
		"Failed to create connection token: API POST /api/v1/authentication/connection-token/ failed (HTTP 403)") {
		t.Errorf("unexpected message: %q", err.Error())
	}
}

func TestCreateConnectionTokenMalformedResponses(t *testing.T) {
	cases := []struct {
		name        string
		payload     any
		emptyBody   bool
		wantAPI     bool
		wantAPIStat int
		wantParts   []string
		secretFree  []string
	}{
		{
			name:       "missing value",
			payload:    map[string]any{"id": "tok-id"},
			wantParts:  []string{"response is missing id or value"},
			secretFree: []string{"tok-id"},
		},
		{
			name:       "missing id never echoes value",
			payload:    map[string]any{"value": "super-secret-token-value"},
			wantParts:  []string{"response is missing id or value"},
			secretFree: []string{"super-secret-token-value"},
		},
		{
			name:      "non-object response",
			payload:   []any{"token"},
			wantParts: []string{"unexpected response shape (HTTP 200)"},
		},
		{
			// An empty 2xx body maps to {} (Python RESTClient returns {} for
			// not r.text), which fails token validation as missing fields.
			name:      "empty success body",
			emptyBody: true,
			wantParts: []string{"response is missing id or value"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				if r.Method == http.MethodPost && r.URL.Path == tokenPath {
					if tc.emptyBody {
						w.WriteHeader(http.StatusOK)
						return
					}
					writeJSON(w, http.StatusOK, tc.payload)
					return
				}
				http.NotFound(w, r)
			})
			_, err := sess.CreateConnectionToken(context.Background(),
				Asset{ID: "asset-1", Account: "@USER"}, "", "")
			var tokenErr *ConnectionTokenError
			if !errors.As(err, &tokenErr) {
				t.Fatalf("expected *ConnectionTokenError, got %T: %v", err, err)
			}
			if !errors.Is(err, ErrConnectionToken) {
				t.Errorf("errors.Is(err, ErrConnectionToken) = false")
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q does not contain %q", err.Error(), part)
				}
			}
			assertSecretFree(t, err, append([]string{testBearer, testPassword, testSessionID, testCSRF}, tc.secretFree...)...)
			if tc.wantAPI {
				if !errors.Is(err, ErrAPI) {
					t.Errorf("errors.Is(err, ErrAPI) = false: %v", err)
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("error does not unwrap to *APIError: %v", err)
				}
				if apiErr.StatusCode != tc.wantAPIStat {
					t.Errorf("APIError.StatusCode = %d, want %d", apiErr.StatusCode, tc.wantAPIStat)
				}
			} else if errors.Is(err, ErrAPI) || errors.Is(err, ErrAuth) {
				t.Errorf("malformed response must not match API/auth sentinels: %v", err)
			}
		})
	}
}

func TestCreateConnectionTokenErrorBodyRedacted(t *testing.T) {
	_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodPost && r.URL.Path == tokenPath {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"detail": strings.Join(
					[]string{testBearer, testPassword, testSessionID, testCSRF},
					" ",
				),
			})
			return
		}
		http.NotFound(w, r)
	})
	_, err := sess.CreateConnectionToken(context.Background(),
		Asset{ID: "asset-1", Account: "@USER"}, "", "")
	if !errors.Is(err, ErrConnectionToken) {
		t.Fatalf("expected ConnectionTokenError, got %v", err)
	}
	assertSecretFree(t, err, testBearer, testPassword, testSessionID, testCSRF)
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Errorf("expected redaction marker in %q", err.Error())
	}
}
