package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testContent(n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte((i*7 + 13) % 256)
	}
	return data
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func TestExecuteChunkedSeekLocal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(100)
	writeTestFile(t, src, content)

	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: int64(len(content))}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	var mu sync.Mutex
	var deltas []int64
	results, err := Execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 2,
		func(task FileTask, n int64) {
			mu.Lock()
			deltas = append(deltas, n)
			mu.Unlock()
		})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := readTestFile(t, dst); !bytes.Equal(got, content) {
		t.Fatalf("destination content mismatch: got %d bytes", len(got))
	}
	if len(results) != 2 || results[0].Task.ChunkIndex != 0 || results[1].Task.ChunkIndex != 1 {
		t.Fatalf("result order not preserved: %+v", results)
	}
	var sum int64
	for _, r := range results {
		if !r.Verified || r.Attempts != 1 {
			t.Errorf("result not verified on first attempt: %+v", r)
		}
		if r.BytesDone != 50 {
			t.Errorf("bytes done = %d, want 50", r.BytesDone)
		}
		if len(r.MD5) != 32 {
			t.Errorf("chunk md5 = %q, want 32 hex chars", r.MD5)
		}
		sum += r.BytesDone
	}
	if sum != 100 {
		t.Errorf("sum bytes = %d, want 100", sum)
	}
	mu.Lock()
	var deltaSum int64
	for _, d := range deltas {
		deltaSum += d
	}
	mu.Unlock()
	if deltaSum != 100 {
		t.Errorf("progress deltas sum = %d, want 100", deltaSum)
	}
	if results[0].MD5 != md5Hex(content[:50]) || results[1].MD5 != md5Hex(content[50:]) {
		t.Errorf("per-chunk md5 mismatch: %s, %s", results[0].MD5, results[1].MD5)
	}
}

func TestExecuteSplitFilesLocal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(100)
	writeTestFile(t, src, content)

	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: int64(len(content))}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, SplitPolicy: ChunkSplitFiles, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	results, err := Execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 1, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := readTestFile(t, dst+".part0000"); !bytes.Equal(got, content[:50]) {
		t.Errorf("part0000 mismatch")
	}
	if got := readTestFile(t, dst+".part0001"); !bytes.Equal(got, content[50:]) {
		t.Errorf("part0001 mismatch")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("split-files should not create the merged target before merge")
	}
	if len(results) != 2 || !results[0].Verified || !results[1].Verified {
		t.Errorf("unexpected results: %+v", results)
	}
	groups := GroupPartsByMergeTarget(results)
	if len(groups) != 1 || groups[0].Target != dst || len(groups[0].Parts) != 2 {
		t.Fatalf("unexpected merge groups: %+v", groups)
	}
	if groups[0].Parts[0].Task.ChunkIndex != 0 || groups[0].Parts[1].Task.ChunkIndex != 1 {
		t.Errorf("parts not sorted: %+v", groups[0].Parts)
	}
}

func TestExecuteEmptyFileLocal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "empty.bin")
	dst := filepath.Join(dir, "out", "empty.bin")
	writeTestFile(t, src, nil)
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: 0}}, PlanOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	results, err := Execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 1, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(results) != 1 || results[0].BytesDone != 0 || results[0].MD5 != "" || !results[0].Verified {
		t.Fatalf("unexpected empty result: %+v", results)
	}
	if got := readTestFile(t, dst); len(got) != 0 {
		t.Errorf("destination should be empty, got %d bytes", len(got))
	}
}

