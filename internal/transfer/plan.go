package transfer

import "fmt"

const (
	// DefaultWorkers is the default number of parallel transfer workers.
	DefaultWorkers = 4
	// MinChunkSize is the smallest chunk produced by chunking (16 MiB).
	MinChunkSize int64 = 16 * 1024 * 1024
	// DefaultChunkThreshold is the size above which a file is chunked when the
	// FULL policy and more than one worker are in effect (256 MiB).
	DefaultChunkThreshold int64 = 256 * 1024 * 1024
	// DefaultMaxRetries is the default number of re-transmit rounds after a
	// failed md5 verification.
	DefaultMaxRetries = 3

	// SFTPBufferSize is the read/write buffer size per worker (64 KiB).
	SFTPBufferSize = 64 * 1024
	// SpotCheckSize is the number of bytes probed at the start, middle and
	// end of a chunk after writing (32 bytes).
	SpotCheckSize = 32
	// SpotCheckMaxAttempts is how many times one chunk write is attempted when
	// the inline spot check fails.
	SpotCheckMaxAttempts = 3

	// DefaultChroot is the service-level default chroot: "/" means SFTP and
	// SSH-exec see the same namespace. The CLI passes "./" by default,
	// matching Python's CLI.
	DefaultChroot = "/"
)

// PlanOptions controls PlanTransfer. Zero values select Python's defaults:
// 4 workers, threshold 256 MiB, policy FULL, split policy SEEK, minimum chunk
// size 16 MiB.
type PlanOptions struct {
	Workers        int
	ChunkThreshold int64
	Policy         ChunkPolicy
	SplitPolicy    ChunkSplitPolicy
	MinChunkSize   int64
}

func (o PlanOptions) withDefaults() (PlanOptions, error) {
	if o.Workers < 0 {
		return o, optionErrorf("workers must be > 0, got %d", o.Workers)
	}
	if o.Workers == 0 {
		o.Workers = DefaultWorkers
	}
	if o.Policy == "" {
		o.Policy = ChunkPolicyFull
	}
	if o.Policy != ChunkPolicyFull && o.Policy != ChunkPolicyFilesOnly {
		return o, optionErrorf("unknown chunk policy %q (want \"full\" or \"files_only\")", o.Policy)
	}
	if o.SplitPolicy == "" {
		o.SplitPolicy = ChunkSplitSeek
	}
	if o.SplitPolicy != ChunkSplitSeek && o.SplitPolicy != ChunkSplitFiles {
		return o, optionErrorf("unknown chunk split policy %q (want \"seek\" or \"split-files\")", o.SplitPolicy)
	}
	if o.ChunkThreshold < 0 {
		return o, optionErrorf("chunk threshold must be >= 0, got %d", o.ChunkThreshold)
	}
	if o.ChunkThreshold == 0 {
		o.ChunkThreshold = DefaultChunkThreshold
	}
	if o.MinChunkSize < 0 {
		return o, optionErrorf("minimum chunk size must be >= 0, got %d", o.MinChunkSize)
	}
	if o.MinChunkSize == 0 {
		o.MinChunkSize = MinChunkSize
	}
	return o, nil
}

// PlanTransfer expands files into transfer tasks.
//
// A small file (or any file when the policy is FILES_ONLY or Workers <= 1)
// gets one task. A file strictly larger than ChunkThreshold is split into
// chunks of max(size/Workers, MinChunkSize); with SPLIT_FILES each chunk
// writes "<dst>.partNNNN" (4-digit index, %04d) with WriteOffset 0 and
// MergeTo set to the logical destination; with SEEK each chunk writes the
// shared destination at WriteOffset Start.
//
// The calculation mirrors Python's plan_transfer exactly, including the
// floor division size/Workers, which can produce more chunks than workers.
func PlanTransfer(files []FileInfo, opts PlanOptions) ([]FileTask, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}

	tasks := make([]FileTask, 0, len(files))
	doChunk := o.Policy == ChunkPolicyFull && o.Workers > 1
	for _, f := range files {
		if f.Size < 0 {
			return nil, optionErrorf("file %q has negative size %d", f.SrcPath, f.Size)
		}
		if doChunk && f.Size > o.ChunkThreshold {
			chunkSize := f.Size / int64(o.Workers)
			if chunkSize < o.MinChunkSize {
				chunkSize = o.MinChunkSize
			}
			nChunks := (f.Size + chunkSize - 1) / chunkSize
			for i := int64(0); i < nChunks; i++ {
				start := i * chunkSize
				end := start + chunkSize
				if end > f.Size {
					end = f.Size
				}
				if o.SplitPolicy == ChunkSplitFiles {
					tasks = append(tasks, FileTask{
						SrcPath: f.SrcPath,
						DstPath: fmt.Sprintf("%s.part%04d", f.DstPath, i),
						Start:   start, End: end, TotalSize: f.Size,
						ChunkIndex: int(i), TotalChunks: int(nChunks),
						MergeTo: f.DstPath, WriteOffset: 0,
					})
				} else {
					tasks = append(tasks, FileTask{
						SrcPath: f.SrcPath, DstPath: f.DstPath,
						Start: start, End: end, TotalSize: f.Size,
						ChunkIndex: int(i), TotalChunks: int(nChunks),
						WriteOffset: start,
					})
				}
			}
		} else {
			tasks = append(tasks, FileTask{
				SrcPath: f.SrcPath, DstPath: f.DstPath,
				Start: 0, End: f.Size, TotalSize: f.Size,
				ChunkIndex: 0, TotalChunks: 1,
			})
		}
	}
	return tasks, nil
}
