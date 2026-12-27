// Package stat takes one-time, time-bounded snapshots of the current user's
// JumpServer audit records: asset sessions from /api/v1/terminal/my-sessions/
// and platform logins from /api/v1/audits/my-login-logs/.
//
// A snapshot is complete by construction or it is an error: pagination is
// walked newest-first with overlap-based deduplication and drift, overlap and
// budget checks, and any incomplete page chain fails instead of reporting
// zeroes. Records are sanitized against a fixed field whitelist before they
// are summarized or serialized.
package stat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

const (
	// DefaultTimezone is the timezone used for offset-free dates and
	// datetimes and for a snapshot collected without an explicit capture time.
	DefaultTimezone = "Asia/Shanghai"
	// DefaultPageSize is the default maximum number of records per page.
	DefaultPageSize = 1000
	// MaxPageSize is the largest accepted page size.
	MaxPageSize = 1000
	// DefaultMaxPages is the default per-endpoint page budget.
	DefaultMaxPages = 20
	// MaxPages is the largest accepted per-endpoint page budget.
	MaxPages = 10000

	// schemaVersion is the version of the JSON snapshot schema.
	schemaVersion = 1
	// scopeCurrentUser is the only snapshot scope: the authenticated user.
	scopeCurrentUser = "current_user"
	// pageOverlapLimit caps the number of records re-requested from the
	// previous page for deduplication and drift/overlap checks.
	pageOverlapLimit = 50
)

// ErrSnapshot is matched (via errors.Is) by every *Error reported by this
// package.
var ErrSnapshot = errors.New("stat: audit snapshot failed")

// Error reports that audit data cannot establish a complete snapshot of the
// requested window, or that the snapshot bounds or pagination settings are
// invalid. Messages never contain credentials.
type Error struct {
	// Message is the human-readable, credential-free explanation.
	Message string
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil || e.Message == "" {
		return ErrSnapshot.Error()
	}
	return e.Message
}

// Is reports whether target is ErrSnapshot.
func (e *Error) Is(target error) bool { return target == ErrSnapshot }

// snapshotErrorf builds an *Error with a formatted message.
func snapshotErrorf(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...)}
}

// ServerInfo identifies the server and account a snapshot belongs to. The
// CLI fills it from the resolved configuration.
type ServerInfo struct {
	// Alias is the configured server alias.
	Alias string `json:"alias"`
	// Host is the configured server host, exactly as stored in the config.
	Host string `json:"host"`
	// Username is the configured JumpServer username.
	Username string `json:"username"`
}

// Record is one sanitized audit record. Only whitelisted fields with scalar
// values (or display-enum objects with scalar "value"/"label") are retained.
type Record map[string]any

// Snapshot is a complete, sanitized, account-scoped audit snapshot for the
// half-open window [Since, Until). Its JSON shape is versioned by
// SchemaVersion.
type Snapshot struct {
	// SchemaVersion is the snapshot JSON schema version (currently 1).
	SchemaVersion int `json:"schema_version"`
	// Server identifies the server and account whose audits were read.
	Server ServerInfo `json:"server"`
	// SnapshotAt is when the upper bound was captured, before authentication.
	SnapshotAt string `json:"snapshot_at"`
	// Since is the inclusive window start.
	Since string `json:"since"`
	// Until is the exclusive window end.
	Until string `json:"until"`
	// Scope is always "current_user": only the authenticated account's audits
	// are read.
	Scope string `json:"scope"`
	// Sessions are the unique sanitized asset-session records in the window,
	// ordered oldest-first by date_start and then id.
	Sessions []Record `json:"sessions"`
	// Logins are the unique sanitized platform-login records in the window,
	// ordered oldest-first by datetime and then id.
	Logins []Record `json:"logins"`
	// Queries records how each endpoint's pagination completed.
	Queries []QueryEvidence `json:"queries"`
	// Summary holds the per-collection counts.
	Summary Summary `json:"summary"`
}

// CollectionSummary counts the unique sanitized records of one collection.
type CollectionSummary struct {
	// Total is the number of unique records in the window.
	Total int `json:"total"`
	// ByType counts records by type label (missing types count as "unknown").
	ByType map[string]int `json:"by_type"`
	// Successful counts records whose status is literally true.
	Successful int `json:"successful"`
	// Failed counts records whose status is literally false.
	Failed int `json:"failed"`
	// UnknownStatus counts records whose status is neither true nor false;
	// unknown statuses are preserved, never coerced to failed.
	UnknownStatus int `json:"unknown_status"`
	// Unfinished counts records whose is_finished is literally false.
	Unfinished int `json:"unfinished"`
	// ByAsset counts records by asset label with any parenthesized detail
	// removed.
	ByAsset map[string]int `json:"by_asset"`
	// ByIP counts records by remote_addr (or ip when remote_addr is absent).
	ByIP map[string]int `json:"by_ip"`
}

