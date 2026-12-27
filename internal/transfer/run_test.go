package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunTransferEmptyFiles(t *testing.T) {
	status := &statusRecorder{}
	summary, err := RunTransfer(context.Background(), nil, nil, nil, RunOptions{
		Direction: "upload",
		Status:    status.add,
	})
	if err != nil {
		t.Fatalf("empty RunTransfer: %v", err)
	}
	if got := status.messages(); len(got) != 1 || got[0] != "No files to transfer." {
		t.Errorf("status = %q, want No files to transfer.", got)
	}
	if summary.Direction != "upload" || summary.Files != 0 || summary.Tasks != 0 || summary.Workers != DefaultWorkers || summary.TotalBytes != 0 {
		t.Errorf("summary = %+v", summary)
	}
}

func TestRunTransferNoChunkIdentified(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(10)
	writeTestFile(t, src, content)
	streamMD5 := md5Hex(content)

	srcHasher := &fakeHasher{full: map[string]string{src: strings.Repeat("a", 32)}}
	dstHasher := &fakeHasher{
		full:   map[string]string{dst: strings.Repeat("b", 32)},
		ranges: map[string][]string{dst: {streamMD5}}, // chunk content matches streamed bytes
	}
	status := &statusRecorder{}
	_, err := RunTransfer(context.Background(), []FileInfo{{SrcPath: src, DstPath: dst, Size: 10}}, LocalFactory{}, LocalFactory{}, RunOptions{
		Direction: "upload",
		SrcHasher: srcHasher,
		DstHasher: dstHasher,
		Status:    status.add,
	})
	if err == nil {
		t.Fatal("expected failure when full md5 mismatches but no chunk is corrupt")
	}
	if !errors.Is(err, ErrVerify) {
		t.Errorf("error = %v, want ErrVerify", err)
	}
	var verifyErr *VerificationError
	if !errors.As(err, &verifyErr) {
		t.Errorf("error %T = %v, want *VerificationError", err, err)
	}
	if !strings.Contains(err.Error(), "md5 mismatch but no chunk identified as corrupt") ||
		!strings.Contains(err.Error(), "Refusing to retry blindly") {
		t.Errorf("error = %v, want no-chunk-identified message", err)
	}
	if got := status.count("[verify] round"); got != 1 {
		t.Errorf("verify rounds = %d, want 1: %q", got, status.messages())
	}
	if got := status.count("[FAIL] md5 mismatch"); got != 1 {
		t.Errorf("failure messages = %d, want 1: %q", got, status.messages())
	}
	if got := status.count("[retry]"); got != 0 {
		t.Errorf("must not blindly retry: %q", status.messages())
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("must not report success: %q", status.messages())
	}
	if len(dstHasher.rangeCalls) != 1 {
		t.Errorf("range drill-down calls = %d, want 1", len(dstHasher.rangeCalls))
	}
}

func TestRunTransferGivesUpAfterRetries(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(10)
	writeTestFile(t, src, content)

	srcHasher := &fakeHasher{full: map[string]string{src: strings.Repeat("a", 32)}}
	dstHasher := &fakeHasher{
		full:   map[string]string{dst: strings.Repeat("b", 32)},
		ranges: map[string][]string{dst: {strings.Repeat("c", 32)}}, // always disagree
	}
	status := &statusRecorder{}
	progress := newProgressRecorder()
	_, err := RunTransfer(context.Background(), []FileInfo{{SrcPath: src, DstPath: dst, Size: 10}}, LocalFactory{}, LocalFactory{}, RunOptions{
		Direction:  "upload",
		MaxRetries: 1,
		SrcHasher:  srcHasher,
		DstHasher:  dstHasher,
		Status:     status.add,
		Progress:   progress.add,
	})
	if err == nil {
		t.Fatal("expected giving-up error")
	}
	if !errors.Is(err, ErrVerify) {
		t.Errorf("error = %v, want ErrVerify", err)
	}
	var verifyErr *VerificationError
	if !errors.As(err, &verifyErr) {
		t.Errorf("error %T = %v, want *VerificationError", err, err)
	}
	if !strings.Contains(err.Error(), "md5 mismatch after 1 retries; giving up. 1 chunk(s) still bad") {
		t.Errorf("error = %v, want giving-up message", err)
	}
	if got := status.count("[verify] round"); got != 2 {
		t.Errorf("verify rounds = %d, want 2: %q", got, status.messages())
	}
	if got := status.count("[FAIL] md5 mismatch"); got != 2 {
		t.Errorf("failure messages = %d, want 2: %q", got, status.messages())
	}
	if got := status.count("[retry] re-transmitting 1 corrupt chunk(s) ..."); got != 1 {
		t.Errorf("retry messages = %d, want 1: %q", got, status.messages())
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("must not report success: %q", status.messages())
	}
	// Initial write (10) + one retransmit of the single bad chunk (10).
	if got := progress.sum(); got != 20 {
		t.Errorf("progress sum = %d, want 20", got)
	}
	// Local destination was written and rewritten.
	if got := readTestFile(t, dst); string(got) != string(content) {
		t.Errorf("destination content mismatch")
	}
}

