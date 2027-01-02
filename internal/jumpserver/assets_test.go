package jumpserver

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// searchPage builds a paginated search response payload.
func searchPage(count int, assets ...map[string]any) map[string]any {
	results := make([]any, 0, len(assets))
	for _, asset := range assets {
		results = append(results, asset)
	}
	return map[string]any{"count": count, "results": results}
}

// detailFixture builds an asset detail payload.
func detailFixture(accounts, protocols []map[string]any) map[string]any {
	return map[string]any{
		"permed_accounts":  accounts,
		"permed_protocols": protocols,
	}
}

// pagedAssetsHandler serves list pages keyed by the requested offset.
func pagedAssetsHandler(t *testing.T, pages map[int]map[string]any) func(http.ResponseWriter, *http.Request, requestRecord) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method != http.MethodGet || r.URL.Path != assetsPath {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		offset, err := strconv.Atoi(rec.query.Get("offset"))
		if err != nil {
			t.Errorf("invalid offset %q", rec.query.Get("offset"))
			http.Error(w, "bad offset", http.StatusBadRequest)
			return
		}
		page, ok := pages[offset]
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
			return
		}
		writeJSON(w, http.StatusOK, page)
	}
}

// resolveHandler serves paginated search pages keyed by offset and asset
// details keyed by asset ID.
func resolveHandler(t *testing.T, searchPages map[int]map[string]any, details map[string]map[string]any) func(http.ResponseWriter, *http.Request, requestRecord) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == assetsPath {
			offset, _ := strconv.Atoi(rec.query.Get("offset"))
			page, ok := searchPages[offset]
			if !ok {
				writeJSON(w, http.StatusOK, map[string]any{"count": 0, "results": []any{}})
				return
			}
			writeJSON(w, http.StatusOK, page)
			return
		}
		if strings.HasPrefix(r.URL.Path, assetsPath) && strings.HasSuffix(r.URL.Path, "/") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, assetsPath), "/")
			detail, ok := details[id]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]any{"detail": "not found"})
				return
			}
			writeJSON(w, http.StatusOK, detail)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// assetIDs returns asset IDs in order.
func assetIDs(assets []Asset) []string {
	ids := make([]string, len(assets))
	for i, asset := range assets {
		ids[i] = asset.ID
	}
	return ids
}

func TestListAssetsLazyLimit(t *testing.T) {
	pages := map[int]map[string]any{
		0: searchPage(5,
			assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
			assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
		),
		2: searchPage(5,
			assetJSON("uuid-3", "web-3", "10.0.0.3", "Linux", "linux"),
			assetJSON("uuid-4", "web-4", "10.0.0.4", "Linux", "linux"),
		),
		4: searchPage(5,
			assetJSON("uuid-5", "web-5", "10.0.0.5", "Linux", "linux"),
		),
	}
	f, sess := loginWithServer(t, "", pagedAssetsHandler(t, pages))
	assets, err := sess.ListAssets(context.Background(), "", 3)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if got, want := assetIDs(assets), []string{"uuid-1", "uuid-2", "uuid-3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asset IDs = %v, want %v", got, want)
	}
	recs := f.requestsTo(http.MethodGet, assetsPath)
	if len(recs) != 2 {
		t.Fatalf("asset requests = %d, want 2 (offset 4 must not be fetched)", len(recs))
	}
	var offsets []int
	for _, rec := range recs {
		offset, _ := strconv.Atoi(rec.query.Get("offset"))
		offsets = append(offsets, offset)
		if got := rec.query.Get("limit"); got != "100" {
			t.Errorf("limit = %q, want 100", got)
		}
		if rec.query.Has("search") {
			t.Errorf("empty keyword must not send search, got %q", rec.query.Get("search"))
		}
	}
	if want := []int{0, 2}; !reflect.DeepEqual(offsets, want) {
		t.Errorf("offsets = %v, want %v", offsets, want)
	}
}

