package stat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// readCall records one ReadAuditPage invocation.
type readCall struct {
	collection jumpserver.AuditCollection
	limit      int
	offset     int
}

// fakeReader is an in-memory jumpserver.AuditReader. Pages are returned in
// sequence per collection; extra calls fail loudly.
type fakeReader struct {
	pages map[jumpserver.AuditCollection][]jumpserver.AuditPage
	errs  map[jumpserver.AuditCollection]error
	next  map[jumpserver.AuditCollection]int
	calls []readCall
}

func newFakeReader() *fakeReader {
	return &fakeReader{
		pages: make(map[jumpserver.AuditCollection][]jumpserver.AuditPage),
		errs:  make(map[jumpserver.AuditCollection]error),
		next:  make(map[jumpserver.AuditCollection]int),
	}
}

func (f *fakeReader) ReadAuditPage(_ context.Context, collection jumpserver.AuditCollection, limit, offset int) (jumpserver.AuditPage, error) {
	f.calls = append(f.calls, readCall{collection: collection, limit: limit, offset: offset})
	if err := f.errs[collection]; err != nil {
		return jumpserver.AuditPage{}, err
	}
	list := f.pages[collection]
	idx := f.next[collection]
	if idx >= len(list) {
		return jumpserver.AuditPage{}, fmt.Errorf(
			"unexpected ReadAuditPage(%s, limit=%d, offset=%d): only %d page(s) queued",
			collection, limit, offset, len(list))
	}
	f.next[collection] = idx + 1
	return list[idx], nil
}

func stamp(t *testing.T, loc *time.Location, value string) time.Time {
	t.Helper()
	parsed, err := ParseTimestamp(value, loc)
	if err != nil {
		t.Fatalf("ParseTimestamp(%q): %v", value, err)
	}
	return parsed
}

// auditRows converts record maps to the raw []any page results shape.
func auditRows(rows ...map[string]any) []any {
	items := make([]any, len(rows))
	for i, row := range rows {
		items[i] = row
	}
	return items
}

// sessionRow builds a raw session record.
func sessionRow(id, dateStart string, extra map[string]any) map[string]any {
	row := map[string]any{"id": id, "date_start": dateStart}
	for key, value := range extra {
		row[key] = value
	}
	return row
}

// loginRow builds a raw platform-login record.
func loginRow(id, datetime string, extra map[string]any) map[string]any {
	row := map[string]any{"id": id, "datetime": datetime}
	for key, value := range extra {
		row[key] = value
	}
	return row
}

// emptyPage is a complete, exhausted empty page.
func emptyPage() jumpserver.AuditPage {
	return jumpserver.AuditPage{Results: []any{}, Count: 0}
}

// collectWith runs CollectSnapshot with the given pages and options.
func collectWith(t *testing.T, reader *fakeReader, begin, end time.Time, opts Options) (*Snapshot, error) {
	t.Helper()
	return CollectSnapshot(context.Background(), reader, ServerInfo{
		Alias: "prod", Host: "jms.example.com", Username: "alice",
	}, begin, end, opts)
}

