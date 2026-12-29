package transfer

import (
	"runtime"
	"strings"
)

// ParseRemoteSpec parses an "asset[@server]:path" remote specification.
//
// The first colon splits the host part from the path, so '@' or further
// colons inside the path are preserved; the last '@' within the host part
// separates the server alias. A trailing '@' ("host@:/p") yields an empty
// server alias, which means the default server.
//
// It returns the asset name, the server alias (empty for the default) and the
// remote path. Errors wrap ErrInvalidSpec.
func ParseRemoteSpec(spec string) (asset, server, remotePath string, err error) {
	colon := strings.IndexByte(spec, ':')
	if colon < 0 {
		return "", "", "", specErrorf(
			"Invalid remote spec '%s': expected <asset>[@<server>]:<path>", spec)
	}
	host, remotePath := spec[:colon], spec[colon+1:]
	asset, server = host, ""
	if at := strings.LastIndexByte(host, '@'); at > 0 {
		asset = host[:at]
		server = host[at+1:]
	}
	if asset == "" {
		return "", "", "", specErrorf("Invalid remote spec '%s': asset name is empty", spec)
	}
	if remotePath == "" {
		return "", "", "", specErrorf("Invalid remote spec '%s': remote path is empty", spec)
	}
	return asset, server, remotePath, nil
}

// ParseTransferSpec determines the transfer direction from an sftp-style
// "<src> <dst>" argument pair.
//
// A side counts as remote when it contains a colon and is not a Windows-local
// path on Windows: drive-qualified paths ("C:\data" or "C:data") and UNC paths
// ("\\server\share") are local. A one-letter asset name therefore collides
// with a drive letter; use an explicit server alias ("C@server:/path") to
// address it remotely. On macOS and Linux local POSIX paths never contain a
// colon. One remote + one local yields ParsedSpec.Direct (upload when dst is
// remote, download when src is remote); both remote yields ParsedSpec.Relay;
// neither remote is an error wrapping ErrInvalidSpec.
func ParseTransferSpec(src, dst string) (ParsedSpec, error) {
	return parseTransferSpecFor(runtime.GOOS, src, dst)
}

// parseTransferSpecFor is the testable form of ParseTransferSpec for an
// explicit operating system.
func parseTransferSpecFor(goos, src, dst string) (ParsedSpec, error) {
	srcRemote := isRemoteTransferSpec(goos, src)
	dstRemote := isRemoteTransferSpec(goos, dst)

	if !srcRemote && !dstRemote {
		return ParsedSpec{}, specErrorf(
			"Neither argument looks like a remote path. Use <asset>[@server]:<path> for the remote side")
	}

	if srcRemote && dstRemote {
		sAsset, sServer, sPath, err := ParseRemoteSpec(src)
		if err != nil {
			return ParsedSpec{}, err
		}
		dAsset, dServer, dPath, err := ParseRemoteSpec(dst)
		if err != nil {
			return ParsedSpec{}, err
		}
		return ParsedSpec{Relay: &RelaySpec{
			SrcAsset: sAsset, SrcServer: sServer, SrcPath: sPath,
			DstAsset: dAsset, DstServer: dServer, DstPath: dPath,
		}}, nil
	}

	if dstRemote {
		asset, server, remotePath, err := ParseRemoteSpec(dst)
		if err != nil {
			return ParsedSpec{}, err
		}
		return ParsedSpec{Direct: &TransferSpec{
			Asset: asset, Server: server, RemotePath: remotePath,
			LocalPath: src, IsUpload: true,
		}}, nil
	}

	asset, server, remotePath, err := ParseRemoteSpec(src)
	if err != nil {
		return ParsedSpec{}, err
	}
	return ParsedSpec{Direct: &TransferSpec{
		Asset: asset, Server: server, RemotePath: remotePath,
		LocalPath: dst, IsUpload: false,
	}}, nil
}

// isRemoteTransferSpec reports whether s uses the remote
// "<asset>[@<server>]:<path>" syntax on goos. Windows drive-qualified and UNC
// paths are local even though they may contain a colon.
func isRemoteTransferSpec(goos, s string) bool {
	if goos == "windows" && isWindowsLocalPath(s) {
		return false
	}
	return strings.Contains(s, ":")
}

// isWindowsLocalPath recognizes drive-qualified paths (absolute or relative)
// and UNC paths. A single letter followed by a colon is a drive, so a
// one-letter asset name must use the "<asset>@<server>:<path>" form.
func isWindowsLocalPath(s string) bool {
	if len(s) >= 2 && isASCIILetter(s[0]) && s[1] == ':' {
		return true
	}
	return strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, `//`)
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