func TestListAssetsLimitWithinFirstPage(t *testing.T) {
	pages := map[int]map[string]any{
		0: searchPage(2,
			assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
			assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
		),
	}
	f, sess := loginWithServer(t, "", pagedAssetsHandler(t, pages))
	assets, err := sess.ListAssets(context.Background(), "", 1)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if got, want := assetIDs(assets), []string{"uuid-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asset IDs = %v, want %v", got, want)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
		t.Errorf("asset requests = %d, want 1", n)
	}
}

func TestListAssetsZeroOrNegativeLimit(t *testing.T) {
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		t.Errorf("unexpected request with non-positive limit: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	for _, limit := range []int{0, -1, -50} {
		assets, err := sess.ListAssets(context.Background(), "", limit)
		if err != nil {
			t.Fatalf("ListAssets(limit=%d): %v", limit, err)
		}
		if assets == nil || len(assets) != 0 {
			t.Errorf("ListAssets(limit=%d) = %#v, want non-nil empty slice", limit, assets)
		}
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 0 {
		t.Errorf("asset requests = %d, want 0", n)
	}
}

func TestListAssetsSearchAllPagesIgnoresLimit(t *testing.T) {
	pages := map[int]map[string]any{
		0: searchPage(5,
			assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
			assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
		),
		2: searchPage(5,
			assetJSON("uuid-3", "web-3", "10.0.0.3", "Linux", "linux"),
			assetJSON("uuid-4", "web-4", "10.0.0.4", "Linux", "linux"),
		),
		4: searchPage(5,
			assetJSON("uuid-5", "web-5", "10.0.0.5", "Linux", "linux"),
		),
	}
	f, sess := loginWithServer(t, "", pagedAssetsHandler(t, pages))
	assets, err := sess.ListAssets(context.Background(), "web", 1)
	if err != nil {
		t.Fatalf("ListAssets(search): %v", err)
	}
	if got, want := assetIDs(assets), []string{"uuid-1", "uuid-2", "uuid-3", "uuid-4", "uuid-5"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asset IDs = %v, want %v", got, want)
	}
	recs := f.requestsTo(http.MethodGet, assetsPath)
	if len(recs) != 3 {
		t.Fatalf("asset requests = %d, want 3 (search ignores limit and walks every page)", len(recs))
	}
	for _, rec := range recs {
		if got := rec.query.Get("search"); got != "web" {
			t.Errorf("search = %q, want web", got)
		}
	}
}

func TestListAssetsBareListResponse(t *testing.T) {
	list := []any{
		assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
		assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
	}
	f, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusOK, list)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	assets, err := sess.ListAssets(context.Background(), "", 1)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if got, want := assetIDs(assets), []string{"uuid-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asset IDs = %v, want %v", got, want)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
		t.Errorf("asset requests = %d, want 1", n)
	}

	// A bare list with a non-empty keyword still yields every entry because
	// limit is ignored for searches.
	assets, err = sess.ListAssets(context.Background(), "web", 0)
	if err != nil {
		t.Fatalf("ListAssets(search): %v", err)
	}
	if got, want := assetIDs(assets), []string{"uuid-1", "uuid-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asset IDs = %v, want %v", got, want)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 2 {
		t.Errorf("asset requests = %d, want 2", n)
	}
}

func TestListAssetsPaginationStopConditions(t *testing.T) {
	pagesTwo := searchPage(2,
		assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
		assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
	)
	cases := []struct {
		name       string
		pages      map[int]map[string]any
		wantIDs    []string
		wantReqCnt int
	}{
		{
			name: "empty page stops despite large count",
			pages: map[int]map[string]any{
				0: {"count": 99, "results": []any{}},
			},
			wantIDs:    []string{},
			wantReqCnt: 1,
		},
		{
			name: "count reached within first page",
			pages: map[int]map[string]any{
				0: pagesTwo,
			},
			wantIDs:    []string{"uuid-1", "uuid-2"},
			wantReqCnt: 1,
		},
		{
			name: "missing count ends after one page",
			pages: map[int]map[string]any{
				0: {"results": []any{
					assetJSON("uuid-1", "web-1", "10.0.0.1", "Linux", "linux"),
					assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
				}},
			},
			wantIDs:    []string{"uuid-1", "uuid-2"},
			wantReqCnt: 1,
		},
		{
			name: "null results stops",
			pages: map[int]map[string]any{
				0: {"count": 10, "results": nil},
			},
			wantIDs:    []string{},
			wantReqCnt: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, sess := loginWithServer(t, "", pagedAssetsHandler(t, tc.pages))
			assets, err := sess.ListAssets(context.Background(), "", 10)
			if err != nil {
				t.Fatalf("ListAssets: %v", err)
			}
			if got := assetIDs(assets); !reflect.DeepEqual(got, tc.wantIDs) {
				t.Errorf("asset IDs = %v, want %v", got, tc.wantIDs)
			}
			if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != tc.wantReqCnt {
				t.Errorf("asset requests = %d, want %d", n, tc.wantReqCnt)
			}
		})
	}
}

