package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

// sftpUpload implements jms_sftp_upload: local src -> remote asset:dst.
func (t *toolset) sftpUpload(ctx context.Context, _ *sdk.CallToolRequest, in sftpUploadInput) (*sdk.CallToolResult, any, error) {
	return t.sftpDirect(ctx, in.Asset, in.Src, in.Dst, true, optionalString(in.Server), in.ConfigPath)
}

// sftpDownload implements jms_sftp_download: remote asset:src -> local dst.
func (t *toolset) sftpDownload(ctx context.Context, _ *sdk.CallToolRequest, in sftpDownloadInput) (*sdk.CallToolResult, any, error) {
	return t.sftpDirect(ctx, in.Asset, in.Src, in.Dst, false, optionalString(in.Server), in.ConfigPath)
}

// sftpDirect performs one fresh direct transfer.
//
// The asset is resolved before transfer.Direct is called, exactly as Python's
// sftp_transfer does. The transfer options are the library defaults: workers,
// chunk policy, split policy, threshold, retries and chroot are left to the
// engine (4 workers, FULL/SEEK, MD5 verification on, chroot "/" = no
// translation), matching sftp_transfer's Python defaults.
func (t *toolset) sftpDirect(
	ctx context.Context,
	assetName, src, dst string,
	upload bool,
	serverAlias string,
	configPath *string,
) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()
	store, err := t.openStore(t.configPath(configPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	ep, err := t.resolveEndpoint(ctx, store, serverAlias, assetName, scrub, "")
	if err != nil {
		return t.fail(scrub, err)
	}

	spec := transfer.TransferSpec{
		Asset:    assetName,
		Server:   serverAlias,
		IsUpload: upload,
	}
	direction, verb := "download", "downloaded"
	if upload {
		// Python TransferSpec(is_upload=True): remote_path=dst, local_path=src.
		spec.LocalPath, spec.RemotePath = src, dst
		direction, verb = "upload", "uploaded"
	} else {
		// Python TransferSpec(is_upload=False): remote_path=src, local_path=dst.
		spec.RemotePath, spec.LocalPath = src, dst
	}

	if _, err := t.deps.Direct(ctx, ep.session, ep.asset, spec, transfer.Options{}); err != nil {
		return t.fail(scrub, fmt.Errorf("sftp %s: %w", direction, err))
	}
	if upload {
		return textResult(fmt.Sprintf("OK: %s %s -> %s:%s", verb, src, assetName, dst)), nil, nil
	}
	return textResult(fmt.Sprintf("OK: %s %s:%s -> %s", verb, assetName, src, dst)), nil, nil
}

// sftpRelay implements jms_sftp_relay: remote assetA:src -> remote assetB:dst.
//
// Both endpoints are resolved and authenticated independently, each with a
// fresh session (even when they name the same server). Empty server aliases
// select the configured default server. transfer.Relay receives the parsed
// spec and the library-default options; it streams between the two endpoints
// without touching local disk.
func (t *toolset) sftpRelay(ctx context.Context, _ *sdk.CallToolRequest, in sftpRelayInput) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()

	parsed, err := transfer.ParseTransferSpec(in.SrcSpec, in.DstSpec)
	if err != nil {
		// Neither side remote is the common "not a relay" mistake; the tool
		// contract specifies the relay-specific message for it. A malformed
		// remote spec keeps the parser's more precise error, matching Python.
		if !strings.Contains(in.SrcSpec, ":") && !strings.Contains(in.DstSpec, ":") {
			return t.fail(scrub, errors.New(relayBothRemoteMessage))
		}
		return t.fail(scrub, err)
	}
	if parsed.Relay == nil {
		// Exactly one remote side parsed as a direct transfer: this tool only
		// accepts a remote-to-remote relay.
		return t.fail(scrub, errors.New(relayBothRemoteMessage))
	}
	spec := *parsed.Relay

	store, err := t.openStore(t.configPath(in.ConfigPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	// Source is authenticated first and destination second; a failure on
	// either side prevents transfer.Relay from being called at all.
	src, err := t.resolveEndpoint(ctx, store, spec.SrcServer, spec.SrcAsset, scrub, "source")
	if err != nil {
		return t.fail(scrub, err)
	}
	dst, err := t.resolveEndpoint(ctx, store, spec.DstServer, spec.DstAsset, scrub, "destination")
	if err != nil {
		return t.fail(scrub, err)
	}

	if _, err := t.deps.Relay(
		ctx,
		src.session, src.asset,
		dst.session, dst.asset,
		spec, transfer.Options{},
	); err != nil {
		return t.fail(scrub, fmt.Errorf("sftp relay: %w", err))
	}
	return textResult(fmt.Sprintf("OK: relayed %s -> %s", in.SrcSpec, in.DstSpec)), nil, nil
}
