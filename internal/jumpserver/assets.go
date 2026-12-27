package jumpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const assetsPath = "/api/v1/perms/users/self/assets/"

// ListAssets returns authorized assets from
// /api/v1/perms/users/self/assets/.
//
// When keyword is non-empty it is sent as the search parameter and every
// result page is fetched; limit is ignored. When keyword is empty, pages are
// fetched lazily and at most limit assets are returned; no page beyond the
// cap is requested. A limit <= 0 with an empty keyword returns an empty slice
// without issuing a request.
//
// Account and Protocol are left empty on list results; they are only
// populated by ResolveAsset from the asset detail's permed accounts and
// protocols.
func (s *session) ListAssets(ctx context.Context, keyword string, limit int) ([]Asset, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if keyword != "" {
		assets := make([]Asset, 0)
		err := s.walkPages(ctx, assetsPath, url.Values{"search": {keyword}}, func(raw map[string]any) bool {
			assets = append(assets, assetFromRaw(raw, ""))
			return true
		})
		if err != nil {
			return nil, err
		}
		return assets, nil
	}
	if limit <= 0 {
		return []Asset{}, nil
	}
	capacity := limit
	if capacity > pageSize {
		capacity = pageSize
	}
	assets := make([]Asset, 0, capacity)
	remaining := limit
	err := s.walkPages(ctx, assetsPath, nil, func(raw map[string]any) bool {
		assets = append(assets, assetFromRaw(raw, ""))
		remaining--
		return remaining > 0
	})
	if err != nil {
		return nil, err
	}
	return assets, nil
}

// ResolveAsset searches for an asset by name, fetches its detail and selects
// the account alias and protocol.
//
// An exact name match wins; otherwise the first search result is used. When
// account is empty the alias is selected from permed_accounts in this order:
// "@USER", the first non-"@" alias (falling back to username), the first
// account, and finally "@INPUT". When protocol is empty, "ssh" is preferred
// (case-insensitively) and otherwise the first permed protocol is used; no
// protocols means "ssh". Non-empty account or protocol arguments override
// selection.
//
// No matching asset returns *AssetNotFoundError (matching ErrAssetNotFound).
// API failures keep their *APIError/*AuthError classification.
func (s *session) ResolveAsset(ctx context.Context, name, account, protocol string) (Asset, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	matches := make([]map[string]any, 0)
	err := s.walkPages(ctx, assetsPath, url.Values{"search": {name}}, func(raw map[string]any) bool {
		matches = append(matches, raw)
		return true
	})
	if err != nil {
		return Asset{}, err
	}
	if len(matches) == 0 {
		return Asset{}, &AssetNotFoundError{Name: name}
	}

	// An exact name match wins over the first search hit.
	target := matches[0]
	for _, candidate := range matches {
		if candidateName, ok := candidate["name"].(string); ok && candidateName == name {
			target = candidate
			break
		}
	}

	assetID := scalarString(target["id"])
	if assetID == "" {
		return Asset{}, &AssetError{
			Name:    name,
			Message: fmt.Sprintf("Asset %q is missing an id in the search result.", name),
		}
	}

	detailPath := assetsPath + url.PathEscape(assetID) + "/"
	data, status, err := s.apiCall(ctx, http.MethodGet, detailPath, nil, nil)
	if err != nil {
		return Asset{}, err
	}
	detail, ok := data.(map[string]any)
	if !ok {
		return Asset{}, &APIError{
			Method:     http.MethodGet,
			Path:       detailPath,
			StatusCode: status,
			Message:    fmt.Sprintf("API GET %s: unexpected response shape: expected a JSON object", detailPath),
		}
	}
	perms, err := objectArray(detail, "permed_accounts")
	if err != nil {
		return Asset{}, &APIError{
			Method:     http.MethodGet,
			Path:       detailPath,
			StatusCode: status,
			Message:    fmt.Sprintf("API GET %s: unexpected response shape: %s", detailPath, err.Error()),
		}
	}
	protocols, err := objectArray(detail, "permed_protocols")
	if err != nil {
		return Asset{}, &APIError{
			Method:     http.MethodGet,
			Path:       detailPath,
			StatusCode: status,
			Message:    fmt.Sprintf("API GET %s: unexpected response shape: %s", detailPath, err.Error()),
		}
	}

	selectedAccount := account
	if selectedAccount == "" {
		selectedAccount = selectAccount(perms)
	}
	selectedProtocol := protocol
	if selectedProtocol == "" {
		selectedProtocol = selectProtocol(protocols)
	}

	asset := assetFromRaw(target, name)
	asset.Account = selectedAccount
	asset.Protocol = selectedProtocol
	return asset, nil
}