func TestListAssetsMalformedResponses(t *testing.T) {
	cases := []struct {
		name    string
		payload any
		detail  string
	}{
		{name: "results not array", payload: map[string]any{"results": "nope"}, detail: "results is not a JSON array"},
		{name: "non-object results entry", payload: map[string]any{"results": []any{"nope"}}, detail: "entry is not a JSON object"},
		{name: "non-object bare entry", payload: []any{"nope"}, detail: "entry is not a JSON object"},
		{name: "top-level scalar", payload: "nope", detail: "response is not a JSON object or array"},
		{name: "top-level number", payload: 42, detail: "response is not a JSON object or array"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				if r.Method == http.MethodGet && r.URL.Path == assetsPath {
					writeJSON(w, http.StatusOK, tc.payload)
					return
				}
				http.NotFound(w, r)
			})
			_, err := sess.ListAssets(context.Background(), "", 5)
			assertAPIError(t, err, http.StatusOK, "unexpected response shape: "+tc.detail)
		})
	}
}

func TestListAssetsFieldMapping(t *testing.T) {
	results := []any{
		assetJSON("uuid-1", "web-1", "10.0.0.1",
			map[string]any{"name": "Linux", "id": "p1"},
			map[string]any{"value": "host", "label": "Host"}),
		assetJSON("uuid-2", "web-2", "10.0.0.2", "Linux", "linux"),
		assetJSON("uuid-3", "web-3", "10.0.0.3",
			map[string]any{"value": "Windows"},
			map[string]any{"name": "windows"}),
		assetJSON("uuid-4", "web-4", "10.0.0.4", nil, nil),
	}
	_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusOK, map[string]any{"count": len(results), "results": results})
			return
		}
		http.NotFound(w, r)
	})
	assets, err := sess.ListAssets(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	want := []Asset{
		{ID: "uuid-1", Name: "web-1", Address: "10.0.0.1", Platform: "Linux", Type: "host", OrgID: "org-1"},
		{ID: "uuid-2", Name: "web-2", Address: "10.0.0.2", Platform: "Linux", Type: "linux", OrgID: "org-1"},
		{ID: "uuid-3", Name: "web-3", Address: "10.0.0.3", Platform: "Windows", Type: "windows", OrgID: "org-1"},
		{ID: "uuid-4", Name: "web-4", Address: "10.0.0.4", OrgID: "org-1"},
	}
	if !reflect.DeepEqual(assets, want) {
		t.Errorf("assets =\n%+v\nwant\n%+v", assets, want)
	}
}

