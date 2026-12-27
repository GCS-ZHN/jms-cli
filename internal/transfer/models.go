package transfer

import (
	"path"
	"strings"
)

// ChunkPolicy controls whether files above the chunk threshold are split into
// chunks. Values match Python's ChunkPolicy enum.
type ChunkPolicy string

const (
	// ChunkPolicyFull enables multi-file concurrency and large-file chunking.
	ChunkPolicyFull ChunkPolicy = "full"
	// ChunkPolicyFilesOnly enables multi-file concurrency without splitting.
	ChunkPolicyFilesOnly ChunkPolicy = "files_only"
)

// ChunkSplitPolicy controls how chunks are physically written to the
// destination. Values match Python's ChunkSplitPolicy enum.
type ChunkSplitPolicy string

const (
	// ChunkSplitSeek has each worker seek-write into the shared preallocated
	// destination file ("r+b" mode).
	ChunkSplitSeek ChunkSplitPolicy = "seek"
	// ChunkSplitFiles has each worker write "<dst>.partNNNN" and merges the
	// parts through a remote SSH "cat" afterwards. Only meaningful for a
	// remote destination; downloads always use SEEK.
	ChunkSplitFiles ChunkSplitPolicy = "split-files"
)

// ParseChunkPolicy parses a --policy value. Empty selects the default FULL.
func ParseChunkPolicy(s string) (ChunkPolicy, error) {
	switch ChunkPolicy(strings.ToLower(s)) {
	case "":
		return ChunkPolicyFull, nil
	case ChunkPolicyFull:
		return ChunkPolicyFull, nil
	case ChunkPolicyFilesOnly:
		return ChunkPolicyFilesOnly, nil
	default:
		return "", optionErrorf("unknown chunk policy %q (want \"full\" or \"files_only\")", s)
	}
}

// ParseSplitPolicy parses a --split-policy value. Empty selects the default
// SEEK.
func ParseSplitPolicy(s string) (ChunkSplitPolicy, error) {
	switch ChunkSplitPolicy(strings.ToLower(s)) {
	case "":
		return ChunkSplitSeek, nil
	case ChunkSplitSeek:
		return ChunkSplitSeek, nil
	case ChunkSplitFiles:
		return ChunkSplitFiles, nil
	default:
		return "", optionErrorf("unknown chunk split policy %q (want \"seek\" or \"split-files\")", s)
	}
}

// ProgressFunc receives a progress delta for one task. A positive delta is
// bytes read and written during the current attempt; a negative delta rewinds
// progress after a failed inline spot check. Execute serializes calls, so the
// callback need not be safe for concurrent use and may update shared UI state
// directly. Calls may arrive from any worker goroutine before Execute returns.
type ProgressFunc func(task FileTask, bytesDone int64)

// StatusFunc receives one-line, non-secret status messages (verification
// rounds, retry notices and the final completion line). It is called from the
// orchestration goroutine, never concurrently with itself. When nil, status
// messages are logged at debug level and nothing is printed.
type StatusFunc func(message string)

// FileInfo describes one file to transfer, after destination resolution.
type FileInfo struct {
	SrcPath string
	DstPath string
	Size    int64
}

// FileTask is one transfer unit: a whole file or a chunk of a file. It is
// comparable; values are treated as immutable.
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
	ChunkIndex  int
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
func (t FileTask) Filename() string {
	target := t.MergeTo
	if target == "" {
		target = t.SrcPath
	}
	return path.Base(target)
}

// TaskResult is the outcome of executing one FileTask.
type TaskResult struct {
	Task      FileTask
	BytesDone int64
	// MD5 is the hex MD5 of the bytes streamed through the worker (read from
	// the source and written to the destination). Empty when zero bytes were
	// streamed, matching Python.
	MD5 string
	// Verified reports whether the inline spot check passed (or could not
	// run). False means all inline attempts failed and the md5 pass is relied
	// on to catch the corruption.
	Verified bool
	// Attempts is the number of write attempts (1 = first try succeeded).
	Attempts int
}

// TransferSpec is a parsed local <-> remote transfer specification. Server is
// empty when the default server should be used.
type TransferSpec struct {
	Asset      string
	Server     string
	RemotePath string
	LocalPath  string
	IsUpload   bool
}

// RelaySpec is a parsed remote -> remote transfer specification. It is
// returned by ParseTransferSpec for completeness; relay execution is out of
// scope for Direct in this task.
type RelaySpec struct {
	SrcAsset  string
	SrcServer string
	SrcPath   string
	DstAsset  string
	DstServer string
	DstPath   string
}

// ParsedSpec is the result of ParseTransferSpec. Exactly one of Direct and
// Relay is non-nil.
type ParsedSpec struct {
	Direct *TransferSpec
	Relay  *RelaySpec
}

// IsRelay reports whether the parsed spec describes a remote-to-remote relay.
func (p ParsedSpec) IsRelay() bool { return p.Relay != nil }

// ByteRange is a [Start, Start+Length) byte range used for per-chunk hashing.
type ByteRange struct {
	Start  int64
	Length int64
}

// FileVerifyResult is the verification outcome for one logical destination
// file.
type FileVerifyResult struct {
	SrcPath string
	DstPath string
	// SrcMD5 and DstMD5 are the full-file digests; empty when not computed or
	// when the remote command produced no usable digest.
	SrcMD5 string
	DstMD5 string
	// OK is true iff both digests are non-empty and equal.
	OK bool
	// BadTasks holds the chunks whose destination bytes disagree with the MD5
	// the worker recorded while streaming. Populated only when OK is false.
	BadTasks []FileTask
}

// Summary reports the outcome of a transfer run.
type Summary struct {
	Direction  string
	Files      int
	Tasks      int
	Workers    int
	TotalBytes int64
}
