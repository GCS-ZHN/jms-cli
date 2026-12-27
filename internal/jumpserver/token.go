package jumpserver

import (
	"context"
	"fmt"
	"net/http"
)

const (
	tokenPath                 = "/api/v1/authentication/connection-token/"
	defaultTokenProtocol      = "ssh"
	defaultTokenConnectMethod = "web_cli"
)

// connectionTokenRequest is the JSON body of the connection-token request.
// Field order matches the Python reference.
type connectionTokenRequest struct {
	Asset         string `json:"asset"`
	Account       string `json:"account"`
	Protocol      string `json:"protocol"`
	ConnectMethod string `json:"connect_method"`
}

// CreateConnectionToken creates a one-use KoKo connection token for a
// resolved asset via POST /api/v1/authentication/connection-token/.
//
// Empty protocol and connectMethod default to "ssh" and "web_cli" (the
// terminal/exec contract). SFTP callers pass protocol "ssh" with connectMethod
// "web_sftp"; values are sent unchanged. The token body carries asset.ID and
// asset.Account exactly as given: Account must already be an alias such as
// "@USER" (as selected by ResolveAsset), never a display name. An empty asset
// ID or account is rejected without a request.
//
// Every failure is returned as *ConnectionTokenError (matching
// ErrConnectionToken). When the API call itself failed, Err wraps the
// underlying *AuthError or *APIError so errors.As still classifies it. Errors
// never echo the response body, which may contain a token value.
func (s *session) CreateConnectionToken(ctx context.Context, asset Asset, protocol, connectMethod string) (Token, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if protocol == "" {
		protocol = defaultTokenProtocol
	}
	if connectMethod == "" {
		connectMethod = defaultTokenConnectMethod
	}
	if asset.ID == "" {
		return Token{}, &ConnectionTokenError{
			Message: "Failed to create connection token: asset is missing an id",
		}
	}
	if asset.Account == "" {
		return Token{}, &ConnectionTokenError{
			Message: "Failed to create connection token: asset account alias is empty",
		}
	}

	payload := connectionTokenRequest{
		Asset:         asset.ID,
		Account:       asset.Account,
		Protocol:      protocol,
		ConnectMethod: connectMethod,
	}
	data, status, err := s.apiCall(ctx, http.MethodPost, tokenPath, nil, payload)
	if err != nil {
		return Token{}, &ConnectionTokenError{
			Message: "Failed to create connection token: " + err.Error(),
			Err:     err,
		}
	}
	object, ok := data.(map[string]any)
	if !ok {
		return Token{}, &ConnectionTokenError{
			Message: fmt.Sprintf("Failed to create connection token: unexpected response shape (HTTP %d)", status),
		}
	}
	id := scalarString(object["id"])
	value := scalarString(object["value"])
	if id == "" || value == "" {
		// Never include the response body: it may contain a token value.
		return Token{}, &ConnectionTokenError{
			Message: "Failed to create connection token: response is missing id or value",
		}
	}
	return Token{ID: id, Value: value}, nil
}
