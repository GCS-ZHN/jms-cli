package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/stat"
)

// auditReadCall records one ReadAuditPage invocation on fakeAuditSession.
type auditReadCall struct {
	collection jumpserver.AuditCollection
	limit      int
	offset     int
}

// fakeAuditSession is a fakeSession that also implements the optional
// jumpserver.AuditReader used by `stat`.
type fakeAuditSession struct {
	*fakeSession
	pages map[jumpserver.AuditCollection][]jumpserver.AuditPage
	errs  map[jumpserver.AuditCollection]error
	next  map[jumpserver.AuditCollection]int
	calls []auditReadCall
}

func newFakeAuditSession(base *fakeSession, sessions, logins []jumpserver.AuditPage) *fakeAuditSession {
	return &fakeAuditSession{
		fakeSession: base,
		pages: map[jumpserver.AuditCollection][]jumpserver.AuditPage{
			jumpserver.AuditSessions: sessions,
			jumpserver.AuditLogins:   logins,
		},
		errs: make(map[jumpserver.AuditCollection]error),
		next: make(map[jumpserver.AuditCollection]int),
	}
}

func (f *fakeAuditSession) ReadAuditPage(_ context.Context, collection jumpserver.AuditCollection, limit, offset int) (jumpserver.AuditPage, error) {
	f.calls = append(f.calls, auditReadCall{collection: collection, limit: limit, offset: offset})
	if err := f.errs[collection]; err != nil {
		return jumpserver.AuditPage{}, err
	}
	list := f.pages[collection]
	idx := f.next[collection]
	if idx >= len(list) {
		return jumpserver.AuditPage{}, fmt.Errorf(
			"unexpected audit read %s at limit=%d offset=%d", collection, limit, offset)
	}
	f.next[collection] = idx + 1
	return list[idx], nil
}

// plainSession implements only jumpserver.Session (by embedding the
// interface), never AuditReader.
type plainSession struct {
	jumpserver.Session
}

// statTestLocation loads the default snapshot timezone.
func statTestLocation(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(stat.DefaultTimezone)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", stat.DefaultTimezone, err)
	}
	return loc
}

// statTestNow is the fixed snapshot clock used by most CLI stat tests.
func statTestNow(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 12, 27, 12, 0, 0, 0, statTestLocation(t))
}

func auditRows(rows ...map[string]any) []any {
	items := make([]any, len(rows))
	for i, row := range rows {
		items[i] = row
	}
	return items
}

// standardAuditPages returns one complete newest-first page per endpoint with
// records inside the 2026-12-27 [00:00, 12:00) Asia/Shanghai window.
func standardAuditPages() ([]jumpserver.AuditPage, []jumpserver.AuditPage) {
	sessions := []jumpserver.AuditPage{{
		Results: auditRows(
			map[string]any{
				"id": "s3", "date_start": "2026-12-27T11:00:00+08:00",
				"type": "command", "asset": "web-01 (10.0.0.1)", "status": true,
				"is_finished": false, "remote_addr": "10.0.0.5",
				"password": "secret-password-value", "token": "secret-token",
			},
			map[string]any{
				"id": "s2", "date_start": "2026-12-27 09:00:00 +0800",
				"type":  map[string]any{"value": "normal", "label": "Normal"},
				"asset": "db-01 (10.0.0.2)", "status": false, "is_finished": true,
				"remote_addr": "10.0.0.6",
			},
			map[string]any{
				"id": "s1", "date_start": "2026-12-27T00:00:00+08:00",
				"type": "sftp", "asset": "web-01 (10.0.0.3)", "is_success": true,
				"is_finished": false, "ip": "10.0.0.7",
			},
		),
		Count: 3,
	}}
	logins := []jumpserver.AuditPage{{
		Results: auditRows(
			map[string]any{"id": "l3", "datetime": "2026-12-27T11:30:00+08:00", "is_success": true, "ip": "10.0.0.5"},
			map[string]any{"id": "l2", "datetime": "2026-12-27T10:00:00+08:00", "is_success": false, "ip": "10.0.0.9"},
			map[string]any{"id": "l1", "datetime": "2026-12-27T08:00:00+08:00", "status": nil, "is_success": true, "ip": "10.0.0.5"},
		),
		Count: 3,
	}}
	return sessions, logins
}

const standardHumanSummary = `Account: alice @ fake.invalid (current user only)
Window: [2026-12-27T00:00:00+08:00, 2026-12-27T12:00:00+08:00)
Asset sessions: 3 (command 1, normal 1, sftp 1); unfinished 2
Platform logins: 3 (success 1, failed 1, unknown 1)
Sessions by asset:
  db-01 : 1
  web-01 : 2
Audit sessions are not counts of underlying SSH authentications.
`

// runStatHarness invokes the CLI with a deterministic clock and returns the
// audit-capable session injected by the test. A nil session makes Login
// return the plain fakeSession, which does not implement AuditReader.
func runStatHarness(t *testing.T, h *testHarness, now time.Time, session jumpserver.Session, input string, args ...string) int {
	t.Helper()
	h.stdout.Reset()
	h.stderr.Reset()
	if input != "" {
		h.input = strings.NewReader(input)
	}
	deps := h.deps()
	if !now.IsZero() {
		captured := now
		deps.Now = func() time.Time { return captured }
	}
	origLogin := deps.Login
	deps.Login = func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
		if _, err := origLogin(ctx, server, opts); err != nil {
			return nil, err
		}
		if session != nil {
			return session, nil
		}
		return h.session, nil
	}
	return Run(context.Background(), args, deps)
}