// selectAccount chooses the connection-token account alias. The connection
// token API requires the alias (for example "@USER"), never the display name:
// "@USER" wins first; then the first non-"@" alias, falling back to a non-"@"
// username; then the first account's alias or username; finally "@INPUT".
func selectAccount(accounts []map[string]any) string {
	if len(accounts) == 0 {
		return "@INPUT"
	}
	for _, account := range accounts {
		if alias := scalarString(account["alias"]); alias == "@USER" {
			return "@USER"
		}
	}
	for _, account := range accounts {
		alias := scalarString(account["alias"])
		username := scalarString(account["username"])
		if alias != "" && !strings.HasPrefix(alias, "@") {
			return alias
		}
		if username != "" && !strings.HasPrefix(username, "@") {
			return username
		}
	}
	first := accounts[0]
	if alias := scalarString(first["alias"]); alias != "" {
		return alias
	}
	if username := scalarString(first["username"]); username != "" {
		return username
	}
	return "@INPUT"
}

// selectProtocol chooses the connection protocol, preferring SSH.
func selectProtocol(protocols []map[string]any) string {
	if len(protocols) == 0 {
		return "ssh"
	}
	for _, protocol := range protocols {
		if strings.EqualFold(scalarString(protocol["name"]), "ssh") {
			return "ssh"
		}
	}
	if name := scalarString(protocols[0]["name"]); name != "" {
		return name
	}
	return "ssh"
}

// assetFromRaw maps raw asset JSON to the Asset contract. fallbackName is used
// only when the payload has no "name" key. Platform and type may be JSON
// objects or scalar strings; both are handled defensively.
func assetFromRaw(raw map[string]any, fallbackName string) Asset {
	assetName := fallbackName
	if name, ok := raw["name"]; ok {
		assetName = scalarString(name)
	}
	return Asset{
		ID:       scalarString(raw["id"]),
		Name:     assetName,
		Address:  scalarString(raw["address"]),
		Platform: objectOrString(raw["platform"]),
		Type:     objectOrString(raw["type"]),
		OrgID:    scalarString(raw["org_id"]),
	}
}

// objectOrString returns a scalar string value as-is, or the first non-empty
// name/value/label field of a JSON object. Other values are converted to
// their string form.
func objectOrString(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case map[string]any:
		for _, key := range []string{"name", "value", "label"} {
			if text := scalarString(value[key]); text != "" {
				return text
			}
		}
		return ""
	default:
		return scalarString(value)
	}
}

// scalarString converts a decoded JSON scalar to a string; nil and objects
// without a usable scalar render as empty or via fmt.Sprint.
func scalarString(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(value)
	default:
		return fmt.Sprint(value)
	}
}

// objectArray extracts an optional array of JSON objects from a detail map.
// A missing or null field is an empty array.
func objectArray(detail map[string]any, key string) ([]map[string]any, error) {
	value, ok := detail[key]
	if !ok || value == nil {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a JSON array", key)
	}
	objects := make([]map[string]any, 0, len(items))
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s contains a non-object entry", key)
		}
		objects = append(objects, object)
	}
	return objects, nil
}