func TestCollectSnapshotWindowOrderingAndEvidence(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	snapshotAt := stamp(t, loc, "2026-12-27T12:00:00")

	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
		Results: auditRows(
			sessionRow("after-end", "2026-12-27T12:00:00+08:00", map[string]any{"type": "command"}),
			sessionRow("before-end", "2026-12-27T11:59:59.999999+08:00", map[string]any{
				"type":        "command",
				"asset":       "web-01 (10.0.0.1)",
				"status":      true,
				"remote_addr": "10.0.0.5",
				"is_finished": false,
				"password":    "should-not-appear",
			}),
			sessionRow("mid", "2026-12-27T06:00:00+08:00", map[string]any{"type": "normal"}),
			sessionRow("at-begin", "2026-12-27T00:00:00+08:00", map[string]any{"type": "sftp"}),
			sessionRow("before-begin", "2026-12-26T23:59:59+08:00", map[string]any{"type": "command"}),
		),
		Count: 5,
		Next:  false,
	}}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{{
		Results: auditRows(
			loginRow("l3", "2026-12-27T12:00:00+08:00", map[string]any{"is_success": true}),
			loginRow("l2", "2026-12-27T07:00:00+08:00", map[string]any{"is_success": false}),
			loginRow("l1", "2026-12-27T00:00:00+08:00", map[string]any{"status": true}),
			loginRow("l0", "2026-12-26T23:00:00+08:00", map[string]any{"is_success": true}),
		),
		Count: 4,
	}}

	snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: snapshotAt})
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	if snapshot.SchemaVersion != 1 {
		t.Errorf("SchemaVersion = %d, want 1", snapshot.SchemaVersion)
	}
	if snapshot.Server != (ServerInfo{Alias: "prod", Host: "jms.example.com", Username: "alice"}) {
		t.Errorf("Server = %+v", snapshot.Server)
	}
	if snapshot.SnapshotAt != "2026-12-27T12:00:00+08:00" ||
		snapshot.Since != "2026-12-27T00:00:00+08:00" ||
		snapshot.Until != "2026-12-27T12:00:00+08:00" {
		t.Errorf("window = [%s, %s) at %s", snapshot.Since, snapshot.Until, snapshot.SnapshotAt)
	}
	if snapshot.Scope != "current_user" {
		t.Errorf("Scope = %q, want current_user", snapshot.Scope)
	}

	// Inclusive start, exclusive end, oldest-first final ordering.
	gotIDs := func(rows []Record) []string {
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i], _ = row["id"].(string)
		}
		return ids
	}
	if got, want := strings.Join(gotIDs(snapshot.Sessions), ","), "at-begin,mid,before-end"; got != want {
		t.Errorf("session ids = %s, want %s", got, want)
	}
	if got, want := strings.Join(gotIDs(snapshot.Logins), ","), "l1,l2"; got != want {
		t.Errorf("login ids = %s, want %s", got, want)
	}
	// The record-level whitelist drops unknown fields (and their values).
	beforeEnd := snapshot.Sessions[2]
	if got := beforeEnd["asset"]; got != "web-01 (10.0.0.1)" {
		t.Errorf("asset = %v", got)
	}
	if _, exists := beforeEnd["password"]; exists {
		t.Error("sanitized record kept non-whitelisted password field")
	}

	if len(snapshot.Queries) != 2 {
		t.Fatalf("queries = %d, want 2", len(snapshot.Queries))
	}
	for i, wantPath := range []string{jumpserver.AuditSessionsPath, jumpserver.AuditLoginsPath} {
		query := snapshot.Queries[i]
		if query.Path != wantPath {
			t.Errorf("query[%d].Path = %q, want %q", i, query.Path, wantPath)
		}
		if !query.BoundaryComplete {
			t.Errorf("query[%d].BoundaryComplete = false, want true", i)
		}
		if query.Completion != "crossed_since" {
			t.Errorf("query[%d].Completion = %q, want crossed_since", i, query.Completion)
		}
		if len(query.Pages) != 1 {
			t.Fatalf("query[%d].Pages = %d, want 1", i, len(query.Pages))
		}
		page := query.Pages[0]
		if page.Offset != 0 || page.Returned == 0 || page.DuplicateIDs != 0 || page.Oldest == nil {
			t.Errorf("query[%d] page evidence = %+v", i, page)
		}
	}
	if got := *snapshot.Queries[0].Pages[0].Oldest; got != "2026-12-26T23:59:59+08:00" {
		t.Errorf("sessions oldest = %s", got)
	}
	if got := *snapshot.Queries[1].Pages[0].Oldest; got != "2026-12-26T23:00:00+08:00" {
		t.Errorf("logins oldest = %s", got)
	}
	if snapshot.Queries[0].Pages[0].HistoricalCount != 5 || snapshot.Queries[1].Pages[0].HistoricalCount != 4 {
		t.Errorf("historical counts = %d/%d", snapshot.Queries[0].Pages[0].HistoricalCount, snapshot.Queries[1].Pages[0].HistoricalCount)
	}

	if got := snapshot.Summary.Sessions.Total; got != 3 {
		t.Errorf("sessions total = %d, want 3", got)
	}
	if got := snapshot.Summary.Sessions.ByType["command"]; got != 1 {
		t.Errorf("sessions command = %d, want 1", got)
	}
	if got := snapshot.Summary.Logins.Total; got != 2 {
		t.Errorf("logins total = %d, want 2", got)
	}

	// Sessions then logins, default page size, offset zero.
	if len(reader.calls) != 2 {
		t.Fatalf("reader calls = %d, want 2", len(reader.calls))
	}
	if reader.calls[0].collection != jumpserver.AuditSessions || reader.calls[0].limit != DefaultPageSize || reader.calls[0].offset != 0 {
		t.Errorf("first read = %+v", reader.calls[0])
	}
	if reader.calls[1].collection != jumpserver.AuditLogins || reader.calls[1].limit != DefaultPageSize || reader.calls[1].offset != 0 {
		t.Errorf("second read = %+v", reader.calls[1])
	}
}

func TestCollectSnapshotPaginationOverlapAndDeduplication(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T05:00:00")
	end := stamp(t, loc, "2026-12-27T11:00:00")
	snapshotAt := stamp(t, loc, "2026-12-27T11:00:00")

	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
		{Results: auditRows(
			sessionRow("s5", "2026-12-27T10:00:00+08:00", nil),
			sessionRow("s4", "2026-12-27T09:00:00+08:00", nil),
		), Count: 5, Next: true},
		{Results: auditRows(
			sessionRow("s4", "2026-12-27T09:00:00+08:00", nil),
			sessionRow("s3", "2026-12-27T08:00:00+08:00", nil),
		), Count: 5, Next: true},
		{Results: auditRows(
			sessionRow("s3", "2026-12-27T08:00:00+08:00", nil),
			sessionRow("s2", "2026-12-27T07:00:00+08:00", nil),
		), Count: 5, Next: true},
		{Results: auditRows(
			sessionRow("s2", "2026-12-27T07:00:00+08:00", nil),
			sessionRow("s1", "2026-12-27T06:00:00+08:00", nil),
		), Count: 5, Next: false},
	}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}

	snapshot, err := collectWith(t, reader, begin, end, Options{PageSize: 2, SnapshotAt: snapshotAt})
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	var ids []string
	for _, row := range snapshot.Sessions {
		id, _ := row["id"].(string)
		ids = append(ids, id)
	}
	if got, want := strings.Join(ids, ","), "s1,s2,s3,s4,s5"; got != want {
		t.Errorf("session ids = %s, want %s", got, want)
	}
	query := snapshot.Queries[0]
	if query.Completion != "exhausted" {
		t.Errorf("completion = %q, want exhausted", query.Completion)
	}
	if len(query.Pages) != 4 {
		t.Fatalf("pages = %d, want 4", len(query.Pages))
	}
	wantOffsets := []int{0, 1, 2, 3}
	wantDuplicates := []int{0, 1, 1, 1}
	for i, page := range query.Pages {
		if page.Offset != wantOffsets[i] {
			t.Errorf("page[%d].Offset = %d, want %d", i, page.Offset, wantOffsets[i])
		}
		if page.Returned != 2 || page.HistoricalCount != 5 {
			t.Errorf("page[%d] = %+v", i, page)
		}
		if page.DuplicateIDs != wantDuplicates[i] {
			t.Errorf("page[%d].DuplicateIDs = %d, want %d", i, page.DuplicateIDs, wantDuplicates[i])
		}
	}
	// Sessions: four pages with overlap 1 (page_size 2 -> min(50, 1)); logins: one.
	if len(reader.calls) != 5 {
		t.Fatalf("reader calls = %d, want 5", len(reader.calls))
	}
	for i, wantOffset := range wantOffsets {
		if reader.calls[i].limit != 2 || reader.calls[i].offset != wantOffset || reader.calls[i].collection != jumpserver.AuditSessions {
			t.Errorf("call[%d] = %+v, want sessions limit=2 offset=%d", i, reader.calls[i], wantOffset)
		}
	}
	if last := reader.calls[4]; last.collection != jumpserver.AuditLogins || last.limit != 2 || last.offset != 0 {
		t.Errorf("last call = %+v", last)
	}
}

