package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
)

// corruptionFunc is a test-only fault injector used to prove retry and
// verification behavior against the real engine and a real SFTP server. It is
// called after a buffer has been written, hashed and sampled; if it returns
// non-nil bytes, the engine overwrites the destination at the same absolute
// offset with them (simulating a faulty destination write path). It never
// replaces SFTP or filesystem I/O.
type corruptionFunc func(task FileTask, attempt int, writePos int64, data []byte) []byte

type executor struct {
	src      OpenerFactory
	dst      OpenerFactory
	progress func(task FileTask, bytesDone int64)
	corrupt  corruptionFunc
}

type spotSamples struct {
	start []byte
	mid   []byte
	end   []byte
}

type chunkWriteResult struct {
	bytesDone int64
	md5       string
	samples   spotSamples
	spotErr   string
}

// Execute runs tasks with up to nWorkers workers and returns one TaskResult
// per input task in input order.
//
// All workers share the factories; each write attempt asks the factories for
// fresh openers (for SFTP: independent SFTP clients on the shared SSH
// connection) and releases them afterwards. Chunked SEEK destinations are
// preallocated before workers start. A failed inline spot check rewinds the
// progress callback by the attempt's byte count and retries that chunk up to
// SpotCheckMaxAttempts times with fresh openers; a chunk that exhausts all
// attempts is returned with Verified=false (not as an error), matching
// Python, so the md5 verification pass can catch it.
//
// Cancellation and deadlines are honored: workers check ctx between buffers,
// and on cancellation or first worker error the factories implementing
// Aborter are aborted (for SFTP this closes the shared SSH connection) so
// blocked I/O returns; Execute waits for all worker goroutines before
// returning. Progress calls are serialized.
func Execute(
	ctx context.Context,
	tasks []FileTask,
	srcFactory, dstFactory OpenerFactory,
	nWorkers int,
	progress ProgressFunc,
) ([]TaskResult, error) {
	return execute(ctx, tasks, srcFactory, dstFactory, nWorkers, progress, nil)
}

func execute(
	ctx context.Context,
	tasks []FileTask,
	srcFactory, dstFactory OpenerFactory,
	nWorkers int,
	progress ProgressFunc,
	corrupt corruptionFunc,
) ([]TaskResult, error) {
	if srcFactory == nil || dstFactory == nil {
		return nil, optionErrorf("source and destination opener factories are required")
	}
	if nWorkers < 0 {
		return nil, optionErrorf("workers must be > 0, got %d", nWorkers)
	}
	if nWorkers == 0 {
		nWorkers = DefaultWorkers
	}
	if len(tasks) == 0 {
		return []TaskResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: transfer canceled before start", err)
	}

	var progressMu sync.Mutex
	var report func(task FileTask, bytesDone int64)
	if progress != nil {
		report = func(task FileTask, bytesDone int64) {
			progressMu.Lock()
			defer progressMu.Unlock()
			progress(task, bytesDone)
		}
	}
	ex := &executor{src: srcFactory, dst: dstFactory, progress: report, corrupt: corrupt}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The abort watcher unblocks in-flight SFTP I/O when the transfer context
	// ends (external cancellation/deadline, or the first worker error calling
	// cancel). finish guarantees the goroutine exits before Execute returns.
	done := make(chan struct{})
	abortDone := make(chan struct{})
	go func() {
		defer close(abortDone)
		select {
		case <-runCtx.Done():
			abortFactory(srcFactory)
			abortFactory(dstFactory)
		case <-done:
		}
	}()
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			close(done)
			<-abortDone
		})
	}
	defer finish()

	if err := preAllocateChunked(runCtx, tasks, dstFactory); err != nil {
		return nil, err
	}

	// Python runs sequentially when there is one worker or one task.
	if nWorkers <= 1 || len(tasks) == 1 {
		results := make([]TaskResult, len(tasks))
		for i, task := range tasks {
			if err := runCtx.Err(); err != nil {
				cancel()
				return nil, fmt.Errorf("%w: transfer canceled", err)
			}
			res, err := ex.runTask(runCtx, task)
			if err != nil {
				cancel()
				return nil, err
			}
			results[i] = res
		}
		return results, nil
	}

	workers := nWorkers
	if workers > len(tasks) {
		workers = len(tasks)
	}
	results := make([]TaskResult, len(tasks))
	var next atomic.Int64
	var completed atomic.Int64
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1)) - 1
				if idx >= len(tasks) {
					return
				}
				if err := runCtx.Err(); err != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("%w: transfer canceled", err)
						cancel()
					})
					return
				}
				res, err := ex.runTask(runCtx, tasks[idx])
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				results[idx] = res
				completed.Add(1)
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if int(completed.Load()) != len(tasks) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: transfer canceled before all tasks completed", err)
		}
		return nil, errors.New("transfer: internal error: not all tasks completed")
	}
	return results, nil
}