func TestObjectOrString(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{name: "nil", in: nil, want: ""},
		{name: "string", in: "Linux", want: "Linux"},
		{name: "object name", in: map[string]any{"name": "Linux"}, want: "Linux"},
		{name: "object value", in: map[string]any{"value": "linux"}, want: "linux"},
		{name: "object label", in: map[string]any{"label": "Host"}, want: "Host"},
		{name: "name preferred", in: map[string]any{"name": "Name", "value": "Value", "label": "Label"}, want: "Name"},
		{name: "empty name falls back to value", in: map[string]any{"name": "", "value": "v"}, want: "v"},
		{name: "unusable object", in: map[string]any{"other": "x"}, want: ""},
		{name: "number", in: float64(42), want: "42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := objectOrString(tc.in); got != tc.want {
				t.Errorf("objectOrString(%#v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSelectAccount(t *testing.T) {
	cases := []struct {
		name     string
		accounts []map[string]any
		want     string
	}{
		{name: "nil", accounts: nil, want: "@INPUT"},
		{name: "empty", accounts: []map[string]any{}, want: "@INPUT"},
		{
			name: "user alias preferred regardless of order",
			accounts: []map[string]any{
				{"alias": "gcszhn", "username": "gcszhn", "name": "gcszhn"},
				{"alias": "@USER", "username": "dynamic", "name": "Dynamic user"},
			},
			want: "@USER",
		},
		{
			name:     "named alias",
			accounts: []map[string]any{{"alias": "gcszhn", "username": "gcszhn"}},
			want:     "gcszhn",
		},
		{
			name:     "username fallback when alias empty",
			accounts: []map[string]any{{"alias": "", "username": "bob"}},
			want:     "bob",
		},
		{
			name:     "first account fallback when only @ alias",
			accounts: []map[string]any{{"alias": "@ANON", "username": ""}},
			want:     "@ANON",
		},
		{
			name: "username wins over @-prefixed alias",
			accounts: []map[string]any{
				{"alias": "@ANON", "username": "bob"},
			},
			want: "bob",
		},
		{
			name: "named alias on second account",
			accounts: []map[string]any{
				{"alias": "@ANON", "username": ""},
				{"alias": "gcszhn", "username": "gcszhn"},
			},
			want: "gcszhn",
		},
		{
			name:     "display name is never used",
			accounts: []map[string]any{{"alias": "", "username": "", "name": "Display Name"}},
			want:     "@INPUT",
		},
		{
			// Python only inspects the first entry for its final fallback:
			// first.get("alias", first.get("username", "@INPUT")).
			name:     "first entry without usable fields",
			accounts: []map[string]any{{"name": "only display"}, {"alias": "@ANON"}},
			want:     "@INPUT",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectAccount(tc.accounts); got != tc.want {
				t.Errorf("selectAccount(%v) = %q, want %q", tc.accounts, got, tc.want)
			}
		})
	}
}

func TestSelectProtocol(t *testing.T) {
	cases := []struct {
		name      string
		protocols []map[string]any
		want      string
	}{
		{name: "none", protocols: nil, want: "ssh"},
		{name: "empty", protocols: []map[string]any{}, want: "ssh"},
		{name: "single rdp", protocols: []map[string]any{{"name": "rdp"}}, want: "rdp"},
		{name: "ssh preferred over earlier rdp", protocols: []map[string]any{{"name": "rdp"}, {"name": "ssh"}}, want: "ssh"},
		{name: "case-insensitive ssh", protocols: []map[string]any{{"name": "rdp"}, {"name": "SSH"}}, want: "ssh"},
		{name: "mixed case ssh", protocols: []map[string]any{{"name": "Ssh"}}, want: "ssh"},
		{name: "missing name falls back to ssh", protocols: []map[string]any{{}}, want: "ssh"},
		{name: "empty name falls back to ssh", protocols: []map[string]any{{"name": ""}}, want: "ssh"},
		{name: "first non-ssh wins", protocols: []map[string]any{{"name": "sftp"}, {"name": "rdp"}}, want: "sftp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectProtocol(tc.protocols); got != tc.want {
				t.Errorf("selectProtocol(%v) = %q, want %q", tc.protocols, got, tc.want)
			}
		})
	}
}