func TestRunTransferSplitFilesWithoutMergeRunner(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	content := testContent(200)
	writeTestFile(t, src, content)
	status := &statusRecorder{}
	_, err := RunTransfer(context.Background(), []FileInfo{{SrcPath: src, DstPath: dst, Size: 200}}, LocalFactory{}, LocalFactory{}, RunOptions{
		Workers:        2,
		ChunkThreshold: 10,
		MinChunkSize:   1,
		SplitPolicy:    ChunkSplitFiles,
		Direction:      "upload",
		Status:         status.add,
	})
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("error = %v, want ErrInvalidOption", err)
	}
	if err == nil || !strings.Contains(err.Error(), "split-files policy requires a remote dst with SSH exec access") {
		t.Errorf("error = %v, want merge runner requirement message", err)
	}
	// Parts were written before the merge step failed, and remain in place.
	for _, suffix := range []string{".part0000", ".part0001"} {
		if _, statErr := os.Stat(dst + suffix); statErr != nil {
			t.Errorf("part file %s should exist after failed merge: %v", dst+suffix, statErr)
		}
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Errorf("merged target should not exist without a merge runner")
	}
	if got := status.count("complete"); got != 0 {
		t.Errorf("must not report success: %q", status.messages())
	}
}

func TestRunTransferValidation(t *testing.T) {
	files := []FileInfo{{SrcPath: "s", DstPath: "d", Size: 1}}
	if _, err := RunTransfer(context.Background(), files, nil, LocalFactory{}, RunOptions{}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil src factory error = %v, want ErrInvalidOption", err)
	}
	if _, err := RunTransfer(context.Background(), files, LocalFactory{}, nil, RunOptions{}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil dst factory error = %v, want ErrInvalidOption", err)
	}
	if _, err := RunTransfer(context.Background(), files, LocalFactory{}, LocalFactory{}, RunOptions{Workers: -1}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative workers error = %v, want ErrInvalidOption", err)
	}
	if _, err := RunTransfer(context.Background(), files, LocalFactory{}, LocalFactory{}, RunOptions{Policy: ChunkPolicy("nope")}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("bad policy error = %v, want ErrInvalidOption", err)
	}
	if _, err := RunTransfer(context.Background(), files, LocalFactory{}, LocalFactory{}, RunOptions{MaxRetries: -1}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative max retries error = %v, want ErrInvalidOption", err)
	}
}

func TestOptionsValidateBeforeConnecting(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "f.bin")
	writeTestFile(t, src, testContent(10))
	spec := uploadSpec(src, "/remote/f.bin")
	cases := []struct {
		name string
		opts Options
	}{
		{"negative workers", Options{Workers: -1}},
		{"bad policy", Options{Policy: ChunkPolicy("bogus")}},
		{"bad split policy", Options{SplitPolicy: ChunkSplitPolicy("bogus")}},
		{"negative chunk threshold", Options{ChunkThreshold: -1}},
		{"negative min chunk size", Options{MinChunkSize: -1}},
		{"negative max retries", Options{MaxRetries: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// No connector is configured: validation must fail before any dial.
			_, err := Direct(context.Background(), nil, jumpserverAssetForTest(), spec, tc.opts)
			if !errors.Is(err, ErrInvalidOption) {
				t.Errorf("error = %v, want ErrInvalidOption", err)
			}
		})
	}
	// Empty remote path is an invalid spec, checked before dialing.
	_, err := Direct(context.Background(), nil, jumpserverAssetForTest(), TransferSpec{LocalPath: src, IsUpload: true}, Options{})
	if !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("empty remote path error = %v, want ErrInvalidSpec", err)
	}
	if _, err := RunDirect(context.Background(), nil, jumpserverAssetForTest(), "./a", "./b", Options{}); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("RunDirect local/local error = %v, want ErrInvalidSpec", err)
	}
	if _, err := RunDirect(context.Background(), nil, jumpserverAssetForTest(), "h1:/a", "h2:/b", Options{}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("RunDirect relay error = %v, want ErrUnsupported", err)
	}
}