func decodeSnapshot(t *testing.T, raw string) stat.Snapshot {
	t.Helper()
	var snapshot stat.Snapshot
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		t.Fatalf("stdout is not a JSON snapshot: %v\n%s", err, raw)
	}
	return snapshot
}

func recordIDs(rows []stat.Record) []string {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i], _ = row["id"].(string)
	}
	return ids
}

func TestStatJSONSuccess(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	before := h.readConfig()
	sessionsPages, loginsPages := standardAuditPages()
	session := newFakeAuditSession(h.session, sessionsPages, loginsPages)

	code := runStatHarness(t, h, statTestNow(t), session, "",
		"stat", "--config", h.configPath, "--json",
		"--since", "2026-12-27", "--until", "2026-12-27 12:00")
	h.requireExit(code, 0)

	raw := h.out()
	if !strings.HasPrefix(raw, "{\n") {
		t.Errorf("stdout is not indented JSON: %q", raw)
	}
	snapshot := decodeSnapshot(t, raw)
	if snapshot.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", snapshot.SchemaVersion)
	}
	if snapshot.Server != (stat.ServerInfo{Alias: "fake", Host: "fake.invalid", Username: "alice"}) {
		t.Errorf("server = %+v", snapshot.Server)
	}
	if snapshot.SnapshotAt != "2026-12-27T12:00:00+08:00" ||
		snapshot.Since != "2026-12-27T00:00:00+08:00" ||
		snapshot.Until != "2026-12-27T12:00:00+08:00" {
		t.Errorf("window = [%s, %s) at %s", snapshot.Since, snapshot.Until, snapshot.SnapshotAt)
	}
	if snapshot.Scope != "current_user" {
		t.Errorf("scope = %q", snapshot.Scope)
	}
	if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s1,s2,s3"; got != want {
		t.Errorf("session ids = %s, want %s", got, want)
	}
	if got, want := strings.Join(recordIDs(snapshot.Logins), ","), "l1,l2,l3"; got != want {
		t.Errorf("login ids = %s, want %s", got, want)
	}
	// Row-level sanitization: whitelisted enum fields survive, secret fields
	// and non-whitelisted keys do not.
	firstSession := snapshot.Sessions[0]
	if firstSession["type"] != "sftp" || firstSession["asset"] != "web-01 (10.0.0.3)" {
		t.Errorf("s1 record = %v", firstSession)
	}
	if _, ok := firstSession["password"]; ok {
		t.Errorf("s1 kept password: %v", firstSession)
	}
	if enum, ok := snapshot.Sessions[1]["type"].(map[string]any); !ok || enum["value"] != "normal" || enum["label"] != "Normal" {
		t.Errorf("s2 type enum = %#v", snapshot.Sessions[1]["type"])
	}
	// Summary counts.
	ss := snapshot.Summary.Sessions
	if ss.Total != 3 || ss.Successful != 2 || ss.Failed != 1 || ss.UnknownStatus != 0 || ss.Unfinished != 2 {
		t.Errorf("session summary = %+v", ss)
	}
	if ss.ByType["command"] != 1 || ss.ByType["normal"] != 1 || ss.ByType["sftp"] != 1 {
		t.Errorf("session by_type = %v", ss.ByType)
	}
	if ss.ByAsset["web-01 "] != 2 || ss.ByAsset["db-01 "] != 1 {
		t.Errorf("session by_asset = %v", ss.ByAsset)
	}
	if ss.ByIP["10.0.0.5"] != 1 || ss.ByIP["10.0.0.6"] != 1 || ss.ByIP["10.0.0.7"] != 1 {
		t.Errorf("session by_ip = %v", ss.ByIP)
	}
	ls := snapshot.Summary.Logins
	if ls.Total != 3 || ls.Successful != 1 || ls.Failed != 1 || ls.UnknownStatus != 1 {
		t.Errorf("login summary = %+v", ls)
	}
	if ls.ByIP["10.0.0.5"] != 2 || ls.ByIP["10.0.0.9"] != 1 {
		t.Errorf("login by_ip = %v", ls.ByIP)
	}
	// Pagination evidence for both endpoints.
	if len(snapshot.Queries) != 2 {
		t.Fatalf("queries = %d, want 2", len(snapshot.Queries))
	}
	for i, wantPath := range []string{jumpserver.AuditSessionsPath, jumpserver.AuditLoginsPath} {
		query := snapshot.Queries[i]
		if query.Path != wantPath || !query.BoundaryComplete || query.Completion != "exhausted" {
			t.Errorf("query[%d] = %+v", i, query)
		}
		if len(query.Pages) != 1 || query.Pages[0].Offset != 0 || query.Pages[0].Returned != 3 || query.Pages[0].HistoricalCount != 3 {
			t.Errorf("query[%d] pages = %+v", i, query.Pages)
		}
	}

	// No credentials or raw audit fields leak to either stream.
	combined := h.combined()
	for _, secret := range []string{"secret-password-value", "secret-token", "bearer", "jms_sessionid"} {
		if strings.Contains(combined, secret) {
			t.Errorf("output leaked %q:\n%s", secret, combined)
		}
	}
	requireNotContains(t, "stderr", h.errOut(), "Error:")

	// Auth through the normal Login path once, no asset session, no keyring.
	if h.loginCalls != 1 || len(h.loginServers) != 1 || h.loginServers[0].Name != "fake" {
		t.Errorf("login calls = %d servers = %+v, want one login to fake", h.loginCalls, h.loginServers)
	}
	if h.openCalls != 0 || len(h.session.resolveCalls) != 0 || h.session.tokenCalls != 0 {
		t.Errorf("stat opened an asset session: open=%d resolve=%d token=%d",
			h.openCalls, len(h.session.resolveCalls), h.session.tokenCalls)
	}
	if h.keyring.calls() != 0 {
		t.Errorf("stat touched keyring %d times for a v1 config", h.keyring.calls())
	}
	if h.readConfig() != before {
		t.Error("stat mutated the config file")
	}
	h.requireConfigMode(0o600)
	if len(session.calls) != 2 {
		t.Fatalf("audit reads = %d, want 2", len(session.calls))
	}
	if session.calls[0] != (auditReadCall{jumpserver.AuditSessions, 1000, 0}) {
		t.Errorf("first audit read = %+v, want sessions limit 1000 offset 0", session.calls[0])
	}
	if session.calls[1] != (auditReadCall{jumpserver.AuditLogins, 1000, 0}) {
		t.Errorf("second audit read = %+v, want logins limit 1000 offset 0", session.calls[1])
	}
}