func TestResolveAssetExactMatchWins(t *testing.T) {
	searchPages := map[int]map[string]any{
		0: searchPage(2,
			assetJSON("uuid-other", "example-asset-old", "10.0.0.2", "Linux", "linux"),
			assetJSON("uuid-1", "example-asset", "192.0.2.78",
				map[string]any{"name": "Linux"},
				map[string]any{"value": "host"}),
		),
	}
	details := map[string]map[string]any{
		"uuid-1": detailFixture(
			[]map[string]any{
				{"alias": "@USER", "username": "dynamic", "name": "Dynamic user"},
				{"alias": "gcszhn", "username": "gcszhn"},
			},
			[]map[string]any{
				{"name": "ssh", "port": 22},
				{"name": "sftp", "port": 22},
			},
		),
	}
	f, sess := loginWithServer(t, "", resolveHandler(t, searchPages, details))
	asset, err := sess.ResolveAsset(context.Background(), "example-asset", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset: %v", err)
	}
	want := Asset{
		ID:       "uuid-1",
		Name:     "example-asset",
		Address:  "192.0.2.78",
		Platform: "Linux",
		Type:     "host",
		OrgID:    "org-1",
		Account:  "@USER",
		Protocol: "ssh",
	}
	if asset != want {
		t.Errorf("asset = %+v, want %+v", asset, want)
	}

	searchRecs := f.requestsTo(http.MethodGet, assetsPath)
	if len(searchRecs) != 1 {
		t.Fatalf("search requests = %d, want 1", len(searchRecs))
	}
	if got := searchRecs[0].query.Get("search"); got != "example-asset" {
		t.Errorf("search = %q, want example-asset", got)
	}
	if got := searchRecs[0].query.Get("limit"); got != "100" {
		t.Errorf("limit = %q, want 100", got)
	}
	detailRecs := f.requestsTo(http.MethodGet, assetsPath+"uuid-1/")
	if len(detailRecs) != 1 {
		t.Errorf("detail requests for exact match = %d, want 1", len(detailRecs))
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath+"uuid-other/")); n != 0 {
		t.Errorf("detail requests for non-exact result = %d, want 0", n)
	}
}

func TestResolveAssetFirstResultWhenNoExactMatch(t *testing.T) {
	searchPages := map[int]map[string]any{
		0: searchPage(2,
			assetJSON("uuid-2", "db_server", "10.0.0.2", "Linux", "linux"),
			assetJSON("uuid-3", "db_server-2", "10.0.0.3", "Linux", "linux"),
		),
	}
	details := map[string]map[string]any{
		"uuid-2": detailFixture(
			[]map[string]any{{"alias": "gcszhn", "username": "gcszhn"}},
			[]map[string]any{{"name": "ssh"}},
		),
	}
	_, sess := loginWithServer(t, "", resolveHandler(t, searchPages, details))
	asset, err := sess.ResolveAsset(context.Background(), "db", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset: %v", err)
	}
	if asset.ID != "uuid-2" || asset.Name != "db_server" {
		t.Errorf("asset = %+v, want first search hit uuid-2/db_server", asset)
	}
}

func TestResolveAssetExactMatchOnLaterPage(t *testing.T) {
	searchPages := map[int]map[string]any{
		0: searchPage(2, assetJSON("uuid-2", "server-aa", "10.0.0.2", "Linux", "linux")),
		1: searchPage(2, assetJSON("uuid-1", "example-asset", "192.0.2.78", "Linux", "linux")),
	}
	details := map[string]map[string]any{
		"uuid-1": detailFixture(
			[]map[string]any{{"alias": "@USER"}},
			[]map[string]any{{"name": "ssh"}},
		),
	}
	f, sess := loginWithServer(t, "", resolveHandler(t, searchPages, details))
	asset, err := sess.ResolveAsset(context.Background(), "example-asset", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset: %v", err)
	}
	if asset.ID != "uuid-1" || asset.Name != "example-asset" {
		t.Errorf("asset = %+v, want exact match uuid-1 from later page", asset)
	}
	recs := f.requestsTo(http.MethodGet, assetsPath)
	if len(recs) != 2 {
		t.Fatalf("search requests = %d, want 2", len(recs))
	}
	var offsets []int
	for _, rec := range recs {
		offset, _ := strconv.Atoi(rec.query.Get("offset"))
		offsets = append(offsets, offset)
	}
	if want := []int{0, 1}; !reflect.DeepEqual(offsets, want) {
		t.Errorf("search offsets = %v, want %v", offsets, want)
	}
}