func abortFactory(factory OpenerFactory) {
	if a, ok := factory.(Aborter); ok {
		a.Abort()
	}
}

// preAllocateChunked creates destination files for SEEK-policy chunks before
// workers start. SPLIT_FILES part files are not preallocated (each worker owns
// its part and writes it sequentially from offset 0).
func preAllocateChunked(ctx context.Context, tasks []FileTask, dstFactory OpenerFactory) error {
	type item struct {
		path string
		size int64
	}
	items := make([]item, 0)
	index := make(map[string]int)
	for _, task := range tasks {
		if !task.IsChunked() || task.IsPartFile() {
			continue
		}
		if i, ok := index[task.DstPath]; ok {
			items[i].size = task.TotalSize
			continue
		}
		index[task.DstPath] = len(items)
		items = append(items, item{path: task.DstPath, size: task.TotalSize})
	}
	if len(items) == 0 {
		return nil
	}

	opener, err := dstFactory.NewOpener(ctx)
	if err != nil {
		return wrapWithContext(ctx, err)
	}
	defer dstFactory.ReleaseOpener(opener)
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: transfer canceled during pre-allocation", err)
		}
		if err := opener.MkdirAll(it.path); err != nil {
			return wrapWithContext(ctx, err)
		}
		if err := opener.PreAllocate(it.path, it.size); err != nil {
			return wrapWithContext(ctx, err)
		}
	}
	return nil
}

// runTask transfers one task with inline spot-check retries.
func (e *executor) runTask(ctx context.Context, task FileTask) (TaskResult, error) {
	var (
		lastErr   string
		lastMD5   string
		lastBytes int64
	)
	for attempt := 1; attempt <= SpotCheckMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return TaskResult{}, fmt.Errorf("%w: transfer canceled", err)
		}
		res, err := e.writeChunkOnce(ctx, task, attempt)
		if err != nil {
			return TaskResult{}, wrapWithContext(ctx, err)
		}
		lastBytes, lastMD5, lastErr = res.bytesDone, res.md5, res.spotErr
		spotFailed := res.spotErr != ""
		// Write-only handles ("wb") cannot be read back in place; for part
		// files reopen the part and check it out of band.
		if !spotFailed && task.IsPartFile() && res.bytesDone > 0 {
			if msg := e.spotCheckPartFile(ctx, task, res.samples); msg != "" {
				spotFailed = true
				lastErr = msg
			}
		}
		if !spotFailed {
			return TaskResult{
				Task: task, BytesDone: res.bytesDone, MD5: res.md5,
				Verified: true, Attempts: attempt,
			}, nil
		}
		slog.Warn("transfer: chunk spot check failed",
			"chunk", task.ChunkIndex, "path", task.DstPath,
			"attempt", attempt, "max_attempts", SpotCheckMaxAttempts,
			"error", lastErr)
		// Rewind progress so a retry does not double count.
		if e.progress != nil && res.bytesDone > 0 {
			e.progress(task, -res.bytesDone)
		}
	}
	slog.Error("transfer: chunk spot check failed all attempts",
		"chunk", task.ChunkIndex, "path", task.DstPath,
		"attempts", SpotCheckMaxAttempts, "error", lastErr)
	if lastBytes <= 0 {
		lastMD5 = ""
	}
	return TaskResult{
		Task: task, BytesDone: lastBytes, MD5: lastMD5,
		Verified: false, Attempts: SpotCheckMaxAttempts,
	}, nil
}

