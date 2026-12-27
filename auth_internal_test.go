package jms

import (
	"context"
	"errors"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// stubPublicSession is a minimal public Session implementation used to test
// the boundary adapters in both directions without any network I/O.
type stubPublicSession struct {
	baseURL   string
	sessionID string
	assets    []Asset
	asset     Asset
	token     Token
	err       error

	gotKeyword       string
	gotLimit         int
	gotName          string
	gotAccount       string
	gotProtocol      string
	gotAsset         Asset
	gotTokenProtocol string
	gotTokenMethod   string
}

func (s *stubPublicSession) BaseURL() string   { return s.baseURL }
func (s *stubPublicSession) SessionID() string { return s.sessionID }

func (s *stubPublicSession) ListAssets(ctx context.Context, keyword string, limit int) ([]Asset, error) {
	s.gotKeyword, s.gotLimit = keyword, limit
	if s.err != nil {
		return nil, s.err
	}
	return s.assets, nil
}

func (s *stubPublicSession) ResolveAsset(ctx context.Context, name, account, protocol string) (Asset, error) {
	s.gotName, s.gotAccount, s.gotProtocol = name, account, protocol
	if s.err != nil {
		return Asset{}, s.err
	}
	return s.asset, nil
}

func (s *stubPublicSession) CreateConnectionToken(ctx context.Context, asset Asset, protocol, connectMethod string) (Token, error) {
	s.gotAsset, s.gotTokenProtocol, s.gotTokenMethod = asset, protocol, connectMethod
	if s.err != nil {
		return Token{}, s.err
	}
	return s.token, nil
}

func TestInternalSessionAdapter(t *testing.T) {
	ctx := context.Background()
	wantAsset := Asset{
		ID:       "asset-1",
		Name:     "web-01",
		Address:  "10.0.0.11",
		Platform: "Linux",
		Type:     "Linux",
		OrgID:    "org-1",
		Account:  "@USER",
		Protocol: "ssh",
	}
	stub := &stubPublicSession{
		baseURL:   "https://jump.example.com",
		sessionID: "session-1",
		assets:    []Asset{wantAsset},
		asset:     wantAsset,
		token:     Token{ID: "tok-1", Value: "tok-value"},
	}
	adapter := internalSession{session: stub}

	if got := adapter.BaseURL(); got != stub.baseURL {
		t.Errorf("BaseURL() = %q, want %q", got, stub.baseURL)
	}
	if got := adapter.SessionID(); got != stub.sessionID {
		t.Errorf("SessionID() = %q, want %q", got, stub.sessionID)
	}

	assets, err := adapter.ListAssets(ctx, "web", 5)
	if err != nil {
		t.Fatalf("internalSession.ListAssets: %v", err)
	}
	if stub.gotKeyword != "web" || stub.gotLimit != 5 {
		t.Errorf("ListAssets forwarded keyword=%q limit=%d, want web/5", stub.gotKeyword, stub.gotLimit)
	}
	if len(assets) != 1 || assets[0] != assetToInternal(wantAsset) {
		t.Errorf("ListAssets converted = %+v, want %+v", assets, assetToInternal(wantAsset))
	}

	resolved, err := adapter.ResolveAsset(ctx, "web-01", "@USER", "ssh")
	if err != nil {
		t.Fatalf("internalSession.ResolveAsset: %v", err)
	}
	if stub.gotName != "web-01" || stub.gotAccount != "@USER" || stub.gotProtocol != "ssh" {
		t.Errorf("ResolveAsset forwarded name=%q account=%q protocol=%q", stub.gotName, stub.gotAccount, stub.gotProtocol)
	}
	if resolved != assetToInternal(wantAsset) {
		t.Errorf("ResolveAsset converted = %+v, want %+v", resolved, assetToInternal(wantAsset))
	}

	internalAsset := jumpserver.Asset{
		ID:       "asset-2",
		Name:     "db-01",
		Address:  "10.0.0.12",
		Platform: "Linux",
		Type:     "Linux",
		OrgID:    "org-2",
		Account:  "deploy",
		Protocol: "ssh",
	}
	token, err := adapter.CreateConnectionToken(ctx, internalAsset, "ssh", "web_sftp")
	if err != nil {
		t.Fatalf("internalSession.CreateConnectionToken: %v", err)
	}
	if token != (jumpserver.Token{ID: "tok-1", Value: "tok-value"}) {
		t.Errorf("CreateConnectionToken = %+v", token)
	}
	if stub.gotAsset != assetFromInternal(internalAsset) {
		t.Errorf("CreateConnectionToken forwarded asset = %+v, want %+v", stub.gotAsset, assetFromInternal(internalAsset))
	}
	if stub.gotTokenProtocol != "ssh" || stub.gotTokenMethod != "web_sftp" {
		t.Errorf("CreateConnectionToken forwarded protocol=%q method=%q, want ssh/web_sftp", stub.gotTokenProtocol, stub.gotTokenMethod)
	}

	// Errors from the public session must pass through unwrapped so their
	// public sentinels/types remain classifiable.
	boom := errors.New("stub session failure")
	stub.err = boom
	if _, err := adapter.ListAssets(ctx, "", 1); !errors.Is(err, boom) {
		t.Errorf("ListAssets error = %v, want stub error", err)
	}
	if _, err := adapter.ResolveAsset(ctx, "x", "", ""); !errors.Is(err, boom) {
		t.Errorf("ResolveAsset error = %v, want stub error", err)
	}
	if _, err := adapter.CreateConnectionToken(ctx, internalAsset, "", ""); !errors.Is(err, boom) {
		t.Errorf("CreateConnectionToken error = %v, want stub error", err)
	}
}

func TestWrapInternalSession(t *testing.T) {
	ctx := context.Background()
	want := jumpserver.Asset{
		ID:       "asset-1",
		Name:     "web-01",
		Address:  "10.0.0.11",
		Platform: "Linux",
		Type:     "Linux",
		OrgID:    "org-1",
		Account:  "@USER",
		Protocol: "ssh",
	}
	inner := &stubInternalSession{
		assets: []jumpserver.Asset{want},
		asset:  want,
		token:  jumpserver.Token{ID: "tok-1", Value: "tok-value"},
	}
	wrapped := wrapInternalSession(inner)
	if wrapped == nil {
		t.Fatal("wrapInternalSession returned nil for a non-nil session")
	}
	if wrapInternalSession(nil) != nil {
		t.Error("wrapInternalSession(nil) returned a non-nil Session")
	}
	if got := wrapped.BaseURL(); got != inner.baseURL {
		t.Errorf("BaseURL() = %q, want %q", got, inner.baseURL)
	}
	if got := wrapped.SessionID(); got != inner.sessionID {
		t.Errorf("SessionID() = %q, want %q", got, inner.sessionID)
	}
	assets, err := wrapped.ListAssets(ctx, "web", 4)
	if err != nil {
		t.Fatalf("wrapped.ListAssets: %v", err)
	}
	if len(assets) != 1 || assets[0] != assetFromInternal(want) {
		t.Errorf("wrapped.ListAssets = %+v, want %+v", assets, assetFromInternal(want))
	}
	publicAsset, err := wrapped.ResolveAsset(ctx, "web-01", "", "")
	if err != nil {
		t.Fatalf("wrapped.ResolveAsset: %v", err)
	}
	if publicAsset != assetFromInternal(want) {
		t.Errorf("wrapped.ResolveAsset = %+v, want %+v", publicAsset, assetFromInternal(want))
	}
	token, err := wrapped.CreateConnectionToken(ctx, assetFromInternal(want), "ssh", "web_cli")
	if err != nil {
		t.Fatalf("wrapped.CreateConnectionToken: %v", err)
	}
	if token != (Token{ID: "tok-1", Value: "tok-value"}) {
		t.Errorf("wrapped.CreateConnectionToken = %+v", token)
	}
	if inner.gotAsset != want {
		t.Errorf("wrapped forwarded asset = %+v, want %+v", inner.gotAsset, want)
	}
	if inner.gotProtocol != "ssh" || inner.gotMethod != "web_cli" {
		t.Errorf("wrapped forwarded protocol=%q method=%q, want ssh/web_cli", inner.gotProtocol, inner.gotMethod)
	}

	// An error from the internal session is preserved for classification.
	boom := errors.New("internal session failure")
	inner.err = boom
	if _, err := wrapped.ListAssets(ctx, "", 1); !errors.Is(err, boom) {
		t.Errorf("wrapped ListAssets error = %v, want inner error", err)
	}
}

// stubInternalSession is a minimal internal jumpserver.Session implementation.
type stubInternalSession struct {
	baseURL   string
	sessionID string
	assets    []jumpserver.Asset
	asset     jumpserver.Asset
	token     jumpserver.Token
	err       error

	gotAsset    jumpserver.Asset
	gotProtocol string
	gotMethod   string
}

func (s *stubInternalSession) BaseURL() string   { return s.baseURL }
func (s *stubInternalSession) SessionID() string { return s.sessionID }

func (s *stubInternalSession) ListAssets(ctx context.Context, keyword string, limit int) ([]jumpserver.Asset, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.assets, nil
}

func (s *stubInternalSession) ResolveAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	if s.err != nil {
		return jumpserver.Asset{}, s.err
	}
	return s.asset, nil
}

func (s *stubInternalSession) CreateConnectionToken(ctx context.Context, asset jumpserver.Asset, protocol, connectMethod string) (jumpserver.Token, error) {
	s.gotAsset, s.gotProtocol, s.gotMethod = asset, protocol, connectMethod
	if s.err != nil {
		return jumpserver.Token{}, s.err
	}
	return s.token, nil
}
