package transfer

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/pkg/sftp"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// Relay executes a remote-to-remote transfer (stream relay, no local disk).
//
// The caller resolves both endpoints (server alias, authentication, asset) and
// passes the resolved sessions/assets; spec supplies both paths (its asset and
// server alias fields are informational for the caller and are not used here).
// Relay creates exactly one SSH connection/token per endpoint through
// Options.Connector (default SSHConnector, which uses protocol "ssh" and
// connect_method "web_sftp"), even when source and destination are the same
// server/asset. Both connections and their SFTP clients are closed before
// Relay returns.
//
// Behavior mirrors Python's relay_transfer:
//
//   - The source path is stat'ed and listed on the source endpoint. A missing
//     source returns a *NotFoundError labelled "Source path" (ErrNotFound and
//     ErrSFTP); a directory source without Recursive is an ErrInvalidOption
//     usage error; hidden files/directories are skipped at every level when
//     SkipHidden is set.
//   - A directory source maps each file to "<DstPath>/<path relative to
//     SrcPath>" (trailing slashes trimmed). A single-file source uses cp
//     semantics on the destination: an existing destination directory receives
//     the source basename, otherwise DstPath is used verbatim (overwriting an
//     existing file).
//   - Workers stream source to destination directly through the committed
//     engine: every write attempt opens an independent source SFTP client and
//     destination SFTP client on the two shared SSH connections and moves at
//     most SFTPBufferSize (64 KiB) per read/write, so memory use is bounded by
//     the worker count and no file content touches local disk. Chunk planning
//     (FULL/FILES_ONLY, SEEK/SPLIT_FILES), inline spot checks, preallocation,
//     MD5 verification (source hasher on the source connection, destination
//     hasher on the destination connection), chunk-level retry and progress /
//     status callbacks are all the shared RunTransfer behavior.
//   - SPLIT_FILES is allowed for a relay because the destination is remote:
//     part files are written on the destination endpoint and merged there
//     through an SSH exec channel on the destination connection, with chroot
//     translation from Options.Chroot. On success parts are removed.
//   - Cancellation and deadlines close both connections (unblocking in-flight
//     SFTP and exec I/O), join all workers and return a context error.
//
// Relay returns a Summary with Direction "relay". With verification disabled
// (NoVerify) no md5sum commands run, but SPLIT_FILES merging and cleanup still
// happen on the destination.
func Relay(
	ctx context.Context,
	srcSession jumpserver.Session,
	srcAsset jumpserver.Asset,
	dstSession jumpserver.Session,
	dstAsset jumpserver.Asset,
	spec RelaySpec,
	opts Options,
) (Summary, error) {
	if err := ctx.Err(); err != nil {
		return Summary{}, fmt.Errorf("%w: transfer canceled before start", err)
	}
	if err := opts.validate(); err != nil {
		return Summary{}, err
	}
	if spec.SrcPath == "" {
		return Summary{}, specErrorf("relay source path is empty")
	}
	if spec.DstPath == "" {
		return Summary{}, specErrorf("relay destination path is empty")
	}

	// Source endpoint: exactly one connector dial (one SSH connection/token).
	srcConn, srcCleanup, err := dial(ctx, srcSession, srcAsset, opts)
	if err != nil {
		return Summary{}, err
	}
	defer srcCleanup()
	srcBase, err := sftp.NewClient(srcConn.Client())
	if err != nil {
		return Summary{}, wrapWithContext(ctx, wrapSFTPError("open source subsystem", "", err))
	}
	defer func() { _ = srcBase.Close() }()

	srcInfo, err := srcBase.Stat(spec.SrcPath)
	if err != nil {
		return Summary{}, &NotFoundError{Path: spec.SrcPath, Remote: true, Err: err, Label: "Source path"}
	}
	if srcInfo.IsDir() && !opts.Recursive {
		return Summary{}, optionErrorf("'%s' is a directory. Use -R to transfer recursively.", spec.SrcPath)
	}
	files, err := ListRemoteFiles(ctx, srcBase, spec.SrcPath, opts.Recursive, opts.SkipHidden)
	if err != nil {
		return Summary{}, wrapWithContext(ctx, err)
	}

	// Destination endpoint: exactly one connector dial. Dialing before the
	// empty-source check keeps Python's behavior of connecting both endpoints
	// even when there is nothing to transfer.
	dstConn, dstCleanup, err := dial(ctx, dstSession, dstAsset, opts)
	if err != nil {
		return Summary{}, err
	}
	defer dstCleanup()
	dstBase, err := sftp.NewClient(dstConn.Client())
	if err != nil {
		return Summary{}, wrapWithContext(ctx, wrapSFTPError("open destination subsystem", "", err))
	}
	defer func() { _ = dstBase.Close() }()

	mapped := make([]FileInfo, 0, len(files))
	if srcInfo.IsDir() {
		base := strings.TrimRight(spec.SrcPath, "/")
		dstBasePath := strings.TrimRight(spec.DstPath, "/")
		for _, f := range files {
			rel := relativeRemote(base, f.SrcPath)
			mapped = append(mapped, FileInfo{
				SrcPath: f.SrcPath,
				DstPath: dstBasePath + "/" + rel,
				Size:    f.Size,
			})
		}
	} else {
		// cp semantics: an existing destination directory receives the
		// source basename; otherwise the destination path is used verbatim.
		dstFile := ResolveRemoteDst(dstBase, spec.DstPath, path.Base(spec.SrcPath))
		for _, f := range files {
			mapped = append(mapped, FileInfo{SrcPath: f.SrcPath, DstPath: dstFile, Size: f.Size})
		}
	}

	srcFactory := newSFTPFactory(srcConn.Client(), func() { _ = srcConn.Close() })
	dstFactory := newSFTPFactory(dstConn.Client(), func() { _ = dstConn.Close() })
	srcRunner := NewSSHCommandRunner(srcConn.Client())
	dstRunner := NewSSHCommandRunner(dstConn.Client())
	var srcHasher, dstHasher Hasher
	if !opts.NoVerify {
		srcHasher = NewRemoteHasher(srcRunner, opts.Chroot)
		dstHasher = NewRemoteHasher(dstRunner, opts.Chroot)
	}
	ro, err := opts.runOptions("relay", srcHasher, dstHasher, dstRunner)
	if err != nil {
		return Summary{}, err
	}
	return RunTransfer(ctx, mapped, srcFactory, dstFactory, ro)
}