// writeChunkOnce performs one write attempt for one chunk. It returns a
// result carrying the inline spot-check diagnostic (empty when the check
// passed or could not run), or a fatal error for open/read/write/seek/close
// failures. Fresh openers are requested for each attempt so a retry really
// opens a fresh SFTP channel.
func (e *executor) writeChunkOnce(ctx context.Context, task FileTask, attempt int) (chunkWriteResult, error) {
	var res chunkWriteResult
	if err := ctx.Err(); err != nil {
		return res, fmt.Errorf("%w: transfer canceled", err)
	}
	chunkSize := task.ChunkSize()
	if chunkSize < 0 {
		return res, optionErrorf("task %q has negative chunk size", task.DstPath)
	}

	srcOpener, err := e.src.NewOpener(ctx)
	if err != nil {
		return res, wrapWithContext(ctx, err)
	}
	defer e.src.ReleaseOpener(srcOpener)
	dstOpener, err := e.dst.NewOpener(ctx)
	if err != nil {
		return res, wrapWithContext(ctx, err)
	}
	defer e.dst.ReleaseOpener(dstOpener)

	// Chunked SEEK writes share the preallocated destination in "r+b" mode;
	// part files and whole-file writes own their destination in "wb" mode.
	dstMode := OpenCreate
	if task.IsChunked() && !task.IsPartFile() {
		dstMode = OpenReadWrite
	}
	if dstMode == OpenCreate {
		if err := dstOpener.MkdirAll(task.DstPath); err != nil {
			return res, wrapWithContext(ctx, err)
		}
	}

	srcFile, err := srcOpener.OpenFile(task.SrcPath, OpenRead)
	if err != nil {
		return res, wrapWithContext(ctx, err)
	}
	srcClosed := false
	defer func() {
		if !srcClosed {
			_ = srcFile.Close()
		}
	}()
	if task.Start > 0 {
		if _, err := srcFile.Seek(task.Start, io.SeekStart); err != nil {
			return res, wrapWithContext(ctx, err)
		}
	}

	dstFile, err := dstOpener.OpenFile(task.DstPath, dstMode)
	if err != nil {
		return res, wrapWithContext(ctx, err)
	}
	dstClosed := false
	defer func() {
		if !dstClosed {
			_ = dstFile.Close()
		}
	}()
	var writeBase int64
	if dstMode == OpenReadWrite {
		writeBase = task.WriteOffset
		if writeBase > 0 {
			if _, err := dstFile.Seek(writeBase, io.SeekStart); err != nil {
				return res, wrapWithContext(ctx, err)
			}
		}
	}

	buf := make([]byte, SFTPBufferSize)
	hasher := md5.New()
	var bytesDone, pos int64
	remaining := chunkSize
	midOff := chunkSize / 2
	endOff := chunkSize - SpotCheckSize
	if endOff < 0 {
		endOff = 0
	}

	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("%w: transfer canceled", err)
		}
		readSize := int64(SFTPBufferSize)
		if remaining < readSize {
			readSize = remaining
		}
		n, readErr := srcFile.Read(buf[:readSize])
		if n > 0 {
			data := buf[:n]
			if err := writeAll(dstFile, data); err != nil {
				return res, wrapWithContext(ctx, err)
			}
			hasher.Write(data)
			captureSample(&res.samples.start, 0, pos, data)
			captureSample(&res.samples.mid, midOff, pos, data)
			captureSample(&res.samples.end, endOff, pos, data)

			if e.corrupt != nil {
				if corrupt := e.corrupt(task, attempt, writeBase+pos, data); len(corrupt) > 0 {
					// Simulated faulty write path: overwrite destination bytes
					// after they were hashed and sampled (the streamed MD5 and
					// the spot-check samples still describe the source bytes).
					at := writeBase + pos
					if _, err := dstFile.Seek(at, io.SeekStart); err != nil {
						return res, wrapWithContext(ctx, err)
					}
					if err := writeAll(dstFile, corrupt); err != nil {
						return res, wrapWithContext(ctx, err)
					}
					if _, err := dstFile.Seek(at+int64(len(data)), io.SeekStart); err != nil {
						return res, wrapWithContext(ctx, err)
					}
				}
			}

			bytesDone += int64(n)
			pos += int64(n)
			remaining -= int64(n)
			if e.progress != nil {
				e.progress(task, int64(n))
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return res, wrapWithContext(ctx, readErr)
		}
		if n == 0 {
			// A zero-byte read matches Python's empty-read break.
			break
		}
	}

	// Inline spot check for readable shared destination handles; part files
	// are checked out of band after this function returns.
	if dstMode == OpenReadWrite {
		if err := spotCheckAfterWrite(dstFile, task.WriteOffset, chunkSize, bytesDone, res.samples); err != nil {
			res.spotErr = err.Error()
		}
	}
	res.bytesDone = bytesDone
	if bytesDone > 0 {
		res.md5 = hex.EncodeToString(hasher.Sum(nil))
	}

	// Close the destination first (inner with-block in Python), then source.
	if err := dstFile.Close(); err != nil {
		return res, wrapWithContext(ctx, err)
	}
	dstClosed = true
	if err := srcFile.Close(); err != nil {
		return res, wrapWithContext(ctx, err)
	}
	srcClosed = true
	return res, nil
}