func TestExecutePreservesOrderAndLimitsWorkers(t *testing.T) {
	dir := t.TempDir()
	const nTasks = 9
	tasks := make([]FileTask, 0, nTasks)
	for i := 0; i < nTasks; i++ {
		src := filepath.Join(dir, "src", "f"+string(rune('a'+i)))
		writeTestFile(t, src, testContent(i+1))
		tasks = append(tasks, FileTask{
			SrcPath: src, DstPath: filepath.Join(dir, "dst", "f"+string(rune('a'+i))),
			Start: 0, End: int64(i + 1), TotalSize: int64(i + 1),
			ChunkIndex: 0, TotalChunks: 1,
		})
	}
	factory := &trackingFactory{inner: LocalFactory{}, delay: 10 * time.Millisecond}
	results, err := Execute(context.Background(), tasks, LocalFactory{}, factory, 3, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(results) != nTasks {
		t.Fatalf("got %d results, want %d", len(results), nTasks)
	}
	for i, r := range results {
		if r.Task.SrcPath != tasks[i].SrcPath || r.Task.DstPath != tasks[i].DstPath {
			t.Errorf("result %d does not match input order: %+v", i, r.Task)
		}
		if r.BytesDone != int64(i+1) {
			t.Errorf("result %d bytes = %d, want %d", i, r.BytesDone, i+1)
		}
	}
	max := factory.maxActive.Load()
	if max > 3 {
		t.Errorf("observed %d concurrent openers, want <= 3 workers", max)
	}
	if max < 2 {
		t.Errorf("observed only %d concurrent opener, want parallel workers", max)
	}
}

// trackingFactory counts concurrently live openers and adds a small delay in
// NewOpener so overlapping workers are observable.
type trackingFactory struct {
	inner     OpenerFactory
	delay     time.Duration
	active    atomic.Int64
	maxActive atomic.Int64
}

func (f *trackingFactory) NewOpener(ctx context.Context) (Opener, error) {
	n := f.active.Add(1)
	for {
		max := f.maxActive.Load()
		if n <= max || f.maxActive.CompareAndSwap(max, n) {
			break
		}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	opener, err := f.inner.NewOpener(ctx)
	if err != nil {
		f.active.Add(-1)
		return nil, err
	}
	return &trackingOpener{Opener: opener, parent: f}, nil
}

func (f *trackingFactory) ReleaseOpener(opener Opener) {
	f.inner.ReleaseOpener(opener)
}

type trackingOpener struct {
	Opener
	parent *trackingFactory
	once   sync.Once
}

func (o *trackingOpener) Close() error {
	o.once.Do(func() { o.parent.active.Add(-1) })
	return o.Opener.Close()
}

func TestExecuteSpotCheckRetryLocal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(100)
	writeTestFile(t, src, content)
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: int64(len(content))}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var fired atomic.Int64
	var mu sync.Mutex
	var deltas []int64
	// Corrupt the first byte of chunk 0 at the start sample on attempt 1 only.
	corrupt := func(task FileTask, attempt int, writePos int64, data []byte) []byte {
		if attempt == 1 && task.ChunkIndex == 0 && writePos == 0 {
			fired.Add(1)
			bad := append([]byte(nil), data...)
			bad[0] ^= 0xFF
			return bad
		}
		return nil
	}
	results, err := execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 2,
		func(task FileTask, n int64) {
			mu.Lock()
			deltas = append(deltas, n)
			mu.Unlock()
		}, corrupt)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if fired.Load() != 1 {
		t.Errorf("corruption fired %d times, want 1", fired.Load())
	}
	if results[0].Attempts != 2 || !results[0].Verified {
		t.Errorf("chunk 0 result = %+v, want verified after 2 attempts", results[0])
	}
	if results[1].Attempts != 1 || !results[1].Verified {
		t.Errorf("chunk 1 result = %+v, want verified on first attempt", results[1])
	}
	if got := readTestFile(t, dst); !bytes.Equal(got, content) {
		t.Errorf("destination content mismatch after retry")
	}
	mu.Lock()
	hasRewind := false
	var sum int64
	for _, d := range deltas {
		sum += d
		if d == -50 {
			hasRewind = true
		}
	}
	mu.Unlock()
	if !hasRewind {
		t.Errorf("progress deltas missing -50 rewind: %v", deltas)
	}
	if sum != 100 {
		t.Errorf("progress deltas sum = %d, want 100 after rewind", sum)
	}
}

func TestExecuteSpotCheckExhaustedLocal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(100)
	writeTestFile(t, src, content)
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: int64(len(content))}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var attempts atomic.Int64
	corrupt := func(task FileTask, attempt int, writePos int64, data []byte) []byte {
		if task.ChunkIndex == 0 && writePos == 0 {
			attempts.Add(1)
			bad := append([]byte(nil), data...)
			bad[0] ^= 0xFF
			return bad
		}
		return nil
	}
	results, err := execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 1, nil, corrupt)
	if err != nil {
		t.Fatalf("execute should return results with verified=false, got error: %v", err)
	}
	if attempts.Load() != SpotCheckMaxAttempts {
		t.Errorf("corruption attempts = %d, want %d", attempts.Load(), SpotCheckMaxAttempts)
	}
	if results[0].Verified || results[0].Attempts != SpotCheckMaxAttempts {
		t.Errorf("chunk 0 = %+v, want verified=false attempts=%d", results[0], SpotCheckMaxAttempts)
	}
	if !results[1].Verified || results[1].Attempts != 1 {
		t.Errorf("chunk 1 = %+v, want verified on first attempt", results[1])
	}
	if len(results[0].MD5) != 32 {
		t.Errorf("failed chunk should still report streamed md5, got %q", results[0].MD5)
	}
}

func TestExecutePreCanceled(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeTestFile(t, src, testContent(10))
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: 10}}, PlanOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Execute(ctx, tasks, LocalFactory{}, LocalFactory{}, 1, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Errorf("destination should not be created for a canceled transfer")
	}
}

func TestExecuteCancelDuringTransfer(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeTestFile(t, src, testContent(2*1024*1024))
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: 2 * 1024 * 1024}}, PlanOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		_, err := Execute(ctx, tasks, LocalFactory{}, LocalFactory{}, 1, func(task FileTask, n int64) {
			if n > 0 {
				once.Do(cancel)
			}
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancellation")
	}
}