func TestStatHumanSuccess(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	sessionsPages, loginsPages := standardAuditPages()
	session := newFakeAuditSession(h.session, sessionsPages, loginsPages)

	// Display form for --since and an explicit UTC offset for --until.
	code := runStatHarness(t, h, statTestNow(t), session, "",
		"stat", "--config", h.configPath,
		"--since", "2026/12/27 00:00:00 +0800",
		"--until", "2026-12-27T04:00:00Z")
	h.requireExit(code, 0)
	if got := h.out(); got != standardHumanSummary {
		t.Errorf("stdout =\n%s\nwant:\n%s", got, standardHumanSummary)
	}
	requireContains(t, "stdout", h.out(), "Audit sessions are not counts of underlying SSH authentications.")
	requireNotContains(t, "stdout", h.out(), `"schema_version"`)
	requireNotContains(t, "stdout", h.out(), "secret-password-value")
	requireNotContains(t, "stderr", h.errOut(), "Error:")
}

func TestStatDefaultWindowAndTimezone(t *testing.T) {
	t.Run("default_shanghai_midnight", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		// 16:30 UTC is 00:30 on 2026-12-28 in Asia/Shanghai.
		now := time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC)
		sessions := []jumpserver.AuditPage{{
			Results: auditRows(
				map[string]any{"id": "s_in", "date_start": "2026-12-28T00:15:00+08:00"},
				map[string]any{"id": "s_out", "date_start": "2026-12-27T23:59:59+08:00"},
			),
			Count: 2,
		}}
		session := newFakeAuditSession(h.session, sessions, []jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, now, session, "",
			"stat", "--config", h.configPath, "--json")
		h.requireExit(code, 0)
		snapshot := decodeSnapshot(t, h.out())
		if snapshot.Since != "2026-12-28T00:00:00+08:00" {
			t.Errorf("since = %s, want local midnight 2026-12-28T00:00:00+08:00", snapshot.Since)
		}
		if snapshot.Until != "2026-12-28T00:30:00+08:00" || snapshot.SnapshotAt != "2026-12-28T00:30:00+08:00" {
			t.Errorf("until/snapshot_at = %s/%s, want captured now", snapshot.Until, snapshot.SnapshotAt)
		}
		if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s_in"; got != want {
			t.Errorf("session ids = %s, want %s (previous local day excluded)", got, want)
		}
		if snapshot.Queries[0].Completion != "crossed_since" {
			t.Errorf("sessions completion = %q, want crossed_since", snapshot.Queries[0].Completion)
		}
	})

	t.Run("utc_timezone", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		now := time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC)
		sessions := []jumpserver.AuditPage{{
			Results: auditRows(
				map[string]any{"id": "s_in", "date_start": "2026-12-27T16:00:00Z"},
				map[string]any{"id": "s_out", "date_start": "2026-12-26T23:59:59Z"},
			),
			Count: 2,
		}}
		session := newFakeAuditSession(h.session, sessions, []jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, now, session, "",
			"stat", "--config", h.configPath, "--json", "--timezone", "UTC")
		h.requireExit(code, 0)
		snapshot := decodeSnapshot(t, h.out())
		if snapshot.Since != "2026-12-27T00:00:00+00:00" {
			t.Errorf("since = %s, want 2026-12-27T00:00:00+00:00", snapshot.Since)
		}
		if snapshot.Until != "2026-12-27T16:30:00+00:00" || snapshot.SnapshotAt != "2026-12-27T16:30:00+00:00" {
			t.Errorf("until/snapshot_at = %s/%s", snapshot.Until, snapshot.SnapshotAt)
		}
		if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s_in"; got != want {
			t.Errorf("session ids = %s, want %s", got, want)
		}
	})

	t.Run("new_york_summer_offset", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		session := newFakeAuditSession(h.session,
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, now, session, "",
			"stat", "--config", h.configPath, "--json", "--timezone", "America/New_York")
		h.requireExit(code, 0)
		snapshot := decodeSnapshot(t, h.out())
		if snapshot.Since != "2026-07-01T00:00:00-04:00" {
			t.Errorf("since = %s, want DST-aware midnight", snapshot.Since)
		}
		if snapshot.Until != "2026-07-01T08:00:00-04:00" || snapshot.SnapshotAt != "2026-07-01T08:00:00-04:00" {
			t.Errorf("until/snapshot_at = %s/%s, want 08:00-04:00", snapshot.Until, snapshot.SnapshotAt)
		}
	})
}