// Summary holds the summaries for both audit collections.
type Summary struct {
	// Sessions summarizes the asset-session records.
	Sessions CollectionSummary `json:"sessions"`
	// Logins summarizes the platform-login records.
	Logins CollectionSummary `json:"logins"`
}

// PageEvidence records one fetched page and its deduplication result.
type PageEvidence struct {
	// Offset is the offset requested for this page.
	Offset int `json:"offset"`
	// Returned is the number of records the page contained.
	Returned int `json:"returned"`
	// HistoricalCount is the server-reported count for the endpoint while
	// this page was fetched.
	HistoricalCount int `json:"historical_count"`
	// DuplicateIDs is how many records on this page were already seen in the
	// window and were deduplicated.
	DuplicateIDs int `json:"duplicate_ids"`
	// Oldest is the oldest record timestamp on the page, or nil for an empty
	// page.
	Oldest *string `json:"oldest"`
}

// QueryEvidence records how pagination completed for one audit endpoint.
type QueryEvidence struct {
	// Path is the audit endpoint that was read.
	Path string `json:"path"`
	// BoundaryComplete is always true for a returned snapshot: pagination
	// either crossed Since or exhausted the endpoint.
	BoundaryComplete bool `json:"boundary_complete"`
	// Completion is "crossed_since" when a page reached a record older than
	// Since, or "exhausted" when the reported count was reached.
	Completion string `json:"completion"`
	// Pages lists the evidence for each fetched page, in fetch order.
	Pages []PageEvidence `json:"pages"`
}

// Options configures one snapshot collection. Zero values select the CLI
// defaults.
type Options struct {
	// PageSize is the maximum number of records requested per page. Zero
	// selects DefaultPageSize; otherwise it must be 1..MaxPageSize.
	PageSize int
	// MaxPages is the per-endpoint page budget. Zero selects
	// DefaultMaxPages; otherwise it must be 1..MaxPages.
	MaxPages int
	// SnapshotAt is the upper bound capture time. Zero selects the current
	// time in the default timezone (Asia/Shanghai). The CLI always passes a
	// captured time needed to exclude the command's own authentication.
	SnapshotAt time.Time
}

// ValidateBounds checks the user-facing window rule begin < end <= captured
// and returns an *Error with the CLI-facing message when it is violated.
func ValidateBounds(begin, end, captured time.Time) error {
	if !begin.Before(end) || end.After(captured) {
		return &Error{Message: "Use since < until <= current time."}
	}
	return nil
}

// endpoint describes one user-scoped audit collection as consumed by the
// snapshot layer.
type endpoint struct {
	collection jumpserver.AuditCollection
	path       string
	timeField  string
}

// auditEndpoints is the fixed collection order used for both fetching and
// snapshot evidence: sessions first, then logins.
var auditEndpoints = []endpoint{
	{collection: jumpserver.AuditSessions, path: jumpserver.AuditSessionsPath, timeField: "date_start"},
	{collection: jumpserver.AuditLogins, path: jumpserver.AuditLoginsPath, timeField: "datetime"},
}