// spotCheckPartFile reopens a freshly written part file and runs the spot
// check against its new content. Any failure is returned as a diagnostic so
// the worker retries the chunk, matching Python's _spot_check_part_file.
func (e *executor) spotCheckPartFile(ctx context.Context, task FileTask, samples spotSamples) string {
	if task.ChunkSize() <= 0 {
		return ""
	}
	opener, err := e.dst.NewOpener(ctx)
	if err != nil {
		return fmt.Sprintf("reopen for spot check failed: %v", err)
	}
	defer e.dst.ReleaseOpener(opener)
	f, err := opener.OpenFile(task.DstPath, OpenRead)
	if err != nil {
		return fmt.Sprintf("reopen for spot check failed: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err := spotCheckAfterWrite(f, 0, task.ChunkSize(), task.ChunkSize(), samples); err != nil {
		return err.Error()
	}
	return ""
}

// spotCheckAfterWrite reads back up to 32 bytes at the start, middle and end
// of the written range and compares them with the captured samples.
func spotCheckAfterWrite(f File, writeOffset, chunkSize, bytesDone int64, samples spotSamples) error {
	if bytesDone <= 0 {
		return nil
	}
	midOff := chunkSize / 2
	endOff := bytesDone - SpotCheckSize
	if endOff < 0 {
		endOff = 0
	}
	probes := []struct {
		label    string
		absOff   int64
		expected []byte
	}{
		{"start", writeOffset, samples.start},
		{"middle", writeOffset + midOff, samples.mid},
		{"end", writeOffset + endOff, samples.end},
	}
	for _, p := range probes {
		if len(p.expected) == 0 {
			continue
		}
		if _, err := f.Seek(p.absOff, io.SeekStart); err != nil {
			return fmt.Errorf("%s@%d: read failed (%v)", p.label, p.absOff, err)
		}
		actual := make([]byte, len(p.expected))
		n, err := io.ReadFull(f, actual)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%s@%d: read failed (%v)", p.label, p.absOff, err)
		}
		actual = actual[:n]
		if !bytes.Equal(actual, p.expected) {
			return fmt.Errorf("%s@%d: want %s.. got %s.. (read %dB)",
				p.label, p.absOff, shortHex(p.expected), shortHex(actual), len(actual))
		}
	}
	return nil
}

// captureSample copies a sample of at most SpotCheckSize bytes starting at
// target (an offset within the chunk) if target falls inside the buffer data
// placed at chunk position pos. The first non-empty sample wins.
func captureSample(dst *[]byte, target, pos int64, data []byte) {
	if len(*dst) != 0 {
		return
	}
	rel := target - pos
	if rel < 0 || rel >= int64(len(data)) {
		return
	}
	end := rel + SpotCheckSize
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	*dst = append([]byte(nil), data[rel:end]...)
}

func shortHex(b []byte) string {
	if len(b) > 8 {
		b = b[:8]
	}
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0x0f])
	}
	return string(out)
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// FileGroup groups transfer tasks by logical file (source path and effective
// destination) in first-seen order.
type FileGroup struct {
	SrcPath string
	DstPath string
	Tasks   []FileTask
}

// GroupTasksByFile groups tasks by (SrcPath, effective destination) where the
// effective destination is MergeTo for SPLIT_FILES parts and DstPath
// otherwise. Groups keep first-seen order and each group's tasks are sorted
// by ChunkIndex (stable), matching Python's group_tasks_by_file.
func GroupTasksByFile(tasks []FileTask) []FileGroup {
	type key struct{ src, dst string }
	order := make([]key, 0)
	byKey := make(map[key][]FileTask)
	for _, t := range tasks {
		dst := t.MergeTo
		if dst == "" {
			dst = t.DstPath
		}
		k := key{t.SrcPath, dst}
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = append(byKey[k], t)
	}
	groups := make([]FileGroup, 0, len(order))
	for _, k := range order {
		ts := byKey[k]
		sort.SliceStable(ts, func(i, j int) bool { return ts[i].ChunkIndex < ts[j].ChunkIndex })
		groups = append(groups, FileGroup{SrcPath: k.src, DstPath: k.dst, Tasks: ts})
	}
	return groups
}