func TestStatExplicitBoundsAndTimezoneConversion(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		args       []string
		since      string
		until      string
		snapshotAt string
	}{
		{
			name:       "utc_naive_and_z",
			args:       []string{"--timezone", "UTC", "--since", "2026-12-27 09:00:00", "--until", "2026-12-27T10:00:00Z"},
			since:      "2026-12-27T09:00:00+00:00",
			until:      "2026-12-27T10:00:00+00:00",
			snapshotAt: "2026-12-27T12:00:00+00:00",
		},
		{
			name:       "new_york_naive",
			args:       []string{"--timezone", "America/New_York", "--since", "2026-12-27", "--until", "2026-12-27 06:00"},
			since:      "2026-12-27T00:00:00-05:00",
			until:      "2026-12-27T06:00:00-05:00",
			snapshotAt: "2026-12-27T07:00:00-05:00",
		},
		{
			name:       "display_and_utc_converted_to_shanghai",
			args:       []string{"--since", "2026/12/27 09:00:00 +0800", "--until", "2026-12-27T03:00:00Z"},
			since:      "2026-12-27T09:00:00+08:00",
			until:      "2026-12-27T11:00:00+08:00",
			snapshotAt: "2026-12-27T20:00:00+08:00",
		},
		{
			name:       "explicit_offset_overrides_timezone",
			args:       []string{"--timezone", "UTC", "--since", "2026-12-27T09:00:00+08:00", "--until", "2026-12-27T02:00:00+00:00"},
			since:      "2026-12-27T01:00:00+00:00",
			until:      "2026-12-27T02:00:00+00:00",
			snapshotAt: "2026-12-27T12:00:00+00:00",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.writeDefaultConfig()
			session := newFakeAuditSession(h.session,
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
			args := append([]string{"stat", "--config", h.configPath, "--json"}, tc.args...)
			code := runStatHarness(t, h, now, session, "", args...)
			h.requireExit(code, 0)
			snapshot := decodeSnapshot(t, h.out())
			if snapshot.Since != tc.since || snapshot.Until != tc.until {
				t.Errorf("window = [%s, %s), want [%s, %s)", snapshot.Since, snapshot.Until, tc.since, tc.until)
			}
			if snapshot.SnapshotAt != tc.snapshotAt {
				t.Errorf("snapshot_at = %s, want captured clock in selected timezone %s", snapshot.SnapshotAt, tc.snapshotAt)
			}
		})
	}
}

func TestStatCapturesSnapshotBeforeLoginAndExcludesOwnLogin(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	base := statTestNow(t)

	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	nowCalls := 0
	callsAtLogin := -1
	clock := func() time.Time {
		<-mu
		nowCalls++
		call := nowCalls
		mu <- struct{}{}
		return base.Add(time.Duration(call-1) * 10 * time.Minute)
	}

	// Model the current stat login happening at base+1m, i.e. after the
	// captured upper bound base (12:00). It must not be included.
	sessions := []jumpserver.AuditPage{{
		Results: auditRows(
			map[string]any{"id": "s_at_end", "date_start": "2026-12-27T12:00:00+08:00"},
			map[string]any{"id": "s_in", "date_start": "2026-12-27T11:30:00+08:00"},
		),
		Count: 2,
	}}
	logins := []jumpserver.AuditPage{{
		Results: auditRows(
			map[string]any{"id": "own_login", "datetime": "2026-12-27T12:01:00+08:00"},
			map[string]any{"id": "l_in", "datetime": "2026-12-27T11:00:00+08:00"},
		),
		Count: 2,
	}}
	session := newFakeAuditSession(h.session, sessions, logins)

	h.stdout.Reset()
	h.stderr.Reset()
	deps := h.deps()
	deps.Now = clock
	origLogin := deps.Login
	deps.Login = func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
		<-mu
		callsAtLogin = nowCalls
		mu <- struct{}{}
		if _, err := origLogin(ctx, server, opts); err != nil {
			return nil, err
		}
		return session, nil
	}
	code := Run(context.Background(), []string{"stat", "--config", h.configPath, "--json"}, deps)
	h.requireExit(code, 0)

	if callsAtLogin != 1 {
		t.Errorf("clock calls before Login = %d, want 1 (snapshot time must be captured before authentication)", callsAtLogin)
	}
	if nowCalls != 1 {
		t.Errorf("clock calls = %d, want exactly 1 (the captured bound must be reused)", nowCalls)
	}
	snapshot := decodeSnapshot(t, h.out())
	if snapshot.SnapshotAt != "2026-12-27T12:00:00+08:00" || snapshot.Until != "2026-12-27T12:00:00+08:00" {
		t.Errorf("snapshot_at/until = %s/%s, want fixed captured 2026-12-27T12:00:00+08:00", snapshot.SnapshotAt, snapshot.Until)
	}
	if snapshot.Since != "2026-12-27T00:00:00+08:00" {
		t.Errorf("since = %s, want today's midnight in Asia/Shanghai", snapshot.Since)
	}
	// The record at the exclusive end and the modeled own login after the
	// captured bound are both excluded.
	if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s_in"; got != want {
		t.Errorf("session ids = %s, want %s (record at exclusive end excluded)", got, want)
	}
	if got, want := strings.Join(recordIDs(snapshot.Logins), ","), "l_in"; got != want {
		t.Errorf("login ids = %s, want %s (own login after captured bound excluded)", got, want)
	}
}