func TestCollectSnapshotPageSizeOneDisablesOverlap(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T05:00:00")
	end := stamp(t, loc, "2026-12-27T11:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
		{Results: auditRows(sessionRow("s2", "2026-12-27T10:00:00+08:00", nil)), Count: 2, Next: true},
		{Results: auditRows(sessionRow("s1", "2026-12-27T09:00:00+08:00", nil)), Count: 2, Next: false},
	}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}

	snapshot, err := collectWith(t, reader, begin, end, Options{PageSize: 1, SnapshotAt: end})
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	if len(snapshot.Sessions) != 2 {
		t.Errorf("sessions = %d, want 2", len(snapshot.Sessions))
	}
	if len(reader.calls) < 2 || reader.calls[0].offset != 0 || reader.calls[1].offset != 1 {
		t.Errorf("offsets = %+v, want 0 then 1 (no overlap when page_size=1)", reader.calls)
	}
	if got := snapshot.Queries[0].Pages; len(got) != 2 || got[1].DuplicateIDs != 0 {
		t.Errorf("pages = %+v", got)
	}
}

func TestCollectSnapshotDetectsLostOverlap(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
		{Results: auditRows(
			sessionRow("s2", "2026-12-27T10:00:00+08:00", nil),
			sessionRow("s1", "2026-12-27T09:00:00+08:00", nil),
		), Count: 4, Next: true},
		{Results: auditRows(
			sessionRow("s0", "2026-12-27T08:00:00+08:00", nil),
			sessionRow("x", "2026-12-27T07:00:00+08:00", nil),
		), Count: 4, Next: true},
	}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}

	snapshot, err := collectWith(t, reader, begin, end, Options{PageSize: 2, SnapshotAt: end})
	if snapshot != nil {
		t.Fatalf("snapshot = %+v, want nil on lost overlap", snapshot)
	}
	if err == nil {
		t.Fatal("expected lost-overlap error")
	}
	var statErr *Error
	if !errors.As(err, &statErr) || !errors.Is(err, ErrSnapshot) {
		t.Errorf("error = %T %v, want *Error matching ErrSnapshot", err, err)
	}
	want := "Audit pages lost their overlap; retry snapshot: " + jumpserver.AuditSessionsPath + "."
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
	if len(reader.calls) != 2 {
		t.Errorf("reader calls = %d, want 2 (logins must not be read after failure)", len(reader.calls))
	}
}

func TestCollectSnapshotDetectsCountDrift(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")

	t.Run("rejected", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
			{Results: auditRows(
				sessionRow("s3", "2026-12-27T10:00:00+08:00", nil),
				sessionRow("s2", "2026-12-27T09:00:00+08:00", nil),
			), Count: 5, Next: true},
			{Results: auditRows(
				sessionRow("s2", "2026-12-27T09:00:00+08:00", nil),
				sessionRow("s1", "2026-12-27T08:00:00+08:00", nil),
			), Count: 7, Next: true},
		}
		_, err := collectWith(t, reader, begin, end, Options{PageSize: 2, SnapshotAt: end})
		want := "Audit pagination changed too much; retry snapshot: " + jumpserver.AuditSessionsPath + "."
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		if !errors.Is(err, ErrSnapshot) {
			t.Errorf("errors.Is(err, ErrSnapshot) = false")
		}
	})

	t.Run("tolerated_within_overlap_and_crossed", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
			{Results: auditRows(
				sessionRow("s3", "2026-12-27T10:00:00+08:00", nil),
				sessionRow("s2", "2026-12-27T09:00:00+08:00", nil),
			), Count: 5, Next: true},
			{Results: auditRows(
				sessionRow("s2", "2026-12-27T09:00:00+08:00", nil),
				sessionRow("s0", "2026-12-26T23:00:00+08:00", nil),
			), Count: 6, Next: true},
		}
		reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}
		snapshot, err := collectWith(t, reader, begin, end, Options{PageSize: 2, SnapshotAt: end})
		if err != nil {
			t.Fatalf("CollectSnapshot: %v", err)
		}
		if got := snapshot.Queries[0].Completion; got != "crossed_since" {
			t.Errorf("completion = %q, want crossed_since", got)
		}
		if len(snapshot.Sessions) != 2 {
			t.Errorf("sessions = %d, want 2", len(snapshot.Sessions))
		}
	})
}

