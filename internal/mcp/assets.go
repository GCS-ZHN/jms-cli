package mcp

import (
	"context"
	"fmt"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ls implements jms_ls: list authorized assets, or search all pages when
// keyword is non-empty. A fresh login is performed for this call only.
func (t *toolset) ls(ctx context.Context, _ *sdk.CallToolRequest, in lsInput) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()
	store, err := t.openStore(t.configPath(in.ConfigPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	server, err := t.resolveServer(store, optionalString(in.Server), scrub)
	if err != nil {
		return t.fail(scrub, err)
	}
	session, err := t.authenticate(ctx, server, scrub)
	if err != nil {
		return t.fail(scrub, err)
	}

	// The session contract makes a non-empty keyword search every page and
	// ignore limit; an empty keyword lists at most the default limit of 50.
	keyword := optionalString(in.Keyword)
	assets, err := session.ListAssets(ctx, keyword, defaultListLimit)
	if err != nil {
		return t.fail(scrub, fmt.Errorf("list assets on server %q: %w", server.Name, err))
	}
	if len(assets) == 0 {
		return textResult("No assets found."), nil, nil
	}
	lines := make([]string, 0, len(assets))
	for _, asset := range assets {
		lines = append(lines, asset.Name+"  "+asset.Address+"  "+asset.Platform)
	}
	return textResult(strings.Join(lines, "\n")), nil, nil
}

// resolveAsset implements jms_resolve_asset. A fresh login and asset
// resolution are performed for this call only.
func (t *toolset) resolveAsset(ctx context.Context, _ *sdk.CallToolRequest, in resolveAssetInput) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()
	store, err := t.openStore(t.configPath(in.ConfigPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	ep, err := t.resolveEndpoint(ctx, store, optionalString(in.Server), in.Asset, scrub, "")
	if err != nil {
		return t.fail(scrub, err)
	}
	return textResult(fmt.Sprintf(
		"name: %s\naddress: %s\naccount: %s\nprotocol: %s",
		ep.asset.Name, ep.asset.Address, ep.asset.Account, ep.asset.Protocol,
	)), nil, nil
}