func TestStatPaginationFlagsAndBudget(t *testing.T) {
	loc := statTestLocation(t)
	now := time.Date(2026, 12, 27, 11, 0, 0, 0, loc)
	sessions := []jumpserver.AuditPage{
		{Results: auditRows(
			map[string]any{"id": "s3", "date_start": "2026-12-27T10:00:00+08:00"},
			map[string]any{"id": "s2", "date_start": "2026-12-27T09:00:00+08:00"},
		), Count: 3, Next: true},
		{Results: auditRows(
			map[string]any{"id": "s2", "date_start": "2026-12-27T09:00:00+08:00"},
			map[string]any{"id": "s1", "date_start": "2026-12-27T08:00:00+08:00"},
		), Count: 3, Next: false},
	}
	logins := []jumpserver.AuditPage{{Results: []any{}, Count: 0}}
	baseArgs := []string{"stat", "--config", "", "--json", "--page-size", "2",
		"--since", "2026-12-27T05:00:00+08:00", "--until", "2026-12-27T11:00:00+08:00"}

	t.Run("overlap_dedupe_and_flags", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		session := newFakeAuditSession(h.session, sessions, logins)
		args := append([]string{}, baseArgs...)
		args[2] = h.configPath
		code := runStatHarness(t, h, now, session, "", args...)
		h.requireExit(code, 0)
		snapshot := decodeSnapshot(t, h.out())
		if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s1,s2,s3"; got != want {
			t.Errorf("session ids = %s, want %s", got, want)
		}
		if snapshot.Queries[0].Completion != "exhausted" {
			t.Errorf("completion = %q, want exhausted", snapshot.Queries[0].Completion)
		}
		if len(snapshot.Queries[0].Pages) != 2 || snapshot.Queries[0].Pages[1].DuplicateIDs != 1 {
			t.Errorf("session pages = %+v", snapshot.Queries[0].Pages)
		}
		wantCalls := []auditReadCall{
			{jumpserver.AuditSessions, 2, 0},
			{jumpserver.AuditSessions, 2, 1},
			{jumpserver.AuditLogins, 2, 0},
		}
		if len(session.calls) != len(wantCalls) {
			t.Fatalf("audit reads = %+v, want %+v", session.calls, wantCalls)
		}
		for i, want := range wantCalls {
			if session.calls[i] != want {
				t.Errorf("audit read[%d] = %+v, want %+v", i, session.calls[i], want)
			}
		}
	})

	t.Run("max_pages_budget_exceeded", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		session := newFakeAuditSession(h.session, sessions, logins)
		args := append([]string{}, baseArgs...)
		args[2] = h.configPath
		args = append(args, "--max-pages", "1")
		code := runStatHarness(t, h, now, session, "", args...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("incomplete snapshot wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(),
			"Audit page budget exceeded for "+jumpserver.AuditSessionsPath+"; increase --max-pages.")
		if len(session.calls) != 1 {
			t.Errorf("audit reads = %+v, want only one sessions page read", session.calls)
		}
	})

	t.Run("max_pages_two_succeeds", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		session := newFakeAuditSession(h.session, sessions, logins)
		args := append([]string{}, baseArgs...)
		args[2] = h.configPath
		args = append(args, "--max-pages", "2")
		code := runStatHarness(t, h, now, session, "", args...)
		h.requireExit(code, 0)
		// max-pages is per endpoint: two sessions pages and one logins page.
		if len(session.calls) != 3 {
			t.Errorf("audit reads = %+v, want 3", session.calls)
		}
	})
}