// CollectSnapshot reads both user-scoped audit endpoints to form a complete
// snapshot of [begin, end).
//
// begin is inclusive and end is exclusive. end must not be later than the
// capture time; SnapshotAt (or now when zero) is the capture time that is
// recorded and used as the upper bound proof, and the caller is expected to
// capture it before authenticating so the command's own login is excluded.
//
// Pagination is newest-first and complete: pages overlap by
// min(50, pageSize/2) records. Each page is validated for size, record shape,
// timestamp order, historical-count drift, lost overlap and `next`
// availability; a page chain that cannot be verified is an error, never an
// empty/zero summary. Records are deduplicated by id, filtered to
// [begin, end), sanitized to the field whitelist and sorted oldest-first.
//
// Errors from the reader (authentication, API or transport failures) are
// returned as-is. Invalid settings produce an *Error "Invalid audit
// pagination settings."; invalid bounds produce an *Error. Incomplete or
// contradictory audit data produces an *Error matching ErrSnapshot.
func CollectSnapshot(ctx context.Context, reader jumpserver.AuditReader, server ServerInfo, begin, end time.Time, opts Options) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if reader == nil {
		return nil, errors.New("stat: audit reader is not available")
	}

	captured := opts.SnapshotAt
	if captured.IsZero() {
		captured = time.Now().In(defaultLocation())
	}
	// Python's datetime has microsecond precision; normalize so comparisons
	// and formatted output are stable for Go's nanosecond clock.
	begin = begin.Truncate(time.Microsecond)
	end = end.Truncate(time.Microsecond)
	captured = captured.Truncate(time.Microsecond)
	if !begin.Before(end) || end.After(captured) {
		return nil, &Error{Message: "Use timezone-aware bounds with since < until <= current time."}
	}

	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = DefaultPageSize
	}
	maxPages := opts.MaxPages
	if maxPages == 0 {
		maxPages = DefaultMaxPages
	}
	if pageSize < 1 || pageSize > MaxPageSize || maxPages < 1 || maxPages > MaxPages {
		return nil, &Error{Message: "Invalid audit pagination settings."}
	}
	pageOverlap := pageOverlapLimit
	if half := pageSize / 2; half < pageOverlap {
		pageOverlap = half
	}

	sessions, sessionsQuery, err := fetchCollection(ctx, reader, auditEndpoints[0], begin, end, pageSize, pageOverlap, maxPages)
	if err != nil {
		return nil, err
	}
	logins, loginsQuery, err := fetchCollection(ctx, reader, auditEndpoints[1], begin, end, pageSize, pageOverlap, maxPages)
	if err != nil {
		return nil, err
	}

	return &Snapshot{
		SchemaVersion: schemaVersion,
		Server:        server,
		SnapshotAt:    FormatTimestamp(captured),
		Since:         FormatTimestamp(begin),
		Until:         FormatTimestamp(end),
		Scope:         scopeCurrentUser,
		Sessions:      sessions,
		Logins:        logins,
		Queries:       []QueryEvidence{sessionsQuery, loginsQuery},
		Summary: Summary{
			Sessions: describe(sessions),
			Logins:   describe(logins),
		},
	}, nil
}

// fetchCollection walks one endpoint newest-first until it crosses begin or
// exhausts the server-reported count. It mirrors the Python reference's
// completeness checks and returns error instead of partial data.
func fetchCollection(
	ctx context.Context,
	reader jumpserver.AuditReader,
	ep endpoint,
	begin, end time.Time,
	pageSize, pageOverlap, maxPages int,
) ([]Record, QueryEvidence, error) {
	rows := make(map[string]Record)
	whenByID := make(map[string]time.Time)
	pages := make([]PageEvidence, 0, 2)
	var previousIDs map[string]struct{}
	firstCount := -1
	offset := 0

	for page := 0; page < maxPages; page++ {
		auditPage, err := reader.ReadAuditPage(ctx, ep.collection, pageSize, offset)
		if err != nil {
			return nil, QueryEvidence{}, err
		}
		batch := auditPage.Results
		count := auditPage.Count
		if len(batch) > pageSize {
			return nil, QueryEvidence{}, snapshotErrorf("Unexpected audit page size from %s.", ep.path)
		}

		dates := make([]time.Time, 0, len(batch))
		ids := make(map[string]struct{}, len(batch))
		for _, item := range batch {
			row, ok := item.(map[string]any)
			if !ok {
				return nil, QueryEvidence{}, snapshotErrorf("Invalid audit record from %s.", ep.path)
			}
			id, ok := row["id"].(string)
			if !ok || id == "" {
				return nil, QueryEvidence{}, snapshotErrorf("Invalid audit record from %s.", ep.path)
			}
			rawTime, present := row[ep.timeField]
			if !present {
				return nil, QueryEvidence{}, snapshotErrorf("Invalid audit record from %s.", ep.path)
			}
			when, err := parseRecordTimestamp(rawTime, begin.Location())
			if err != nil {
				return nil, QueryEvidence{}, err
			}
			ids[id] = struct{}{}
			dates = append(dates, when)
		}

		// Pages must be newest-first; equal timestamps are allowed.
		for i := 1; i < len(dates); i++ {
			if dates[i].After(dates[i-1]) {
				return nil, QueryEvidence{}, snapshotErrorf("Audit pages are not newest-first: %s.", ep.path)
			}
		}

		if firstCount < 0 {
			firstCount = count
		}
		drift := count - firstCount
		if drift < 0 {
			drift = -drift
		}
		if drift > pageOverlap {
			return nil, QueryEvidence{}, snapshotErrorf("Audit pagination changed too much; retry snapshot: %s.", ep.path)
		}
		if previousIDs != nil && pageOverlap > 0 && len(batch) > 0 {
			lost := true
			for id := range ids {
				if _, ok := previousIDs[id]; ok {
					lost = false
					break
				}
			}
			if lost {
				return nil, QueryEvidence{}, snapshotErrorf("Audit pages lost their overlap; retry snapshot: %s.", ep.path)
			}
		}

		duplicates := 0
		for i, item := range batch {
			row := item.(map[string]any)
			when := dates[i]
			if when.Before(begin) || !when.Before(end) {
				continue
			}
			id := row["id"].(string)
			if _, exists := rows[id]; exists {
				duplicates++
			}
			rows[id] = safeRow(row)
			whenByID[id] = when
		}

		var oldest *string
		if len(dates) > 0 {
			formatted := FormatTimestamp(dates[len(dates)-1])
			oldest = &formatted
		}
		pages = append(pages, PageEvidence{
			Offset:          offset,
			Returned:        len(batch),
			HistoricalCount: count,
			DuplicateIDs:    duplicates,
			Oldest:          oldest,
		})

		crossed := len(dates) > 0 && dates[len(dates)-1].Before(begin)
		exhausted := offset+len(batch) >= count
		if crossed || exhausted {
			completion := "exhausted"
			if crossed {
				completion = "crossed_since"
			}
			return orderRecords(rows, whenByID), QueryEvidence{
				Path:             ep.path,
				BoundaryComplete: true,
				Completion:       completion,
				Pages:            pages,
			}, nil
		}
		if len(batch) == 0 || !auditPage.Next {
			return nil, QueryEvidence{}, snapshotErrorf("Incomplete audit pagination: %s.", ep.path)
		}

		previousIDs = ids
		step := len(batch) - pageOverlap
		if step < 1 {
			step = 1
		}
		offset += step
	}
	return nil, QueryEvidence{}, snapshotErrorf(
		"Audit page budget exceeded for %s; increase --max-pages.", ep.path)
}