func TestCollectSnapshotRejectsNonNewestFirstPages(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
		Results: auditRows(
			sessionRow("s1", "2026-12-27T09:00:00+08:00", nil),
			sessionRow("s2", "2026-12-27T10:00:00+08:00", nil),
		),
		Count: 2,
	}}
	_, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
	want := "Audit pages are not newest-first: " + jumpserver.AuditSessionsPath + "."
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}

	t.Run("equal_timestamps_allowed", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
			Results: auditRows(
				sessionRow("s2", "2026-12-27T10:00:00+08:00", nil),
				sessionRow("s1", "2026-12-27T10:00:00+08:00", nil),
			),
			Count: 2,
		}}
		reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}
		snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		if err != nil {
			t.Fatalf("CollectSnapshot: %v", err)
		}
		// Equal timestamps tie-break by id ascending.
		if len(snapshot.Sessions) != 2 || snapshot.Sessions[0]["id"] != "s1" || snapshot.Sessions[1]["id"] != "s2" {
			t.Errorf("sessions = %+v, want [s1 s2]", snapshot.Sessions)
		}
	})
}

func TestCollectSnapshotIncompletePaginationIsAnError(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")

	t.Run("results_without_next", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
			Results: auditRows(
				sessionRow("s2", "2026-12-27T10:00:00+08:00", nil),
				sessionRow("s1", "2026-12-27T09:00:00+08:00", nil),
			),
			Count: 5,
			Next:  false,
		}}
		snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		if snapshot != nil {
			t.Fatalf("snapshot = %+v, want nil", snapshot)
		}
		want := "Incomplete audit pagination: " + jumpserver.AuditSessionsPath + "."
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})

	t.Run("empty_batch_with_more_count", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
			Results: []any{},
			Count:   5,
			Next:    true,
		}}
		_, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		want := "Incomplete audit pagination: " + jumpserver.AuditSessionsPath + "."
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})

	t.Run("logins_endpoint_reported", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{emptyPage()}
		reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{{
			Results: auditRows(loginRow("l1", "2026-12-27T10:00:00+08:00", nil)),
			Count:   3,
			Next:    false,
		}}
		_, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		want := "Incomplete audit pagination: " + jumpserver.AuditLoginsPath + "."
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})
}

func TestCollectSnapshotPageBudget(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{
		{Results: auditRows(
			sessionRow("s4", "2026-12-27T10:00:00+08:00", nil),
			sessionRow("s3", "2026-12-27T09:00:00+08:00", nil),
		), Count: 10, Next: true},
		{Results: auditRows(
			sessionRow("s3", "2026-12-27T09:00:00+08:00", nil),
			sessionRow("s2", "2026-12-27T08:00:00+08:00", nil),
		), Count: 10, Next: true},
	}
	snapshot, err := collectWith(t, reader, begin, end, Options{PageSize: 2, MaxPages: 2, SnapshotAt: end})
	if snapshot != nil {
		t.Fatalf("snapshot = %+v, want nil on budget exhaustion", snapshot)
	}
	want := "Audit page budget exceeded for " + jumpserver.AuditSessionsPath + "; increase --max-pages."
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if len(reader.calls) != 2 {
		t.Errorf("reader calls = %d, want 2", len(reader.calls))
	}
}

func TestCollectSnapshotUnexpectedPageSize(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
		Results: auditRows(
			sessionRow("s3", "2026-12-27T10:00:00+08:00", nil),
			sessionRow("s2", "2026-12-27T09:00:00+08:00", nil),
			sessionRow("s1", "2026-12-27T08:00:00+08:00", nil),
		),
		Count: 3,
	}}
	_, err := collectWith(t, reader, begin, end, Options{PageSize: 2, SnapshotAt: end})
	want := "Unexpected audit page size from " + jumpserver.AuditSessionsPath + "."
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestCollectSnapshotRejectsBadRecords(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	recordErr := "Invalid audit record from " + jumpserver.AuditSessionsPath + "."
	timestampErr := "Invalid timestamp; use an ISO date or datetime."
	cases := []struct {
		name   string
		result any
		want   string
	}{
		{name: "non_object", result: "not-an-object", want: recordErr},
		{name: "missing_id", result: map[string]any{"date_start": "2026-12-27T10:00:00+08:00"}, want: recordErr},
		{name: "non_string_id", result: map[string]any{"id": float64(7), "date_start": "2026-12-27T10:00:00+08:00"}, want: recordErr},
		{name: "empty_id", result: map[string]any{"id": "", "date_start": "2026-12-27T10:00:00+08:00"}, want: recordErr},
		{name: "missing_time_field", result: map[string]any{"id": "s1", "datetime": "2026-12-27T10:00:00+08:00"}, want: recordErr},
		{name: "non_string_time", result: map[string]any{"id": "s1", "date_start": float64(1)}, want: timestampErr},
		{name: "invalid_time", result: map[string]any{"id": "s1", "date_start": "not-a-time"}, want: timestampErr},
		{name: "blank_time", result: map[string]any{"id": "s1", "date_start": "   "}, want: timestampErr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := newFakeReader()
			reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
				Results: []any{tc.result},
				Count:   1,
			}}
			snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
			if snapshot != nil {
				t.Fatalf("snapshot = %+v, want nil", snapshot)
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			var statErr *Error
			if !errors.As(err, &statErr) || !errors.Is(err, ErrSnapshot) {
				t.Errorf("error = %T, want *Error matching ErrSnapshot", err)
			}
			if len(reader.calls) != 1 {
				t.Errorf("reader calls = %d, want 1 (logins must not be read)", len(reader.calls))
			}
		})
	}

	t.Run("logins_require_datetime_field", func(t *testing.T) {
		reader := newFakeReader()
		reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{emptyPage()}
		reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{{
			Results: auditRows(loginRow("l1", "2026-12-27T10:00:00+08:00", nil)),
			Count:   1,
		}}
		// Replace the record's datetime with only date_start: the login
		// endpoint must validate the datetime field.
		bad := map[string]any{"id": "l1", "date_start": "2026-12-27T10:00:00+08:00"}
		reader.pages[jumpserver.AuditLogins][0].Results = []any{bad}
		_, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		want := "Invalid audit record from " + jumpserver.AuditLoginsPath + "."
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})
}