func TestStatAuthAndRuntimeErrors(t *testing.T) {
	now := statTestNow(t)
	validArgs := func(h *testHarness) []string {
		return []string{"stat", "--config", h.configPath, "--json", "--since", "2026-12-27", "--until", "2026-12-27 12:00"}
	}

	t.Run("login_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		session := newFakeAuditSession(h.session,
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, now, session, "", validArgs(h)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("login failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "authenticate to server")
		requireContains(t, "stderr", h.errOut(), "API login failed: bad credentials")
		requireNotContains(t, "stderr", h.errOut(), "secret-password-value")
		if len(session.calls) != 0 {
			t.Errorf("audit reads after login failure = %+v, want none", session.calls)
		}
	})

	t.Run("session_without_audit_reader", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := runStatHarness(t, h, now, &plainSession{Session: h.session}, "", validArgs(h)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unsupported session wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "does not support audit snapshots")
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if h.loginCalls != 1 {
			t.Errorf("login calls = %d, want 1", h.loginCalls)
		}
	})

	t.Run("reader_api_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		session := newFakeAuditSession(h.session, nil, nil)
		session.errs[jumpserver.AuditSessions] = &jumpserver.APIError{
			Method: "GET", Path: jumpserver.AuditSessionsPath, StatusCode: 403,
			Message: "API GET " + jumpserver.AuditSessionsPath + " failed (HTTP 403): denied",
		}
		code := runStatHarness(t, h, now, session, "", validArgs(h)...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("read failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "HTTP 403")
		requireContains(t, "stderr", h.errOut(), "Error:")
	})

	t.Run("unknown_server", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		session := newFakeAuditSession(h.session,
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, now, session, "",
			"stat", "--config", h.configPath, "--json", "--since", "2026-12-27", "--until", "2026-12-27 12:00", "nosuch")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown server wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		if h.loginCalls != 0 || len(session.calls) != 0 {
			t.Errorf("unknown server contacted the server: login=%d reads=%d", h.loginCalls, len(session.calls))
		}
	})

	t.Run("missing_config", func(t *testing.T) {
		h := newHarness(t)
		code := runStatHarness(t, h, now, nil, "",
			"stat", "--config", h.configPath, "--json", "--since", "2026-12-27", "--until", "2026-12-27 12:00")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("config failure wrote to stdout: %q", h.out())
		}
		if h.loginCalls != 0 {
			t.Errorf("login calls = %d, want 0", h.loginCalls)
		}
	})
}

func TestStatUsageErrors(t *testing.T) {
	usageCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "page_size_zero", args: []string{"--page-size", "0"}, wantErr: "invalid --page-size"},
		{name: "page_size_large", args: []string{"--page-size", "1001"}, wantErr: "invalid --page-size"},
		{name: "page_size_negative", args: []string{"--page-size=-1"}, wantErr: "invalid --page-size"},
		{name: "page_size_not_number", args: []string{"--page-size", "bogus"}, wantErr: "invalid argument"},
		{name: "max_pages_zero", args: []string{"--max-pages", "0"}, wantErr: "invalid --max-pages"},
		{name: "max_pages_large", args: []string{"--max-pages", "10001"}, wantErr: "invalid --max-pages"},
		{name: "max_pages_negative", args: []string{"--max-pages=-2"}, wantErr: "invalid --max-pages"},
		{name: "unknown_timezone", args: []string{"--timezone", "Mars/Olympus"}, wantErr: "--timezone"},
		{name: "empty_timezone", args: []string{"--timezone", ""}, wantErr: "--timezone"},
		{name: "unknown_flag", args: []string{"--nope"}, wantErr: "unknown flag"},
		{name: "too_many_arguments", args: []string{"fake", "extra"}, wantErr: "at most one server argument"},
		{name: "missing_flag_value", args: []string{"--since"}, wantErr: "flag needs an argument"},
		{name: "bad_bool", args: []string{"--json=maybe"}, wantErr: "invalid argument"},
	}
	for _, tc := range usageCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			// No config file: usage validation must happen before config access.
			session := newFakeAuditSession(h.session,
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
			args := append([]string{"stat", "--config", h.configPath}, tc.args...)
			code := runStatHarness(t, h, statTestNow(t), session, "", args...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("usage error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireContains(t, "stderr", h.errOut(), "Run 'jms stat --help' for usage.")
			requireNotContains(t, "stderr", strings.ToLower(h.errOut()), "config not found")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 || len(session.calls) != 0 {
				t.Errorf("usage error contacted the server: login=%d reads=%d", h.loginCalls, len(session.calls))
			}
		})
	}

	// Timestamp and window errors are runtime (logic) errors: exit 1, before
	// any config or network access, matching the Python CLI contract.
	logicCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "invalid_since", args: []string{"--since", "bogus"}, wantErr: "Invalid timestamp; use an ISO date or datetime."},
		{name: "invalid_until", args: []string{"--until", "bogus"}, wantErr: "Invalid timestamp; use an ISO date or datetime."},
		{name: "reversed_window", args: []string{"--since", "2026-12-27", "--until", "2026-12-26"}, wantErr: "Use since < until <= current time."},
		{name: "future_since", args: []string{"--since", "2099-01-01"}, wantErr: "Use since < until <= current time."},
		{name: "future_until", args: []string{"--until", "2099-01-01"}, wantErr: "Use since < until <= current time."},
	}
	for _, tc := range logicCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			session := newFakeAuditSession(h.session,
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
				[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
			args := append([]string{"stat", "--config", h.configPath}, tc.args...)
			code := runStatHarness(t, h, statTestNow(t), session, "", args...)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("window error wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", strings.ToLower(h.errOut()), "config not found")
			if h.loginCalls != 0 || len(session.calls) != 0 {
				t.Errorf("invalid window contacted the server: login=%d reads=%d", h.loginCalls, len(session.calls))
			}
		})
	}
}