// parseRecordTimestamp parses a record's audit timestamp field, which must be
// a string, in the window's location.
func parseRecordTimestamp(value any, loc *time.Location) (time.Time, error) {
	text, ok := value.(string)
	if !ok {
		return time.Time{}, invalidTimestamp()
	}
	return ParseTimestamp(text, loc)
}

// orderRecords returns the unique records ordered oldest-first by timestamp
// and then by id, matching the Python reference's final ordering.
func orderRecords(rows map[string]Record, whenByID map[string]time.Time) []Record {
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := whenByID[ids[i]], whenByID[ids[j]]
		if !left.Equal(right) {
			return left.Before(right)
		}
		return ids[i] < ids[j]
	})
	ordered := make([]Record, 0, len(ids))
	for _, id := range ids {
		ordered = append(ordered, rows[id])
	}
	return ordered
}

// recordFields is the fixed whitelist of sanitized audit record fields.
var recordFields = map[string]struct{}{
	"id":             {},
	"user":           {},
	"username":       {},
	"asset":          {},
	"asset_id":       {},
	"account":        {},
	"protocol":       {},
	"type":           {},
	"login_from":     {},
	"remote_addr":    {},
	"duration":       {},
	"is_success":     {},
	"is_finished":    {},
	"date_start":     {},
	"date_end":       {},
	"ip":             {},
	"backend":        {},
	"status":         {},
	"datetime":       {},
	"user_agent":     {},
	"reason":         {},
	"reason_display": {},
	"terminal":       {},
}

// safeRow returns a sanitized copy of row: unknown fields are dropped, scalar
// values are kept, and display-enum objects keep only scalar "value"/"label"
// members (only when a "value" key is present). All other values are dropped.
func safeRow(row map[string]any) Record {
	result := make(Record, len(row))
	for key, value := range row {
		if _, allowed := recordFields[key]; !allowed {
			continue
		}
		if isScalarValue(value) {
			result[key] = value
			continue
		}
		enum, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, hasValue := enum["value"]; !hasValue {
			continue
		}
		cleaned := make(map[string]any, 2)
		for _, field := range []string{"value", "label"} {
			item, exists := enum[field]
			if !exists {
				continue
			}
			if isScalarValue(item) {
				cleaned[field] = item
			}
		}
		result[key] = cleaned
	}
	return result
}

