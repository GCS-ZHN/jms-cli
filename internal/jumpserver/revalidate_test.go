package jumpserver

import (
	"context"
	"errors"
	"testing"
)

func revalidationSession(t *testing.T, accounts, protocols []map[string]any) Session {
	t.Helper()
	searchPages := map[int]map[string]any{
		0: searchPage(1, assetJSON("uuid-1", "web", "10.0.0.1", "Linux", "linux")),
	}
	_, sess := loginWithServer(t, "", resolveHandler(t, searchPages, map[string]map[string]any{
		"uuid-1": detailFixture(accounts, protocols),
	}))
	return sess
}

func TestRevalidateAssetChecksPermissionList(t *testing.T) {
	sess := revalidationSession(t,
		[]map[string]any{
			{"alias": "@USER", "username": "dynamic"},
			{"alias": "ops", "username": "operator"},
		},
		[]map[string]any{{"name": "SSH"}, {"name": "rdp"}},
	)
	for _, tc := range []struct {
		name, account, protocol string
	}{
		{"alias and ssh", "ops", "ssh"},
		{"username and mixed-case protocol", "operator", "SSH"},
		{"dynamic alias and rdp", "@USER", "rdp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asset, err := sess.(*session).RevalidateAsset(context.Background(), "web", tc.account, tc.protocol)
			if err != nil {
				t.Fatalf("RevalidateAsset: %v", err)
			}
			if asset.ID != "uuid-1" || asset.Account != tc.account || asset.Protocol != tc.protocol {
				t.Fatalf("asset = %+v", asset)
			}
		})
	}

	// ResolveAsset accepts overrides verbatim; it must not be used as proof.
	asset, err := sess.ResolveAsset(context.Background(), "web", "revoked", "telnet")
	if err != nil || asset.Account != "revoked" || asset.Protocol != "telnet" {
		t.Fatalf("ResolveAsset override behavior changed: asset=%+v err=%v", asset, err)
	}
}

func TestRevalidateAssetRejectsRevokedAccountAndProtocol(t *testing.T) {
	sess := revalidationSession(t,
		[]map[string]any{{"alias": "ops", "username": "operator"}},
		[]map[string]any{{"name": "ssh"}},
	)
	for _, tc := range []struct {
		name, account, protocol string
	}{
		{"removed account", "root", "ssh"},
		{"removed protocol", "ops", "rdp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sess.(*session).RevalidateAsset(context.Background(), "web", tc.account, tc.protocol)
			if !errors.Is(err, ErrAssetPermission) {
				t.Fatalf("error = %v, want ErrAssetPermission", err)
			}
		})
	}
}

func TestRevalidateAssetEmptyListsKeepFallbacks(t *testing.T) {
	sess := revalidationSession(t, nil, nil)
	if _, err := sess.(*session).RevalidateAsset(context.Background(), "web", "@INPUT", "ssh"); err != nil {
		t.Fatalf("fallback choices rejected: %v", err)
	}
	if _, err := sess.(*session).RevalidateAsset(context.Background(), "web", "root", "ssh"); !errors.Is(err, ErrAssetPermission) {
		t.Fatalf("non-fallback account accepted with empty list: %v", err)
	}
}