func TestStatHelpAndRootRegistration(t *testing.T) {
	t.Run("stat_help", func(t *testing.T) {
		h := newHarness(t)
		code := runStatHarness(t, h, time.Time{}, nil, "", "stat", "--help")
		h.requireExit(code, 0)
		out := h.out()
		for _, want := range []string{
			"Usage:",
			"jms stat [server]",
			"--since",
			"--until",
			"--timezone",
			"Asia/Shanghai",
			"--json",
			"--page-size",
			"1000",
			"--max-pages",
			"20",
			"1-1000",
			"1-10000",
			"Audit sessions are not counts of underlying SSH authentications.",
		} {
			requireContains(t, "help", out, want)
		}
		requireNotContains(t, "help", out, "--config")
		requireNotContains(t, "stderr", h.errOut(), "Error:")
		if h.loginCalls != 0 {
			t.Errorf("help performed a login: %d", h.loginCalls)
		}
	})

	t.Run("root_help_lists_stat", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("--help")
		h.requireExit(code, 0)
		// Root help now relies on Cobra's Available Commands block, so the
		// command is listed by name and Short description.
		requireContains(t, "root help", h.out(), "stat")
		requireContains(t, "root help", h.out(), "Take one snapshot of this account's JumpServer audits")
		if h.loginCalls != 0 {
			t.Errorf("root help performed a login: %d", h.loginCalls)
		}
	})
}

func TestStatMFAUsesExistingPrompt(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	h.requireMFA = true
	sessionsPages, loginsPages := standardAuditPages()
	session := newFakeAuditSession(h.session, sessionsPages, loginsPages)
	args := []string{"stat", "--config", h.configPath, "--json", "--since", "2026-12-27", "--until", "2026-12-27 12:00"}

	code := runStatHarness(t, h, statTestNow(t), session, "123456\n", args...)
	h.requireExit(code, 0)
	if h.mfaCalls != 1 || h.mfaCodeSeen != "123456" {
		t.Errorf("MFA calls = %d code = %q, want one prompt with entered code", h.mfaCalls, h.mfaCodeSeen)
	}
	requireContains(t, "stderr", h.errOut(), "MFA verification code: ")
	requireNotContains(t, "stdout", h.out(), "123456")

	t.Run("missing_code_fails_cleanly", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.requireMFA = true
		h.input = strings.NewReader("")
		session := newFakeAuditSession(h.session,
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}},
			[]jumpserver.AuditPage{{Results: []any{}, Count: 0}})
		code := runStatHarness(t, h, statTestNow(t), session, "", args...)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("MFA failure wrote to stdout: %q", h.out())
		}
		requireNotContains(t, "stderr", h.errOut(), "panic:")
		if len(session.calls) != 0 {
			t.Errorf("audit reads after MFA failure = %+v, want none", session.calls)
		}
	})
}