func TestCollectSnapshotPropagatesReaderErrors(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")

	t.Run("api_error_stops_before_logins", func(t *testing.T) {
		reader := newFakeReader()
		apiErr := &jumpserver.APIError{
			Method: "GET", Path: jumpserver.AuditSessionsPath, StatusCode: 403,
			Message: "API GET " + jumpserver.AuditSessionsPath + " failed (HTTP 403): denied",
		}
		reader.errs[jumpserver.AuditSessions] = apiErr
		reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}
		snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		if snapshot != nil {
			t.Fatalf("snapshot = %+v, want nil", snapshot)
		}
		if !errors.Is(err, jumpserver.ErrAPI) {
			t.Errorf("errors.Is(err, ErrAPI) = false: %v", err)
		}
		var gotAPI *jumpserver.APIError
		if !errors.As(err, &gotAPI) || gotAPI.StatusCode != 403 {
			t.Errorf("error = %T %v, want *APIError 403", err, err)
		}
		if len(reader.calls) != 1 {
			t.Errorf("reader calls = %d, want 1", len(reader.calls))
		}
	})

	t.Run("context_error_returned", func(t *testing.T) {
		reader := newFakeReader()
		reader.errs[jumpserver.AuditSessions] = context.Canceled
		_, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})
}

func TestCollectSnapshotInvalidBoundsAndSettings(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{emptyPage()}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}

	cases := []struct {
		name string
		opts Options
		b, e time.Time
		want string
	}{
		{name: "equal_bounds", b: begin, e: begin, opts: Options{SnapshotAt: end}, want: "Use timezone-aware bounds with since < until <= current time."},
		{name: "reversed_bounds", b: end, e: begin, opts: Options{SnapshotAt: end}, want: "Use timezone-aware bounds with since < until <= current time."},
		{name: "end_after_capture", b: begin, e: end, opts: Options{SnapshotAt: begin}, want: "Use timezone-aware bounds with since < until <= current time."},
		{name: "negative_page_size", b: begin, e: end, opts: Options{PageSize: -1, SnapshotAt: end}, want: "Invalid audit pagination settings."},
		{name: "large_page_size", b: begin, e: end, opts: Options{PageSize: 1001, SnapshotAt: end}, want: "Invalid audit pagination settings."},
		{name: "negative_max_pages", b: begin, e: end, opts: Options{MaxPages: -1, SnapshotAt: end}, want: "Invalid audit pagination settings."},
		{name: "large_max_pages", b: begin, e: end, opts: Options{MaxPages: 10001, SnapshotAt: end}, want: "Invalid audit pagination settings."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader.calls = nil
			snapshot, err := collectWith(t, reader, tc.b, tc.e, tc.opts)
			if snapshot != nil {
				t.Fatalf("snapshot = %+v, want nil", snapshot)
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if !errors.Is(err, ErrSnapshot) {
				t.Errorf("errors.Is(err, ErrSnapshot) = false")
			}
			if len(reader.calls) != 0 {
				t.Errorf("reader calls = %d, want 0 for invalid snapshot settings", len(reader.calls))
			}
		})
	}

	t.Run("nil_reader", func(t *testing.T) {
		_, err := CollectSnapshot(context.Background(), nil, ServerInfo{}, begin, end, Options{SnapshotAt: end})
		if err == nil {
			t.Fatal("expected error for nil reader")
		}
	})
}

func TestValidateBounds(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	if err := ValidateBounds(begin, end, end); err != nil {
		t.Errorf("ValidateBounds valid window: %v", err)
	}
	if err := ValidateBounds(begin, end, end.Add(time.Second)); err != nil {
		t.Errorf("ValidateBounds end before capture: %v", err)
	}
	for _, tc := range []struct {
		name string
		b, e time.Time
	}{
		{name: "equal", b: end, e: end},
		{name: "reversed", b: end, e: begin},
		{name: "future_end", b: begin, e: end.Add(time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBounds(tc.b, tc.e, end)
			if err == nil || err.Error() != "Use since < until <= current time." {
				t.Fatalf("error = %v, want CLI-facing window error", err)
			}
			if !errors.Is(err, ErrSnapshot) {
				t.Errorf("errors.Is(err, ErrSnapshot) = false")
			}
		})
	}
}

func TestCollectSnapshotDefaults(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	now := time.Now()
	before := now.In(loc).Truncate(time.Microsecond)
	end := before.Add(-time.Second)
	begin := end.Add(-time.Hour)
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{emptyPage()}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}

	snapshot, err := collectWith(t, reader, begin, end, Options{})
	if err != nil {
		t.Fatalf("CollectSnapshot with zero options: %v", err)
	}
	after := time.Now().In(loc)
	for i, call := range reader.calls {
		if call.limit != DefaultPageSize || call.offset != 0 {
			t.Errorf("call[%d] = %+v, want default limit %d offset 0", i, call, DefaultPageSize)
		}
	}
	if !strings.HasSuffix(snapshot.SnapshotAt, "+08:00") {
		t.Errorf("default SnapshotAt = %q, want Asia/Shanghai offset", snapshot.SnapshotAt)
	}
	captured, err := ParseTimestamp(snapshot.SnapshotAt, loc)
	if err != nil {
		t.Fatalf("parse default SnapshotAt: %v", err)
	}
	if captured.Before(before) || captured.After(after) {
		t.Errorf("default SnapshotAt %s not between %s and %s", snapshot.SnapshotAt, FormatTimestamp(before), FormatTimestamp(after))
	}
}