func TestExecuteTaskErrorStopsWorkers(t *testing.T) {
	dir := t.TempDir()
	goodSrc := filepath.Join(dir, "good.bin")
	writeTestFile(t, goodSrc, testContent(100))
	tasks := make([]FileTask, 0, 8)
	for i := 0; i < 8; i++ {
		tasks = append(tasks, FileTask{
			SrcPath: goodSrc,
			DstPath: filepath.Join(dir, "out", "f"+string(rune('a'+i))),
			Start:   0, End: 100, TotalSize: 100, TotalChunks: 1,
		})
	}
	// One task points at a missing source: whichever worker picks it fails with
	// a typed local I/O error and the rest are canceled.
	tasks[0].SrcPath = filepath.Join(dir, "missing.bin")
	_, err := Execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, 4, nil)
	if !errors.Is(err, ErrLocalIO) {
		t.Fatalf("error = %v, want ErrLocalIO", err)
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound for missing local source", err)
	}
}

func TestExecuteValidationAndEmpty(t *testing.T) {
	if _, err := Execute(context.Background(), nil, nil, LocalFactory{}, 1, nil); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil src factory error = %v, want ErrInvalidOption", err)
	}
	if _, err := Execute(context.Background(), nil, LocalFactory{}, nil, 1, nil); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil dst factory error = %v, want ErrInvalidOption", err)
	}
	results, err := Execute(context.Background(), nil, LocalFactory{}, LocalFactory{}, 1, nil)
	if err != nil || len(results) != 0 {
		t.Errorf("empty tasks = (%v, %v), want empty nil error", results, err)
	}
	tasks := []FileTask{{SrcPath: "s", DstPath: "d", Start: 0, End: 1, TotalSize: 1, TotalChunks: 1}}
	if _, err := Execute(context.Background(), tasks, LocalFactory{}, LocalFactory{}, -1, nil); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative workers error = %v, want ErrInvalidOption", err)
	}
}

func TestLocalOpenerBasics(t *testing.T) {
	dir := t.TempDir()
	opener, err := (LocalFactory{}).NewOpener(context.Background())
	if err != nil {
		t.Fatalf("new opener: %v", err)
	}
	defer func() { _ = opener.Close() }()

	target := filepath.Join(dir, "nested", "file.bin")
	if err := opener.MkdirAll(target); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	data := testContent(10)
	if err := opener.PreAllocate(target, 100); err != nil {
		t.Fatalf("PreAllocate: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Size() != 100 {
		t.Fatalf("preallocated size = %v, err=%v; want 100", info, err)
	}
	// Idempotent preallocation must not truncate existing content of the same size.
	writeTestFile(t, target, data)
	if err := opener.PreAllocate(target, 10); err != nil {
		t.Fatalf("second PreAllocate: %v", err)
	}
	if got := readTestFile(t, target); !bytes.Equal(got, data) {
		t.Errorf("idempotent preallocation destroyed content")
	}

	// ReadWrite opens an existing file without truncating.
	f, err := opener.OpenFile(target, OpenReadWrite)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	if _, err := f.Seek(4, io.SeekStart); err != nil {
		t.Fatalf("seek rw: %v", err)
	}
	if _, err := f.Write([]byte("XYZ")); err != nil {
		t.Fatalf("write rw: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}
	want := append([]byte(nil), data...)
	copy(want[4:], "XYZ")
	if got := readTestFile(t, target); !bytes.Equal(got, want) {
		t.Errorf("rw write did not land at offset: got %x want %x", got, want)
	}

	// ReadWrite on a missing file fails with a typed error (no preallocation).
	if _, err := opener.OpenFile(filepath.Join(dir, "missing.bin"), OpenReadWrite); !errors.Is(err, ErrLocalIO) {
		t.Errorf("r+b missing file error = %v, want ErrLocalIO", err)
	}

	// Create truncates and creates parent dirs via MkdirAll.
	created := filepath.Join(dir, "other", "new.bin")
	if err := opener.MkdirAll(created); err != nil {
		t.Fatalf("MkdirAll created: %v", err)
	}
	f, err = opener.OpenFile(created, OpenCreate)
	if err != nil {
		t.Fatalf("open create: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write create: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close create: %v", err)
	}
	if got := readTestFile(t, created); !bytes.Equal(got, data) {
		t.Errorf("created content mismatch")
	}
	// Read on a missing file is a typed local error.
	if _, err := opener.OpenFile(filepath.Join(dir, "nope"), OpenRead); !errors.Is(err, ErrLocalIO) {
		t.Errorf("read missing error = %v, want ErrLocalIO", err)
	}
}

func TestCaptureSample(t *testing.T) {
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	var s []byte
	captureSample(&s, 0, 0, data)
	if string(s) != "0123456789abcdefghijklmnopqrstuv" {
		t.Errorf("start sample = %q", s)
	}
	s = nil
	captureSample(&s, 20, 0, data)
	if string(s) != string(data[20:52]) {
		t.Errorf("mid sample = %q", s)
	}
	s = nil
	captureSample(&s, 20, 21, data)
	if s != nil {
		t.Errorf("sample before buffer should stay nil, got %q", s)
	}
	s = nil
	captureSample(&s, 3, 0, data[:5])
	if string(s) != "34" {
		t.Errorf("clamped sample = %q, want 34", s)
	}
	// First sample wins.
	existing := []byte("x")
	captureSample(&existing, 0, 0, data)
	if string(existing) != "x" {
		t.Errorf("capture overwrote existing sample: %q", existing)
	}
}
