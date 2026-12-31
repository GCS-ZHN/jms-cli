package transfer

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// probeFactory wraps an OpenerFactory and records the largest read request
// and write buffer seen by the engine. It proves the engine streams with a
// fixed-size buffer instead of buffering files in memory.
type probeFactory struct {
	inner    OpenerFactory
	mu       sync.Mutex
	maxRead  int
	maxWrite int
}

func (f *probeFactory) NewOpener(ctx context.Context) (Opener, error) {
	opener, err := f.inner.NewOpener(ctx)
	if err != nil {
		return nil, err
	}
	return &probeOpener{Opener: opener, parent: f}, nil
}

func (f *probeFactory) ReleaseOpener(opener Opener) { f.inner.ReleaseOpener(opener) }

func (f *probeFactory) noteRead(n int) {
	f.mu.Lock()
	if n > f.maxRead {
		f.maxRead = n
	}
	f.mu.Unlock()
}

func (f *probeFactory) noteWrite(n int) {
	f.mu.Lock()
	if n > f.maxWrite {
		f.maxWrite = n
	}
	f.mu.Unlock()
}

func (f *probeFactory) peaks() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxRead, f.maxWrite
}

type probeOpener struct {
	Opener
	parent *probeFactory
}

func (o *probeOpener) OpenFile(path string, mode OpenMode) (File, error) {
	file, err := o.Opener.OpenFile(path, mode)
	if err != nil {
		return nil, err
	}
	return &probeFile{File: file, parent: o.parent}, nil
}

type probeFile struct {
	File
	parent *probeFactory
}

func (f *probeFile) Read(p []byte) (int, error) {
	f.parent.noteRead(len(p))
	return f.File.Read(p)
}

func (f *probeFile) Write(p []byte) (int, error) {
	f.parent.noteWrite(len(p))
	return f.File.Write(p)
}

func TestExecuteBoundedReadsAndWrites(t *testing.T) {
	dir := t.TempDir()
	const size = 2 << 20
	content := testContent(size)
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeTestFile(t, src, content)

	tasks, err := PlanTransfer([]FileInfo{{SrcPath: src, DstPath: dst, Size: size}}, PlanOptions{
		Workers: 2, ChunkThreshold: 1024 * 1024, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(tasks) != 2 || tasks[0].ChunkSize() != 1024*1024 {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
	srcProbe := &probeFactory{inner: LocalFactory{}}
	dstProbe := &probeFactory{inner: LocalFactory{}}
	var maxDelta atomic.Int64
	progress := func(_ FileTask, n int64) {
		if n > 0 {
			for {
				cur := maxDelta.Load()
				if n <= cur || maxDelta.CompareAndSwap(cur, n) {
					break
				}
			}
		}
	}
	results, err := Execute(context.Background(), tasks, srcProbe, dstProbe, 2, progress)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := readTestFile(t, dst); !bytes.Equal(got, content) {
		t.Fatalf("destination content mismatch")
	}
	var sum int64
	for _, r := range results {
		sum += r.BytesDone
	}
	if sum != size {
		t.Errorf("sum bytes = %d, want %d", sum, size)
	}
	maxRead, _ := srcProbe.peaks()
	_, maxWrite := dstProbe.peaks()
	if maxRead > SFTPBufferSize || maxRead == 0 {
		t.Errorf("source max read request = %d, want 0 < n <= %d", maxRead, SFTPBufferSize)
	}
	if maxWrite > SFTPBufferSize || maxWrite == 0 {
		t.Errorf("destination max write = %d, want 0 < n <= %d", maxWrite, SFTPBufferSize)
	}
	if maxDelta.Load() > SFTPBufferSize {
		t.Errorf("max progress delta = %d, want <= %d", maxDelta.Load(), SFTPBufferSize)
	}
}

// TestRelayStreamsWithBoundedMemory relays a 16 MiB file between two real
// in-process SFTP endpoints while sampling live Go heap. Streaming keeps live
// heap growth far below the file size; an implementation that buffered the
// file (or wrote it to a local temp file and read it back) would need at
// least the file size in live memory.
func TestRelayStreamsWithBoundedMemory(t *testing.T) {
	requirePOSIXShellServer(t)
	if testing.Short() {
		t.Skip("skipping streaming memory check in short mode")
	}
	const size = 16 << 20
	env := newRelayEnv(t)
	content := testContent(size)
	srcRemote := filepath.Join(env.srcSrv.root, "big.bin")
	writeTestFile(t, srcRemote, content)
	dstRemote := filepath.Join(env.dstSrv.root, "big.bin")

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	stop := make(chan struct{})
	peakCh := make(chan uint64, 1)
	go func() {
		var peak uint64
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				peakCh <- peak
				return
			case <-ticker.C:
				runtime.GC()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapAlloc > peak {
					peak = m.HeapAlloc
				}
			}
		}
	}()

	var maxDelta atomic.Int64
	var progressSum atomic.Int64
	status := &statusRecorder{}
	summary, err := env.relay(context.Background(), relaySpecOf(srcRemote, dstRemote), func(o *Options) {
		o.Workers = 1
		o.Policy = ChunkPolicyFilesOnly
		o.NoVerify = true
		o.Status = status.add
		o.Progress = func(_ FileTask, n int64) {
			if n > 0 {
				progressSum.Add(n)
				for {
					cur := maxDelta.Load()
					if n <= cur || maxDelta.CompareAndSwap(cur, n) {
						break
					}
				}
			}
		}
	})
	close(stop)
	peak := <-peakCh
	if err != nil {
		t.Fatalf("16 MiB relay: %v", err)
	}
	if summary.TotalBytes != size {
		t.Errorf("summary = %+v, want %d bytes", summary, size)
	}
	if got := progressSum.Load(); got != size {
		t.Errorf("progress sum = %d, want %d", got, size)
	}
	if got := maxDelta.Load(); got > SFTPBufferSize {
		t.Errorf("max progress delta = %d, want <= %d (bounded streaming buffer)", got, SFTPBufferSize)
	}
	// Confirm the streamed bytes are intact before reporting heap numbers.
	if got := readTestFile(t, dstRemote); !bytes.Equal(got, content) {
		t.Fatalf("relayed 16 MiB content mismatch")
	}
	var growth int64
	if peak > base.HeapAlloc {
		growth = int64(peak - base.HeapAlloc)
	}
	t.Logf("live heap: baseline=%d peak=%d growth=%d for a %d-byte relay", base.HeapAlloc, peak, growth, size)
	// Streaming growth is normally a few MiB (SFTP buffers, md5, test server);
	// buffering the file would show at least 16 MiB. 12 MiB leaves headroom for
	// GC timing and race-detector bookkeeping.
	const limit = 12 << 20
	if growth > limit {
		t.Errorf("live heap grew by %d bytes during a %d-byte relay (limit %d); streaming may be buffering", growth, size, limit)
	}
	if got := status.messages(); len(got) != 1 || got[0] != "[OK] Relay complete: 16777216 bytes (1 file(s), 1 workers)." {
		t.Errorf("status = %q", got)
	}
	env.assertEndpointsClosed(t)
}