func TestCollectSnapshotEmptySchema(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{emptyPage()}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}
	snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	if snapshot.Sessions == nil || snapshot.Logins == nil {
		t.Error("empty sessions/logins must be non-nil slices so JSON emits []")
	}
	if snapshot.Summary.Sessions.Total != 0 || snapshot.Summary.Logins.Total != 0 {
		t.Errorf("empty summary totals = %d/%d, want 0/0", snapshot.Summary.Sessions.Total, snapshot.Summary.Logins.Total)
	}
	if snapshot.Summary.Sessions.ByType == nil || snapshot.Summary.Sessions.ByAsset == nil || snapshot.Summary.Sessions.ByIP == nil {
		t.Error("empty summary maps must be non-nil so JSON emits {}")
	}
	for i, query := range snapshot.Queries {
		if query.Completion != "exhausted" || !query.BoundaryComplete {
			t.Errorf("query[%d] = %+v, want complete exhausted", i, query)
		}
		if len(query.Pages) != 1 {
			t.Fatalf("query[%d].Pages = %d, want 1", i, len(query.Pages))
		}
		page := query.Pages[0]
		if page.Returned != 0 || page.HistoricalCount != 0 || page.DuplicateIDs != 0 || page.Oldest != nil {
			t.Errorf("query[%d] empty page = %+v", i, page)
		}
	}

	var buf bytes.Buffer
	if err := WriteJSON(&buf, snapshot); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	raw := buf.String()
	for _, want := range []string{
		`"schema_version": 1`,
		`"sessions": []`,
		`"logins": []`,
		`"by_type": {}`,
		`"by_asset": {}`,
		`"by_ip": {}`,
		`"oldest": null`,
		`"queries": [`,
		`"summary": {`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s:\n%s", want, raw)
		}
	}
}

func TestSafeRowWhitelist(t *testing.T) {
	row := map[string]any{
		"id":             "s1",
		"user":           "alice",
		"username":       "alice-username",
		"asset":          map[string]any{"value": "web-01 (10.0.0.1)", "label": "web-01", "extra": "leak"},
		"asset_id":       "asset-1",
		"account":        "root",
		"protocol":       "ssh",
		"type":           map[string]any{"value": "command", "label": "Command"},
		"login_from":     "web",
		"remote_addr":    "10.0.0.5",
		"duration":       float64(12.5),
		"is_success":     true,
		"is_finished":    false,
		"date_start":     "2026-12-27T10:00:00+08:00",
		"date_end":       "2026-12-27T10:05:00+08:00",
		"ip":             "10.0.0.6",
		"backend":        "ssh",
		"status":         "ok",
		"datetime":       "2026-12-27T10:00:00+08:00",
		"user_agent":     "curl/8",
		"reason":         "closed",
		"reason_display": "Closed",
		"terminal":       "tty1",
		// Not whitelisted; must never be retained.
		"password": "super-secret-password",
		"token":    "secret-token",
		"extra":    "not-allowed",
	}
	sanitized := safeRow(row)
	if len(sanitized) != len(recordFields) {
		t.Errorf("sanitized fields = %d, want %d", len(sanitized), len(recordFields))
	}
	for key := range recordFields {
		if _, ok := sanitized[key]; !ok {
			t.Errorf("whitelisted field %q missing", key)
		}
	}
	for _, sensitive := range []string{"password", "token", "extra"} {
		if _, ok := sanitized[sensitive]; ok {
			t.Errorf("sanitized row kept %q", sensitive)
		}
	}
	asset, _ := sanitized["asset"].(map[string]any)
	if len(asset) != 2 || asset["value"] != "web-01 (10.0.0.1)" || asset["label"] != "web-01" {
		t.Errorf("sanitized enum asset = %#v, want value/label only", asset)
	}
	typ, _ := sanitized["type"].(map[string]any)
	if len(typ) != 2 || typ["value"] != "command" || typ["label"] != "Command" {
		t.Errorf("sanitized enum type = %#v", typ)
	}

	t.Run("unsupported_values_dropped", func(t *testing.T) {
		bad := map[string]any{
			"id":         "s1",
			"user":       []any{"alice"},
			"asset":      map[string]any{"label": "no-value-key"},
			"type":       map[string]any{"value": []any{"command"}, "label": "Command"},
			"status":     map[string]any{"value": nil, "label": "Unknown", "secret": "x"},
			"protocol":   map[string]string{"value": "ssh"},
			"is_success": nil,
		}
		got := safeRow(bad)
		if _, ok := got["user"]; ok {
			t.Error("list value for user was retained")
		}
		if _, ok := got["asset"]; ok {
			t.Error("enum object without a value key was retained")
		}
		if enum, ok := got["type"].(map[string]any); !ok || len(enum) != 1 || enum["label"] != "Command" {
			t.Errorf("type enum = %#v, want only scalar label", got["type"])
		}
		if enum, ok := got["status"].(map[string]any); !ok || len(enum) != 2 || enum["value"] != nil || enum["label"] != "Unknown" {
			t.Errorf("status enum = %#v, want nil value and label only", got["status"])
		}
		if _, ok := got["protocol"]; ok {
			t.Error("map[string]string value for protocol was retained")
		}
		if value, ok := got["is_success"]; !ok || value != nil {
			t.Errorf("is_success = %#v (present=%v), want explicit nil retained", value, ok)
		}
	})
}

