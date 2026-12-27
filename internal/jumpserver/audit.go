package jumpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
)

// Paths of the current user's audit collections, as read by `jms stat`.
const (
	// AuditSessionsPath is the authenticated user's asset-session audit
	// endpoint, ordered by date_start.
	AuditSessionsPath = "/api/v1/terminal/my-sessions/"
	// AuditLoginsPath is the authenticated user's platform login audit
	// endpoint, ordered by datetime.
	AuditLoginsPath = "/api/v1/audits/my-login-logs/"
)

// auditMaxPageSize is the largest page `jms stat` may request.
const auditMaxPageSize = 1000

// AuditCollection identifies one user-scoped audit collection.
type AuditCollection string

const (
	// AuditSessions is the current user's asset session audit collection.
	AuditSessions AuditCollection = "sessions"
	// AuditLogins is the current user's platform login audit collection.
	AuditLogins AuditCollection = "logins"
)

// auditEndpoint maps a collection to its API path and the timestamp field
// records are ordered by.
type auditEndpoint struct {
	path      string
	timeField string
}

// auditEndpoints is the fixed allowlist of audit collections. The read-only
// audit API can never be pointed at another endpoint.
var auditEndpoints = map[AuditCollection]auditEndpoint{
	AuditSessions: {path: AuditSessionsPath, timeField: "date_start"},
	AuditLogins:   {path: AuditLoginsPath, timeField: "datetime"},
}

// AuditPage is one newest-first page from a user-scoped audit endpoint.
// Results holds the raw decoded records, which the snapshot layer validates
// and sanitizes.
type AuditPage struct {
	// Results is the decoded "results" array. Entries are normally record
	// objects; the snapshot layer validates each entry.
	Results []any
	// Count is the server-reported total number of matching records.
	Count int
	// Next reports whether the payload advertised a following page.
	Next bool
}

// AuditReader is the optional, read-only interface implemented by the
// concrete session returned by Login. It is deliberately separate from
// Session so existing Session implementations and tests keep working without
// providing audit access.
type AuditReader interface {
	// ReadAuditPage fetches one newest-first page of collection using the
	// given page limit and offset. Unknown collections and invalid limits or
	// offsets are rejected before any request is sent. Errors are
	// credential-free.
	ReadAuditPage(ctx context.Context, collection AuditCollection, limit, offset int) (AuditPage, error)
}

// ReadAuditPage fetches one page from /api/v1/terminal/my-sessions/ or
// /api/v1/audits/my-login-logs/ with the authenticated REST headers. Records
// are matched on the endpoint's audit timestamp field (date_start for
// sessions, datetime for logins) and ordered newest-first.
//
// HTTP failures keep the package's usual classification: 401 becomes
// *AuthError, any other non-2xx, non-JSON or transport failure becomes
// *APIError. Error text is redacted through the session redactor. A payload
// that is not a JSON object becomes *APIError with an "Invalid audit
// response" message; a missing/non-array results field or a missing,
// non-integer, negative or oversized count becomes *APIError with an "Invalid
// audit pagination" message. Page contents are never echoed in errors.
func (s *session) ReadAuditPage(ctx context.Context, collection AuditCollection, limit, offset int) (AuditPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	endpoint, ok := auditEndpoints[collection]
	if !ok {
		return AuditPage{}, fmt.Errorf("jumpserver: unknown audit collection %q", collection)
	}
	if limit < 1 || limit > auditMaxPageSize {
		return AuditPage{}, fmt.Errorf(
			"jumpserver: audit page size %d must be between 1 and %d", limit, auditMaxPageSize)
	}
	if offset < 0 {
		return AuditPage{}, fmt.Errorf("jumpserver: audit page offset %d must not be negative", offset)
	}

	query := url.Values{}
	query.Set("limit", strconv.Itoa(limit))
	query.Set("offset", strconv.Itoa(offset))
	query.Set("display", "1")
	query.Set("order", "-"+endpoint.timeField)

	data, status, err := s.apiCall(ctx, http.MethodGet, endpoint.path, query, nil)
	if err != nil {
		return AuditPage{}, err
	}
	payload, ok := data.(map[string]any)
	if !ok {
		return AuditPage{}, &APIError{
			Method:     http.MethodGet,
			Path:       endpoint.path,
			StatusCode: status,
			Message:    fmt.Sprintf("Invalid audit response from %s.", endpoint.path),
		}
	}
	batch, ok := payload["results"].([]any)
	if !ok {
		return AuditPage{}, &APIError{
			Method:     http.MethodGet,
			Path:       endpoint.path,
			StatusCode: status,
			Message:    fmt.Sprintf("Invalid audit pagination from %s.", endpoint.path),
		}
	}
	count, ok := auditCount(payload["count"])
	if !ok {
		return AuditPage{}, &APIError{
			Method:     http.MethodGet,
			Path:       endpoint.path,
			StatusCode: status,
			Message:    fmt.Sprintf("Invalid audit pagination from %s.", endpoint.path),
		}
	}
	return AuditPage{
		Results: batch,
		Count:   count,
		Next:    auditTruthy(payload["next"]),
	}, nil
}

// Ensure the concrete session satisfies the optional audit contract.
var _ AuditReader = (*session)(nil)

// maxAuditCount bounds a server count so it always converts to int safely.
const maxAuditCount = 1 << 53

// auditCount validates the "count" field of an audit page: a non-negative
// JSON integer (decoded as float64) that fits into an int.
func auditCount(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v != math.Trunc(v) || v > maxAuditCount {
			return 0, false
		}
		return int(v), true
	case int:
		if v < 0 {
			return 0, false
		}
		return v, true
	case int64:
		if v < 0 || v > maxAuditCount {
			return 0, false
		}
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		if err != nil || parsed < 0 || parsed > maxAuditCount {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

// auditTruthy reports whether a "next" pagination value advertises another
// page, following Python truthiness for decoded JSON values.
func auditTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case json.Number:
		if parsed, err := v.Float64(); err == nil {
			return parsed != 0
		}
		return v.String() != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}