// isScalarValue reports whether value is a JSON scalar (or nil) that may be
// retained verbatim in a sanitized record. Integer types are accepted for
// values built by callers/tests; decoded JSON numbers arrive as float64.
func isScalarValue(value any) bool {
	switch value.(type) {
	case nil, string, bool, float64, int, int64:
		return true
	default:
		return false
	}
}

// describe counts unique sanitized records, preserving unknown statuses.
func describe(rows []Record) CollectionSummary {
	summary := CollectionSummary{
		Total:   len(rows),
		ByType:  make(map[string]int),
		ByAsset: make(map[string]int),
		ByIP:    make(map[string]int),
	}
	for _, row := range rows {
		statusValue, hasStatus := row["status"]
		if !hasStatus {
			statusValue = row["is_success"]
		}
		if status, ok := enumValue(statusValue).(bool); ok {
			if status {
				summary.Successful++
			} else {
				summary.Failed++
			}
		} else {
			summary.UnknownStatus++
		}

		if finished, ok := enumValue(row["is_finished"]).(bool); ok && !finished {
			summary.Unfinished++
		}

		summary.ByType[labelValue(row["type"])]++
		summary.ByAsset[assetLabel(row["asset"])]++
		ipValue, hasRemoteAddr := row["remote_addr"]
		if !hasRemoteAddr {
			ipValue = row["ip"]
		}
		summary.ByIP[labelValue(ipValue)]++
	}
	return summary
}

// enumValue unwraps display=1 enum objects without treating an unknown
// status as false: {"value": ...} becomes its value, other objects become
// nil, and scalars pass through.
func enumValue(value any) any {
	if enum, ok := value.(map[string]any); ok {
		return enum["value"]
	}
	return value
}

// labelValue renders a record field as a summary label: a missing/nil or
// unknown enum value becomes "unknown"; other scalars render like Python's
// str().
func labelValue(value any) string {
	value = enumValue(value)
	if value == nil {
		return "unknown"
	}
	switch v := value.(type) {
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return fmt.Sprint(v)
	}
}

// assetLabel renders an asset label with any parenthesized detail removed,
// matching the reference's split("(", 1)[0].
func assetLabel(value any) string {
	label := labelValue(value)
	if idx := strings.IndexByte(label, '('); idx >= 0 {
		return label[:idx]
	}
	return label
}

// FormatSnapshot renders a compact, account-scoped summary of a one-time
// snapshot, matching the Python reference. The final line warns that audit
// sessions are not counts of underlying SSH authentications. The returned
// string has no trailing newline.
func FormatSnapshot(snapshot *Snapshot) string {
	sessions := snapshot.Summary.Sessions
	logins := snapshot.Summary.Logins
	var b strings.Builder
	fmt.Fprintf(&b, "Account: %s @ %s (current user only)\n", safeTerminalLabel(snapshot.Server.Username), safeTerminalLabel(snapshot.Server.Host))
	fmt.Fprintf(&b, "Window: [%s, %s)\n", snapshot.Since, snapshot.Until)
	fmt.Fprintf(&b, "Asset sessions: %d (command %d, normal %d, sftp %d); unfinished %d\n",
		sessions.Total,
		sessions.ByType["command"],
		sessions.ByType["normal"],
		sessions.ByType["sftp"],
		sessions.Unfinished)
	fmt.Fprintf(&b, "Platform logins: %d (success %d, failed %d, unknown %d)\n",
		logins.Total, logins.Successful, logins.Failed, logins.UnknownStatus)
	b.WriteString("Sessions by asset:\n")
	assets := make([]string, 0, len(sessions.ByAsset))
	for asset := range sessions.ByAsset {
		assets = append(assets, asset)
	}
	sort.Strings(assets)
	for _, asset := range assets {
		fmt.Fprintf(&b, "  %s: %d\n", safeTerminalLabel(asset), sessions.ByAsset[asset])
	}
	b.WriteString("Audit sessions are not counts of underlying SSH authentications.")
	return b.String()
}

// safeTerminalLabel replaces control characters before a server-provided
// label is written to the user's terminal. JSON output already escapes them.
// Printable Unicode names remain unchanged.
func safeTerminalLabel(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '\uFFFD'
		}
		return r
	}, value)
}

// WriteJSON writes snapshot as indented JSON with a trailing newline,
// matching the Python CLI's sanitized snapshot output (two-space indent,
// non-ASCII characters preserved, HTML characters not escaped).
func WriteJSON(w io.Writer, snapshot *Snapshot) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(snapshot)
}