func TestDescribePreservesUnknownStatus(t *testing.T) {
	rows := []Record{
		{"status": true, "type": "command", "asset": "web-01 (10.0.0.1)", "remote_addr": "10.0.0.5", "is_finished": false},
		{"status": false, "type": "normal", "asset": "web-01 (10.0.0.2)", "remote_addr": "10.0.0.5", "is_finished": true},
		{"status": nil, "type": "sftp", "asset": "db-01", "remote_addr": "10.0.0.7", "is_finished": false},
		{
			"status": "ok",
			"type":   map[string]any{"value": "command", "label": "Command"},
			"asset":  map[string]any{"value": "db-01 (primary)", "label": "db-01"},
			"ip":     "10.0.0.8",
		},
		{
			"status":      map[string]any{"value": true, "label": "Success"},
			"type":        map[string]any{"label": "NoValue"},
			"asset":       map[string]any{"value": "weird("},
			"remote_addr": nil,
			"ip":          "10.0.0.9",
			"is_finished": map[string]any{"value": false},
		},
		{"is_success": true, "type": float64(2), "remote_addr": "10.0.0.5"},
		{"is_success": false, "status": nil, "type": true, "remote_addr": "10.0.0.5", "is_finished": 0},
	}
	summary := describe(rows)
	if summary.Total != 7 {
		t.Errorf("Total = %d, want 7", summary.Total)
	}
	if summary.Successful != 3 || summary.Failed != 1 || summary.UnknownStatus != 3 {
		t.Errorf("status counts = successful %d, failed %d, unknown %d; want 3/1/3",
			summary.Successful, summary.Failed, summary.UnknownStatus)
	}
	if summary.Unfinished != 3 {
		t.Errorf("Unfinished = %d, want 3", summary.Unfinished)
	}
	wantTypes := map[string]int{"command": 2, "normal": 1, "sftp": 1, "unknown": 1, "2": 1, "True": 1}
	if !equalIntMaps(summary.ByType, wantTypes) {
		t.Errorf("ByType = %v, want %v", summary.ByType, wantTypes)
	}
	// Like the Python reference, split("(", 1)[0] keeps the space before the
	// parenthesis: "web-01 (10.0.0.1)" becomes "web-01 ".
	wantAssets := map[string]int{"web-01 ": 2, "db-01 ": 1, "db-01": 1, "weird": 1, "unknown": 2}
	if !equalIntMaps(summary.ByAsset, wantAssets) {
		t.Errorf("ByAsset = %v, want %v", summary.ByAsset, wantAssets)
	}
	wantIPs := map[string]int{"10.0.0.5": 4, "10.0.0.7": 1, "10.0.0.8": 1, "unknown": 1}
	if !equalIntMaps(summary.ByIP, wantIPs) {
		t.Errorf("ByIP = %v, want %v", summary.ByIP, wantIPs)
	}

	t.Run("enum_missing_value_is_unknown", func(t *testing.T) {
		got := describe([]Record{{"status": map[string]any{"label": "UnknownStatus"}}})
		if got.UnknownStatus != 1 || got.Successful != 0 || got.Failed != 0 {
			t.Errorf("status counts = %+v, want one unknown", got)
		}
	})

	t.Run("status_key_wins_over_is_success", func(t *testing.T) {
		got := describe([]Record{{"status": nil, "is_success": true}})
		if got.UnknownStatus != 1 || got.Successful != 0 {
			t.Errorf("status counts = %+v, want one unknown (present null status must not fall back)", got)
		}
	})
}

func equalIntMaps(got, want map[string]int) bool {
	if len(got) != len(want) {
		return false
	}
	for key, value := range want {
		if got[key] != value {
			return false
		}
	}
	return true
}

func TestFormatSnapshot(t *testing.T) {
	snapshot := &Snapshot{
		Server: ServerInfo{Username: "alice", Host: "jms.example.com"},
		Since:  "2026-12-27T00:00:00+08:00",
		Until:  "2026-12-27T12:00:00+08:00",
		Summary: Summary{
			Sessions: CollectionSummary{
				Total:      4,
				ByType:     map[string]int{"command": 2, "normal": 1, "sftp": 1},
				Unfinished: 1,
				ByAsset:    map[string]int{"web-01": 2, "db-01": 1, "unknown": 1},
			},
			Logins: CollectionSummary{
				Total:         5,
				Successful:    3,
				Failed:        1,
				UnknownStatus: 1,
			},
		},
	}
	want := strings.Join([]string{
		"Account: alice @ jms.example.com (current user only)",
		"Window: [2026-12-27T00:00:00+08:00, 2026-12-27T12:00:00+08:00)",
		"Asset sessions: 4 (command 2, normal 1, sftp 1); unfinished 1",
		"Platform logins: 5 (success 3, failed 1, unknown 1)",
		"Sessions by asset:",
		"  db-01: 1",
		"  unknown: 1",
		"  web-01: 2",
		"Audit sessions are not counts of underlying SSH authentications.",
	}, "\n")
	if got := FormatSnapshot(snapshot); got != want {
		t.Errorf("FormatSnapshot =\n%s\nwant:\n%s", got, want)
	}
	if strings.HasSuffix(FormatSnapshot(snapshot), "\n") {
		t.Error("FormatSnapshot must not end with a newline (the CLI adds it)")
	}

	t.Run("missing_type_keys_default_to_zero", func(t *testing.T) {
		empty := &Snapshot{
			Server:  ServerInfo{Username: "u", Host: "h"},
			Since:   "2026-01-01T00:00:00+08:00",
			Until:   "2026-01-02T00:00:00+08:00",
			Summary: Summary{Sessions: CollectionSummary{Total: 0}},
		}
		got := FormatSnapshot(empty)
		if !strings.Contains(got, "Asset sessions: 0 (command 0, normal 0, sftp 0); unfinished 0") {
			t.Errorf("summary missing zero defaults:\n%s", got)
		}
		if !strings.Contains(got, "Platform logins: 0 (success 0, failed 0, unknown 0)") {
			t.Errorf("login summary missing zero defaults:\n%s", got)
		}
		if !strings.Contains(got, "Sessions by asset:\nAudit sessions are not counts") {
			t.Errorf("empty asset list should run directly into the warning:\n%s", got)
		}
	})
}