func TestResolveAssetNotFound(t *testing.T) {
	f, sess := loginWithServer(t, "", resolveHandler(t, map[int]map[string]any{}, map[string]map[string]any{}))
	_, err := sess.ResolveAsset(context.Background(), "ghost", "", "")
	var notFound *AssetNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("expected *AssetNotFoundError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrAssetNotFound) {
		t.Errorf("errors.Is(err, ErrAssetNotFound) = false")
	}
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrAPI) {
		t.Errorf("asset-not-found must not match auth/API sentinels: %v", err)
	}
	if got, want := err.Error(), "No asset found matching 'ghost'."; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if n := len(f.requestsTo(http.MethodGet, assetsPath)); n != 1 {
		t.Errorf("search requests = %d, want 1", n)
	}
}

func TestResolveAssetSelectionAndOverrides(t *testing.T) {
	searchPages := map[int]map[string]any{
		0: searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")),
	}
	details := map[string]map[string]any{
		"uuid-1": detailFixture(
			[]map[string]any{
				{"alias": "@USER", "username": "dynamic", "name": "Dynamic user"},
				{"alias": "gcszhn", "username": "gcszhn"},
			},
			[]map[string]any{
				{"name": "rdp"},
				{"name": "SSH"},
			},
		),
	}
	_, sess := loginWithServer(t, "", resolveHandler(t, searchPages, details))

	cases := []struct {
		name         string
		account      string
		protocol     string
		wantAccount  string
		wantProtocol string
	}{
		{name: "auto selection", wantAccount: "@USER", wantProtocol: "ssh"},
		{name: "explicit overrides win", account: "gcszhn", protocol: "sftp", wantAccount: "gcszhn", wantProtocol: "sftp"},
		{name: "account override only", account: "custom", wantAccount: "custom", wantProtocol: "ssh"},
		{name: "protocol override only", protocol: "rdp", wantAccount: "@USER", wantProtocol: "rdp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asset, err := sess.ResolveAsset(context.Background(), "web", tc.account, tc.protocol)
			if err != nil {
				t.Fatalf("ResolveAsset: %v", err)
			}
			if asset.Account != tc.wantAccount {
				t.Errorf("Account = %q, want %q", asset.Account, tc.wantAccount)
			}
			if asset.Protocol != tc.wantProtocol {
				t.Errorf("Protocol = %q, want %q", asset.Protocol, tc.wantProtocol)
			}
		})
	}
}

func TestResolveAssetDetailDefaultSelections(t *testing.T) {
	cases := []struct {
		name         string
		detail       map[string]any
		wantAccount  string
		wantProtocol string
	}{
		{
			name:         "empty detail",
			detail:       map[string]any{},
			wantAccount:  "@INPUT",
			wantProtocol: "ssh",
		},
		{
			name: "null perms",
			detail: map[string]any{
				"permed_accounts":  nil,
				"permed_protocols": nil,
			},
			wantAccount:  "@INPUT",
			wantProtocol: "ssh",
		},
		{
			name: "non-ssh protocol first",
			detail: detailFixture(
				[]map[string]any{{"alias": "@USER"}},
				[]map[string]any{{"name": "rdp"}},
			),
			wantAccount:  "@USER",
			wantProtocol: "rdp",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			searchPages := map[int]map[string]any{
				0: searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")),
			}
			_, sess := loginWithServer(t, "", resolveHandler(t, searchPages, map[string]map[string]any{"uuid-1": tc.detail}))
			asset, err := sess.ResolveAsset(context.Background(), "web", "", "")
			if err != nil {
				t.Fatalf("ResolveAsset: %v", err)
			}
			if asset.Account != tc.wantAccount || asset.Protocol != tc.wantProtocol {
				t.Errorf("account/protocol = %q/%q, want %q/%q",
					asset.Account, asset.Protocol, tc.wantAccount, tc.wantProtocol)
			}
		})
	}
}