// TestStatEndToEndHTTPAudit exercises the real Login plus ReadAuditPage
// against a loopback fake JumpServer using only fake credentials: no keyring,
// no asset session and no external network.
func TestStatEndToEndHTTPAudit(t *testing.T) {
	const (
		testUsername = "alice"
		testPassword = "secret-password-value"
		testBearer   = "e2e-bearer-token"
		testCSRF     = "e2e-csrf-token"
		testSession  = "e2e-session-cookie"
	)
	fixedNow := time.Date(2026, 12, 27, 12, 0, 0, 0, statTestLocation(t))

	type request struct {
		method string
		path   string
		query  string
		auth   string
		csrf   string
	}
	var requestsMu sync.Mutex
	var requests []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsMu.Lock()
		requests = append(requests, request{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), csrf: r.Header.Get("X-CSRFToken"),
		})
		requestsMu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/authentication/auth/":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"`+testBearer+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/core/auth/login/":
			http.SetCookie(w, &http.Cookie{Name: "jms_csrftoken", Value: testCSRF, Path: "/"})
			_, _ = io.WriteString(w, "<html>login</html>")
		case r.Method == http.MethodPost && r.URL.Path == "/core/auth/login/":
			if err := r.ParseForm(); err != nil || r.Form.Get("csrfmiddlewaretoken") != testCSRF {
				http.Error(w, "bad csrf", http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "jms_sessionid", Value: testSession, Path: "/"})
			_, _ = io.WriteString(w, "<html>ok</html>")
		case r.Method == http.MethodGet && r.URL.Path == jumpserver.AuditSessionsPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"count": 4,
				"next": null,
				"results": [
					{"id":"s_at_end","date_start":"2026-12-27T12:00:00+08:00","type":"command"},
					{"id":"s2","date_start":"2026-12-27T11:00:00+08:00","type":"command","asset":"web-01 (10.0.0.1)","status":true,"password":"`+testPassword+`"},
					{"id":"s1","date_start":"2026-12-27T10:00:00+08:00","type":"sftp","asset":"web-01 (10.0.0.1)","status":false},
					{"id":"s_old","date_start":"2026-12-27T09:00:00+08:00","type":"command"}
				]
			}`)
		case r.Method == http.MethodGet && r.URL.Path == jumpserver.AuditLoginsPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"count": 3,
				"next": null,
				"results": [
					{"id":"own_login","datetime":"2026-12-27T12:00:01+08:00","is_success":true},
					{"id":"l2","datetime":"2026-12-27T11:00:00+08:00","is_success":true,"ip":"10.0.0.5"},
					{"id":"l_old","datetime":"2026-12-27T09:00:00+08:00","is_success":false}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	configPath := t.TempDir() + "/config.yaml"
	configBody := fmt.Sprintf("version: 1.0\ndefault: live\nservers:\n  live:\n    host: %s\n    username: %s\n    password: %s\n    otp_secret: \"\"\n",
		server.URL, testUsername, testPassword)
	if err := os.WriteFile(configPath, []byte(configBody), 0o600); err != nil {
		t.Fatalf("write test config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	keyring := newFakeKeyring()
	authCacheDir := t.TempDir()
	deps := Deps{
		Stdin:     strings.NewReader(""),
		Stdout:    &stdout,
		Stderr:    &stderr,
		OpenStore: func(path string) (*config.Store, error) { return config.OpenWithKeyring(path, keyring) },
		Login: func(ctx context.Context, server config.Server, opts jumpserver.LoginOptions) (jumpserver.Session, error) {
			opts.AuthCacheDir = authCacheDir
			return jumpserver.Login(ctx, server, opts)
		},
		Now: func() time.Time { return fixedNow },
	}
	code := Run(context.Background(), []string{
		"stat", "--config", configPath, "--json",
		"--since", "2026-12-27T10:00:00+08:00", "--until", "2026-12-27T12:00:00+08:00",
	}, deps)
	if code != 0 {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if keyring.calls() != 0 {
		t.Errorf("v1 plaintext config touched the keyring %d times", keyring.calls())
	}

	snapshot := decodeSnapshot(t, stdout.String())
	if snapshot.Server != (stat.ServerInfo{Alias: "live", Host: server.URL, Username: testUsername}) {
		t.Errorf("server = %+v", snapshot.Server)
	}
	if snapshot.SnapshotAt != "2026-12-27T12:00:00+08:00" {
		t.Errorf("snapshot_at = %s", snapshot.SnapshotAt)
	}
	// Inclusive since, exclusive until, crossed pages; the command's own
	// modeled login at 12:00:01 is outside the fixed upper bound.
	if got, want := strings.Join(recordIDs(snapshot.Sessions), ","), "s1,s2"; got != want {
		t.Errorf("session ids = %s, want %s (inclusive since, exclusive until)", got, want)
	}
	if got, want := strings.Join(recordIDs(snapshot.Logins), ","), "l2"; got != want {
		t.Errorf("login ids = %s, want %s (own login excluded)", got, want)
	}
	if snapshot.Queries[0].Completion != "crossed_since" || snapshot.Queries[1].Completion != "crossed_since" {
		t.Errorf("completions = %q/%q, want crossed_since", snapshot.Queries[0].Completion, snapshot.Queries[1].Completion)
	}
	if snapshot.Summary.Sessions.Total != 2 || snapshot.Summary.Sessions.Successful != 1 || snapshot.Summary.Sessions.Failed != 1 {
		t.Errorf("session summary = %+v", snapshot.Summary.Sessions)
	}

	// The audit reads were authenticated GETs with the documented query.
	requestsMu.Lock()
	recorded := append([]request(nil), requests...)
	requestsMu.Unlock()
	var auditRequests []request
	for _, req := range recorded {
		if req.path == jumpserver.AuditSessionsPath || req.path == jumpserver.AuditLoginsPath {
			auditRequests = append(auditRequests, req)
		} else if req.method != http.MethodPost && req.path != "/core/auth/login/" {
			t.Errorf("unexpected non-auth request %s %s", req.method, req.path)
		}
	}
	if len(auditRequests) != 2 {
		t.Fatalf("audit requests = %+v, want 2", auditRequests)
	}
	wantQueries := []string{
		"display=1&limit=1000&offset=0&order=-date_start",
		"display=1&limit=1000&offset=0&order=-datetime",
	}
	for i, want := range wantQueries {
		req := auditRequests[i]
		if req.method != http.MethodGet || req.query != want {
			t.Errorf("audit request[%d] = %s %s?%s, want GET ?%s", i, req.method, req.path, req.query, want)
		}
		if req.auth != "Bearer "+testBearer {
			t.Errorf("audit request[%d] Authorization = %q", i, req.auth)
		}
		if req.csrf != testCSRF {
			t.Errorf("audit request[%d] X-CSRFToken = %q", i, req.csrf)
		}
	}

	combined := stdout.String() + stderr.String()
	for _, secret := range []string{testPassword, testBearer, testCSRF, testSession} {
		if strings.Contains(combined, secret) {
			t.Errorf("CLI output leaked %q:\n%s", secret, combined)
		}
	}
	requireNotContains(t, "stdout", stdout.String(), `"password"`)

	// A second independent stat process reuses the cached Web login and does
	// not contact either authentication endpoint again.
	countAPILogins := func(items []request) int {
		n := 0
		for _, req := range items {
			if req.method == http.MethodPost && req.path == "/api/v1/authentication/auth/" {
				n++
			}
		}
		return n
	}
	before := countAPILogins(recorded)
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{
		"stat", "--config", configPath, "--json",
		"--since", "2026-12-27T10:00:00+08:00", "--until", "2026-12-27T12:00:00+08:00",
	}, deps); code != 0 {
		t.Fatalf("second stat exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	requestsMu.Lock()
	after := countAPILogins(append([]request(nil), requests...))
	requestsMu.Unlock()
	if after != before {
		t.Fatalf("second stat made API login requests: before=%d after=%d", before, after)
	}
}
