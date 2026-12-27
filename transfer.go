// File transfers.
//
// ParseTransferSpec turns sftp-style "<src> <dst>" arguments into a direct
// local <-> remote transfer or a remote -> remote relay. RunDirect executes a
// direct transfer and RunRelay executes a streaming relay that never writes
// through local disk. Both use the production transfer engine (parallel
// workers, large-file chunking, md5 verification and chunk-level retry) and
// the production KoKo SSH/SFTP connector.
//
// Transfers never prompt, print results or configure logging. Progress and
// status updates are delivered only through TransferOptions callbacks; with no
// callback, status lines are discarded. The engine writes its own diagnostics
// through the process-wide log/slog default logger (debug for routine status,
// warnings/errors for exceptional conditions such as a failed inline spot check
// or a verification mismatch); install an slog handler to capture or silence
// them.

package jms

import (
	"context"
	"errors"

	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

// ChunkPolicy controls whether files larger than the chunk threshold are split
// into chunks. Values match the CLI's --policy flag.
type ChunkPolicy string

const (
	// ChunkPolicyFull enables multi-file concurrency and large-file chunking.
	ChunkPolicyFull ChunkPolicy = ChunkPolicy(transfer.ChunkPolicyFull)
	// ChunkPolicyFilesOnly enables multi-file concurrency without splitting
	// large files.
	ChunkPolicyFilesOnly ChunkPolicy = ChunkPolicy(transfer.ChunkPolicyFilesOnly)
)

// ChunkSplitPolicy controls how chunks are physically written to the
// destination. Values match the CLI's --split-policy flag.
type ChunkSplitPolicy string

const (
	// ChunkSplitSeek has each worker seek-write into the shared preallocated
	// destination file.
	ChunkSplitSeek ChunkSplitPolicy = ChunkSplitPolicy(transfer.ChunkSplitSeek)
	// ChunkSplitFiles has each worker write "<dst>.partNNNN" and merges the
	// parts through a remote SSH "cat" afterwards. Only meaningful for a remote
	// destination; downloads always use SEEK.
	ChunkSplitFiles ChunkSplitPolicy = ChunkSplitPolicy(transfer.ChunkSplitFiles)
)

// ParseChunkPolicy parses a chunk policy string. Empty selects
// ChunkPolicyFull. Unknown values return an error matching ErrInvalidOption.
func ParseChunkPolicy(s string) (ChunkPolicy, error) {
	policy, err := transfer.ParseChunkPolicy(s)
	if err != nil {
		return "", err
	}
	return ChunkPolicy(policy), nil
}

// ParseSplitPolicy parses a chunk split policy string. Empty selects
// ChunkSplitSeek. Unknown values return an error matching ErrInvalidOption.
func ParseSplitPolicy(s string) (ChunkSplitPolicy, error) {
	policy, err := transfer.ParseSplitPolicy(s)
	if err != nil {
		return "", err
	}
	return ChunkSplitPolicy(policy), nil
}

// TransferSpec is a parsed local <-> remote transfer specification. Server is
// empty when the default server should be used.
type TransferSpec struct {
	// Asset is the remote asset name.
	Asset string
	// Server is the server alias, or empty for the default server.
	Server string
	// RemotePath is the path on the remote asset.
	RemotePath string
	// LocalPath is the path on the local machine.
	LocalPath string
	// IsUpload is true for local -> remote and false for remote -> local.
	IsUpload bool
}

func (s TransferSpec) toInternal() transfer.TransferSpec {
	return transfer.TransferSpec{
		Asset:      s.Asset,
		Server:     s.Server,
		RemotePath: s.RemotePath,
		LocalPath:  s.LocalPath,
		IsUpload:   s.IsUpload,
	}
}

func transferSpecFromInternal(s transfer.TransferSpec) TransferSpec {
	return TransferSpec{
		Asset:      s.Asset,
		Server:     s.Server,
		RemotePath: s.RemotePath,
		LocalPath:  s.LocalPath,
		IsUpload:   s.IsUpload,
	}
}

// RelaySpec is a parsed remote -> remote transfer specification.
type RelaySpec struct {
	// SrcAsset is the source asset name.
	SrcAsset string
	// SrcServer is the source server alias, or empty for the default server.
	SrcServer string
	// SrcPath is the source path on the source asset.
	SrcPath string
	// DstAsset is the destination asset name.
	DstAsset string
	// DstServer is the destination server alias, or empty for the default
	// server.
	DstServer string
	// DstPath is the destination path on the destination asset.
	DstPath string
}

func (s RelaySpec) toInternal() transfer.RelaySpec {
	return transfer.RelaySpec{
		SrcAsset:  s.SrcAsset,
		SrcServer: s.SrcServer,
		SrcPath:   s.SrcPath,
		DstAsset:  s.DstAsset,
		DstServer: s.DstServer,
		DstPath:   s.DstPath,
	}
}

func relaySpecFromInternal(s transfer.RelaySpec) RelaySpec {
	return RelaySpec{
		SrcAsset:  s.SrcAsset,
		SrcServer: s.SrcServer,
		SrcPath:   s.SrcPath,
		DstAsset:  s.DstAsset,
		DstServer: s.DstServer,
		DstPath:   s.DstPath,
	}
}

// ParsedSpec is the result of ParseTransferSpec. Exactly one of Direct and
// Relay is non-nil on success.
type ParsedSpec struct {
	// Direct describes a local <-> remote transfer.
	Direct *TransferSpec
	// Relay describes a remote -> remote transfer.
	Relay *RelaySpec
}

// IsRelay reports whether the parsed spec describes a remote-to-remote relay.
func (p ParsedSpec) IsRelay() bool { return p.Relay != nil }

// ParseTransferSpec determines the transfer direction from an sftp-style
// "<src> <dst>" argument pair.
//
// A side counts as remote when it contains a colon; local POSIX paths never
// do. One remote plus one local yields ParsedSpec.Direct (upload when dst is
// remote, download when src is remote); both remote yields ParsedSpec.Relay;
// neither remote is an error matching ErrInvalidSpec. Remote specs have the
// form "<asset>[@<server>]:<path>"; the first colon splits the host part from
// the path and the last '@' in the host part splits asset from server, so
// colons or '@' inside the path are preserved.
func ParseTransferSpec(src, dst string) (ParsedSpec, error) {
	parsed, err := transfer.ParseTransferSpec(src, dst)
	if err != nil {
		return ParsedSpec{}, err
	}
	out := ParsedSpec{}
	if parsed.Direct != nil {
		direct := transferSpecFromInternal(*parsed.Direct)
		out.Direct = &direct
	}
	if parsed.Relay != nil {
		relay := relaySpecFromInternal(*parsed.Relay)
		out.Relay = &relay
	}
	return out, nil
}

// FileTask is one transfer unit: a whole file or a chunk of a file. It is
// comparable; values are treated as immutable. Progress callbacks receive
// tasks described by this type.
type FileTask struct {
	// SrcPath is the source path (local for upload, remote for download).
	SrcPath string
	// DstPath is the destination written by this worker. For ChunkSplitFiles
	// this is the ".partNNNN" path, not the logical destination.
	DstPath string
	// Start and End are byte offsets in the source; End is exclusive.
	Start int64
	End   int64
	// TotalSize is the size of the original source file.
	TotalSize int64
	// ChunkIndex is 0-based; TotalChunks is 1 for a non-chunked task.
	ChunkIndex int
	// TotalChunks is the number of chunks for the source file.
	TotalChunks int
	// MergeTo is the logical destination for a SPLIT_FILES part file, or ""
	// for SEEK chunks and non-chunked tasks.
	MergeTo string
	// WriteOffset is the offset at which a seek-write destination handle is
	// positioned before writing: Start for SEEK chunks, 0 otherwise.
	WriteOffset int64
}

// ChunkSize returns the number of source bytes this task is responsible for.
func (t FileTask) ChunkSize() int64 { return t.End - t.Start }

// IsChunked reports whether this task is part of a multi-chunk transfer.
func (t FileTask) IsChunked() bool { return t.TotalChunks > 1 }

// IsPartFile reports whether this task writes a standalone part file.
func (t FileTask) IsPartFile() bool { return t.MergeTo != "" }

// Filename returns the base filename for display purposes: the merge target
// when the task is a part file, otherwise the source path's base.
func (t FileTask) Filename() string { return fileTaskToInternal(t).Filename() }

func fileTaskFromInternal(t transfer.FileTask) FileTask {
	return FileTask{
		SrcPath:     t.SrcPath,
		DstPath:     t.DstPath,
		Start:       t.Start,
		End:         t.End,
		TotalSize:   t.TotalSize,
		ChunkIndex:  t.ChunkIndex,
		TotalChunks: t.TotalChunks,
		MergeTo:     t.MergeTo,
		WriteOffset: t.WriteOffset,
	}
}

func fileTaskToInternal(t FileTask) transfer.FileTask {
	return transfer.FileTask{
		SrcPath:     t.SrcPath,
		DstPath:     t.DstPath,
		Start:       t.Start,
		End:         t.End,
		TotalSize:   t.TotalSize,
		ChunkIndex:  t.ChunkIndex,
		TotalChunks: t.TotalChunks,
		MergeTo:     t.MergeTo,
		WriteOffset: t.WriteOffset,
	}
}

// ProgressFunc receives a progress delta for one task. A positive delta is
// bytes read and written during the current attempt; a negative delta rewinds
// progress after a failed inline spot check. The engine serializes calls, so
// the callback need not be safe for concurrent use and may update shared UI
// state directly. Calls may arrive from any worker goroutine before
// RunDirect/RunRelay returns. Nil disables progress reporting.
type ProgressFunc func(task FileTask, bytesDone int64)

// StatusFunc receives one-line, non-secret status messages (verification
// rounds, retry notices and the final completion line). It is called from the
// orchestration goroutine, never concurrently with itself. When nil, status
// messages are discarded (the engine logs them at debug level only).
type StatusFunc func(message string)

// TransferOptions controls a direct or relay transfer. Zero values select the
// engine defaults: 4 workers, ChunkPolicyFull, ChunkSplitSeek, a 256 MiB chunk
// threshold, a 16 MiB minimum chunk, verification enabled, 3 verification
// retries, no chroot translation and the production SSH/SFTP connector.
//
// The facade intentionally exposes no injectable connector or fault-injection
// hooks; real transfers always use the production KoKo connector.
type TransferOptions struct {
	// Workers is the number of parallel workers; 0 selects the default of 4.
	// Negative values are rejected with ErrInvalidOption.
	Workers int
	// Policy is the chunk policy; empty selects ChunkPolicyFull.
	Policy ChunkPolicy
	// SplitPolicy controls chunk writes; empty selects ChunkSplitSeek.
	// Downloads always use seek writes.
	SplitPolicy ChunkSplitPolicy
	// ChunkThreshold is the size strictly above which files are chunked; 0
	// selects the default of 256 MiB.
	ChunkThreshold int64
	// MinChunkSize is the chunk floor; 0 selects the default of 16 MiB.
	MinChunkSize int64
	// NoVerify skips post-transfer MD5 verification and chunk-level retry.
	// ChunkSplitFiles parts are still merged and cleaned up on success.
	NoVerify bool
	// Recursive allows directory sources; without it a directory source is an
	// error matching ErrInvalidOption.
	Recursive bool
	// SkipHidden skips entries whose name starts with "." (all components for
	// recursive local walks, each level for remote walks).
	SkipHidden bool
	// Chroot is the SFTP chroot in SSH-exec terms, used for md5sum and merge
	// commands. "" or "/" disables translation (service default); "./" or "."
	// maps to the exec working directory (HOME); other values prefix paths.
	Chroot string
	// MaxRetries is the number of re-transmit rounds after a failed md5
	// verification; 0 selects the default of 3. Negative values are rejected
	// with ErrInvalidOption.
	MaxRetries int
	// Progress receives transfer progress deltas; calls are serialized.
	Progress ProgressFunc
	// Status receives one-line status messages; nil discards them.
	Status StatusFunc
}

func (o TransferOptions) toInternal() transfer.Options {
	opts := transfer.Options{
		Workers:        o.Workers,
		Policy:         transfer.ChunkPolicy(o.Policy),
		SplitPolicy:    transfer.ChunkSplitPolicy(o.SplitPolicy),
		ChunkThreshold: o.ChunkThreshold,
		MinChunkSize:   o.MinChunkSize,
		NoVerify:       o.NoVerify,
		Recursive:      o.Recursive,
		SkipHidden:     o.SkipHidden,
		Chroot:         o.Chroot,
		MaxRetries:     o.MaxRetries,
	}
	if o.Progress != nil {
		progress := o.Progress
		opts.Progress = func(task transfer.FileTask, bytesDone int64) {
			progress(fileTaskFromInternal(task), bytesDone)
		}
	}
	if o.Status != nil {
		status := o.Status
		opts.Status = func(message string) { status(message) }
	}
	return opts
}

// TransferSummary reports the outcome of a transfer run.
type TransferSummary struct {
	// Direction is "upload", "download" or "relay".
	Direction string
	// Files is the number of logical files transferred.
	Files int
	// Tasks is the number of transfer tasks (chunks plus whole files).
	Tasks int
	// Workers is the number of workers that ran.
	Workers int
	// TotalBytes is the number of bytes written.
	TotalBytes int64
}

func transferSummaryFromInternal(s transfer.Summary) TransferSummary {
	return TransferSummary{
		Direction:  s.Direction,
		Files:      s.Files,
		Tasks:      s.Tasks,
		Workers:    s.Workers,
		TotalBytes: s.TotalBytes,
	}
}

// RunDirect executes a direct upload (local -> remote) or download (remote ->
// local) for a resolved session and asset. The caller is responsible for
// choosing the server alias, authenticating (Login) and resolving the asset
// (Session.ResolveAsset); spec carries the transfer direction and the local and
// remote paths, usually obtained from ParseTransferSpec. The spec's Asset and
// Server fields are informational: execution uses the session and asset
// arguments.
//
// RunDirect creates exactly one connection token and SSH connection for the
// remote endpoint through the production connector and closes it before
// returning. It supports recursive transfers, hidden-file skipping, cp-style
// destination resolution, chunk planning, parallel workers, inline spot
// checks, ChunkSplitFiles merging over SSH, md5 verification with chunk-level
// retry and status/progress callbacks.
//
// A nil ctx is treated as context.Background(); a nil session is rejected.
// Cancellation and deadlines close the connection, join all workers and return
// an error matching the context error. Every failure wraps a sentinel or typed
// error re-exported by this package (for example ErrInvalidSpec,
// ErrInvalidOption, ErrNotFound, ErrLocalIO, ErrSSH, ErrSFTP, ErrVerify,
// ErrRemoteCommand).
func RunDirect(ctx context.Context, session Session, asset Asset, spec TransferSpec, opts TransferOptions) (TransferSummary, error) {
	ctx = nonNilContext(ctx)
	if session == nil {
		return TransferSummary{}, errors.New("jms: session must not be nil")
	}
	summary, err := transfer.Direct(ctx, internalSession{session}, assetToInternal(asset), spec.toInternal(), opts.toInternal())
	if err != nil {
		return TransferSummary{}, err
	}
	return transferSummaryFromInternal(summary), nil
}

// RunRelay executes a remote-to-remote transfer that streams source bytes to
// the destination without writing through local disk. The caller resolves both
// endpoints (server alias, Login session and Session.ResolveAsset asset) and
// passes them explicitly; spec carries the two paths, and its asset and server
// alias fields are informational and unused during execution.
//
// RunRelay creates exactly one connection token and SSH connection per
// endpoint through the production connector, even when source and destination
// are the same server or asset, and closes both before returning. A directory
// source maps each file to "<DstPath>/<relative path>"; a single file uses
// cp-style destination resolution. Chunking, SEEK/ChunkSplitFiles writes,
// md5 verification on both endpoints, chunk-level retry and callbacks match
// RunDirect. The returned Summary has Direction "relay".
//
// A nil ctx is treated as context.Background(); nil source or destination
// sessions are rejected. Cancellation and deadlines close both connections,
// join all workers and return an error matching the context error. Every
// failure wraps a sentinel or typed error re-exported by this package.
func RunRelay(
	ctx context.Context,
	srcSession Session,
	srcAsset Asset,
	dstSession Session,
	dstAsset Asset,
	spec RelaySpec,
	opts TransferOptions,
) (TransferSummary, error) {
	ctx = nonNilContext(ctx)
	if srcSession == nil || dstSession == nil {
		return TransferSummary{}, errors.New("jms: source and destination sessions must not be nil")
	}
	summary, err := transfer.Relay(
		ctx,
		internalSession{srcSession},
		assetToInternal(srcAsset),
		internalSession{dstSession},
		assetToInternal(dstAsset),
		spec.toInternal(),
		opts.toInternal(),
	)
	if err != nil {
		return TransferSummary{}, err
	}
	return transferSummaryFromInternal(summary), nil
}