func TestResolveAssetDetailNoContent(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == authLoginPath:
			writeJSON(w, http.StatusCreated, map[string]any{"token": testBearer})
		case r.Method == http.MethodGet && r.URL.Path == formLoginPath:
			setCSRFCookie(w)
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.Method == http.MethodPost && r.URL.Path == formLoginPath:
			setSessionCookie(w)
			_, _ = w.Write([]byte("<html>ok</html>"))
		case r.Method == http.MethodGet && r.URL.Path == assetsPath:
			writeJSON(w, http.StatusOK, searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")))
		case r.Method == http.MethodGet && r.URL.Path == assetsPath+"uuid-1/":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	asset, err := sess.ResolveAsset(context.Background(), "web", "", "")
	if err != nil {
		t.Fatalf("ResolveAsset: %v", err)
	}
	if asset.Account != "@INPUT" || asset.Protocol != "ssh" {
		t.Errorf("account/protocol = %q/%q, want @INPUT/ssh", asset.Account, asset.Protocol)
	}
}

func TestResolveAssetEmptyID(t *testing.T) {
	f := newFakeServer(t, authHandler(t, func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
		if r.Method == http.MethodGet && r.URL.Path == assetsPath {
			writeJSON(w, http.StatusOK, map[string]any{
				"count":   1,
				"results": []any{map[string]any{"name": "web", "address": "10.0.0.1"}},
			})
			return
		}
		t.Errorf("unexpected detail request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	sess, err := Login(context.Background(), testConfig(f.baseURL(), ""), LoginOptions{DisableAuthCache: true})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = sess.ResolveAsset(context.Background(), "web", "", "")
	var assetErr *AssetError
	if !errors.As(err, &assetErr) {
		t.Fatalf("expected *AssetError, got %T: %v", err, err)
	}
	if errors.Is(err, ErrAssetNotFound) {
		t.Errorf("missing-id asset must not match ErrAssetNotFound: %v", err)
	}
	if !strings.Contains(err.Error(), "missing an id") {
		t.Errorf("unexpected message: %v", err)
	}
	if len(f.records()) != 4 {
		t.Errorf("total requests = %d, want 4 (no detail request)", len(f.records()))
	}
}

func TestResolveAssetDetailAPIErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		check  func(t *testing.T, err error)
	}{
		{
			name:   "401 detail",
			status: http.StatusUnauthorized,
			check: func(t *testing.T, err error) {
				assertAuthError(t, err, http.StatusUnauthorized, "unauthorized (HTTP 401)")
			},
		},
		{
			name:   "404 detail",
			status: http.StatusNotFound,
			check: func(t *testing.T, err error) {
				assertAPIError(t, err, http.StatusNotFound, "failed (HTTP 404)")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == assetsPath:
					writeJSON(w, http.StatusOK, searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")))
				case r.Method == http.MethodGet && r.URL.Path == assetsPath+"uuid-1/":
					writeJSON(w, tc.status, map[string]any{"detail": "boom"})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})
			_, err := sess.ResolveAsset(context.Background(), "web", "", "")
			tc.check(t, err)
		})
	}
}

func TestResolveAssetMalformedDetail(t *testing.T) {
	cases := []struct {
		name    string
		payload any
		detail  string
	}{
		{
			name:    "accounts not array",
			payload: map[string]any{"permed_accounts": "nope"},
			detail:  "permed_accounts is not a JSON array",
		},
		{
			name:    "accounts non-object entry",
			payload: map[string]any{"permed_accounts": []any{"nope"}},
			detail:  "permed_accounts contains a non-object entry",
		},
		{
			name:    "protocols not array",
			payload: map[string]any{"permed_protocols": map[string]any{"name": "ssh"}},
			detail:  "permed_protocols is not a JSON array",
		},
		{
			name:    "protocols non-object entry",
			payload: map[string]any{"permed_protocols": []any{map[string]any{"name": "ssh"}, "nope"}},
			detail:  "permed_protocols contains a non-object entry",
		},
		{
			name:    "detail not an object",
			payload: []any{"nope"},
			detail:  "expected a JSON object",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := loginWithServer(t, "", func(w http.ResponseWriter, r *http.Request, rec requestRecord) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == assetsPath:
					writeJSON(w, http.StatusOK, searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")))
				case r.Method == http.MethodGet && r.URL.Path == assetsPath+"uuid-1/":
					writeJSON(w, http.StatusOK, tc.payload)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})
			_, err := sess.ResolveAsset(context.Background(), "web", "", "")
			assertAPIError(t, err, http.StatusOK, "unexpected response shape: "+tc.detail)
		})
	}
}