func TestWriteJSONStableSchemaAndEscaping(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	begin := stamp(t, loc, "2026-12-27T00:00:00")
	end := stamp(t, loc, "2026-12-27T12:00:00")
	reader := newFakeReader()
	reader.pages[jumpserver.AuditSessions] = []jumpserver.AuditPage{{
		Results: auditRows(
			sessionRow("s1", "2026-12-27T10:00:00+08:00", map[string]any{
				"type":     "command",
				"asset":    "a<b&c",
				"protocol": "资产",
				"password": "super-secret-password",
				"token":    "secret-token",
				"extra":    "not-whitelisted",
			}),
		),
		Count: 1,
	}}
	reader.pages[jumpserver.AuditLogins] = []jumpserver.AuditPage{emptyPage()}
	snapshot, err := collectWith(t, reader, begin, end, Options{SnapshotAt: end})
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, snapshot); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	raw := buf.String()
	if !strings.HasSuffix(raw, "}\n") {
		t.Error("JSON output must end with a newline")
	}
	for _, secret := range []string{"super-secret-password", "secret-token", "not-whitelisted"} {
		if strings.Contains(raw, secret) {
			t.Errorf("JSON leaked %q:\n%s", secret, raw)
		}
	}
	// SetEscapeHTML(false) and non-ASCII preservation, like Python's
	// json.dumps(..., ensure_ascii=False).
	if !strings.Contains(raw, `"asset": "a<b&c"`) {
		t.Errorf("asset was HTML-escaped:\n%s", raw)
	}
	if !strings.Contains(raw, `"protocol": "资产"`) {
		t.Errorf("non-ASCII value was escaped:\n%s", raw)
	}

	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, raw)
	}
	wantTopKeys := []string{
		"schema_version", "server", "snapshot_at", "since", "until",
		"scope", "sessions", "logins", "queries", "summary",
	}
	if len(decoded) != len(wantTopKeys) {
		t.Errorf("top-level keys = %d, want %d: %v", len(decoded), len(wantTopKeys), decoded)
	}
	lastIndex := -1
	for _, key := range wantTopKeys {
		if _, ok := decoded[key]; !ok {
			t.Errorf("top-level key %q missing", key)
		}
		idx := strings.Index(raw, `"`+key+`":`)
		if idx <= lastIndex {
			t.Errorf("top-level key %q out of order (index %d after %d)", key, idx, lastIndex)
		}
		lastIndex = idx
	}

	server, _ := decoded["server"].(map[string]any)
	if server["alias"] != "prod" || server["host"] != "jms.example.com" || server["username"] != "alice" {
		t.Errorf("server object = %v", server)
	}
	sessions, _ := decoded["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions = %v", decoded["sessions"])
	}
	record, _ := sessions[0].(map[string]any)
	for _, want := range []string{"id", "date_start", "type", "asset", "protocol"} {
		if _, ok := record[want]; !ok {
			t.Errorf("record missing %q: %v", want, record)
		}
	}
	if _, ok := record["password"]; ok {
		t.Errorf("JSON record kept password: %v", record)
	}

	queries, _ := decoded["queries"].([]any)
	if len(queries) != 2 {
		t.Fatalf("queries = %v", queries)
	}
	query, _ := queries[0].(map[string]any)
	for _, key := range []string{"path", "boundary_complete", "completion", "pages"} {
		if _, ok := query[key]; !ok {
			t.Errorf("query missing %q: %v", key, query)
		}
	}
	pages, _ := query["pages"].([]any)
	page, _ := pages[0].(map[string]any)
	for _, key := range []string{"offset", "returned", "historical_count", "duplicate_ids", "oldest"} {
		if _, ok := page[key]; !ok {
			t.Errorf("page evidence missing %q: %v", key, page)
		}
	}

	summary, _ := decoded["summary"].(map[string]any)
	for _, collection := range []string{"sessions", "logins"} {
		entry, ok := summary[collection].(map[string]any)
		if !ok {
			t.Fatalf("summary.%s = %v", collection, summary[collection])
		}
		for _, key := range []string{"total", "by_type", "successful", "failed", "unknown_status", "unfinished", "by_asset", "by_ip"} {
			if _, ok := entry[key]; !ok {
				t.Errorf("summary.%s missing %q: %v", collection, key, entry)
			}
		}
	}
	loginSummary, _ := summary["logins"].(map[string]any)
	if loginSummary["total"] != float64(0) || loginSummary["successful"] != float64(0) {
		t.Errorf("login summary = %v", loginSummary)
	}
}
