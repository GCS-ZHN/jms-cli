package transfer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func splitResults(t *testing.T, target string, size int64, nWorkers int, threshold int64) []TaskResult {
	t.Helper()
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "/src/big.bin", DstPath: target, Size: size}}, PlanOptions{
		Workers: nWorkers, ChunkThreshold: threshold, SplitPolicy: ChunkSplitFiles, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	results := make([]TaskResult, 0, len(tasks))
	for _, task := range tasks {
		results = append(results, TaskResult{Task: task, BytesDone: task.ChunkSize(), MD5: strings.Repeat("a", 32), Verified: true, Attempts: 1})
	}
	return results
}

func TestMergePartsSuccessAndCommand(t *testing.T) {
	results := splitResults(t, "/dst/big.bin", 100, 2, 10) // 2 parts of 50
	groups := GroupPartsByMergeTarget(results)
	runner := &fakeRunner{handler: func(command string, timeout time.Duration) ([]byte, []byte, int, error) {
		if timeout != MergeTimeout {
			t.Errorf("merge timeout = %v, want %v", timeout, MergeTimeout)
		}
		return []byte("100\n__MERGE_OK__\n"), nil, 0, nil
	}}
	if err := MergeParts(context.Background(), runner, groups, false, "/"); err != nil {
		t.Fatalf("MergeParts: %v", err)
	}
	calls := runner.recorded()
	if len(calls) != 1 {
		t.Fatalf("got %d commands, want 1", len(calls))
	}
	want := "cat /dst/big.bin.part0000 /dst/big.bin.part0001 > /dst/big.bin && stat -c %s /dst/big.bin && echo __MERGE_OK__"
	if calls[0].command != want {
		t.Errorf("command = %q\nwant      %q", calls[0].command, want)
	}
}

func TestMergePartsCleanupAndChrootQuoting(t *testing.T) {
	results := splitResults(t, "/dst/a b'b.bin", 100, 2, 10)
	groups := GroupPartsByMergeTarget(results)
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("100\n__MERGE_OK__\n"), nil, 0, nil
	}}
	if err := MergeParts(context.Background(), runner, groups, true, "./"); err != nil {
		t.Fatalf("MergeParts: %v", err)
	}
	want := `cat './dst/a b'"'"'b.bin.part0000' './dst/a b'"'"'b.bin.part0001' > './dst/a b'"'"'b.bin' && stat -c %s './dst/a b'"'"'b.bin' && rm -f './dst/a b'"'"'b.bin.part0000' './dst/a b'"'"'b.bin.part0001' && echo __MERGE_OK__`
	if got := runner.recorded()[0].command; got != want {
		t.Errorf("command = %q\nwant      %q", got, want)
	}

	// Custom absolute chroot prefixes relative SFTP paths.
	results = splitResults(t, "out/f.bin", 10, 2, 1)
	groups = GroupPartsByMergeTarget(results)
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("10\n__MERGE_OK__\n"), nil, 0, nil
	}}
	if err := MergeParts(context.Background(), runner, groups, false, "/tmp/root/"); err != nil {
		t.Fatalf("MergeParts chroot: %v", err)
	}
	want = "cat /tmp/root/out/f.bin.part0000 /tmp/root/out/f.bin.part0001 > /tmp/root/out/f.bin && stat -c %s /tmp/root/out/f.bin && echo __MERGE_OK__"
	if got := runner.recorded()[0].command; got != want {
		t.Errorf("chroot command = %q\nwant            %q", got, want)
	}
}

func TestMergePartsMultipleGroupsOrdered(t *testing.T) {
	first := splitResults(t, "/dst/a.bin", 20, 2, 1)
	second := splitResults(t, "/dst/b.bin", 20, 2, 1)
	results := append(append([]TaskResult{}, second...), first...)
	groups := GroupPartsByMergeTarget(results)
	if len(groups) != 2 || groups[0].Target != "/dst/b.bin" || groups[1].Target != "/dst/a.bin" {
		t.Fatalf("unexpected group order: %+v", groups)
	}
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("20\n__MERGE_OK__\n"), nil, 0, nil
	}}
	if err := MergeParts(context.Background(), runner, groups, false, "/"); err != nil {
		t.Fatalf("MergeParts: %v", err)
	}
	calls := runner.recorded()
	if len(calls) != 2 || !strings.Contains(calls[0].command, "/dst/b.bin") || !strings.Contains(calls[1].command, "/dst/a.bin") {
		t.Errorf("commands out of order: %+v", calls)
	}
}

func TestMergePartsFailureModes(t *testing.T) {
	results := splitResults(t, "/dst/big.bin", 100, 2, 10)
	groups := GroupPartsByMergeTarget(results)

	// Sentinel missing (cat failed).
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("cat: /dst/big.bin.part0000: No such file\n"), []byte("cat: cannot open"), 1, nil
	}}
	err := MergeParts(context.Background(), runner, groups, false, "/")
	if !errors.Is(err, ErrRemoteCommand) || !errors.Is(err, ErrVerify) {
		t.Errorf("missing sentinel error = %v, want ErrRemoteCommand+ErrVerify", err)
	}
	var mergeErr *MergeError
	if !errors.As(err, &mergeErr) || mergeErr.Target != "/dst/big.bin" {
		t.Errorf("error should be *MergeError for target, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "merge failed for /dst/big.bin") {
		t.Errorf("error = %v, want merge failed message", err)
	}

	// Size mismatch.
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("99\n__MERGE_OK__\n"), nil, 0, nil
	}}
	err = MergeParts(context.Background(), runner, groups, false, "/")
	if !errors.Is(err, ErrVerify) || !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("size mismatch error = %v, want ErrVerify+ErrRemoteCommand", err)
	}
	if !strings.Contains(err.Error(), "merge size mismatch for /dst/big.bin: expected 100, got 99") {
		t.Errorf("unexpected size mismatch message: %v", err)
	}

	// Unparseable size (sentinel present but no stat line before it).
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("__MERGE_OK__\n"), nil, 0, nil
	}}
	err = MergeParts(context.Background(), runner, groups, false, "/")
	if !errors.Is(err, ErrVerify) || !strings.Contains(err.Error(), "could not parse size") {
		t.Errorf("parse failure error = %v, want merge size check failed", err)
	}
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("not-a-number\n__MERGE_OK__\n"), nil, 0, nil
	}}
	err = MergeParts(context.Background(), runner, groups, false, "/")
	if !errors.Is(err, ErrVerify) || !strings.Contains(err.Error(), "could not parse size") {
		t.Errorf("non-numeric size error = %v, want merge size check failed", err)
	}

	// Runner error (timeout/cancel) is preserved.
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return nil, nil, 0, context.DeadlineExceeded
	}}
	err = MergeParts(context.Background(), runner, groups, false, "/")
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("runner error = %v, want DeadlineExceeded + ErrRemoteCommand", err)
	}
	if !strings.Contains(err.Error(), "merge SSH exec failed for /dst/big.bin") {
		t.Errorf("runner error message = %v", err)
	}

	// Canceled context fails before executing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner = &fakeRunner{}
	err = MergeParts(ctx, runner, groups, false, "/")
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrVerify) {
		t.Errorf("canceled merge error = %v, want context.Canceled + ErrVerify", err)
	}
	if len(runner.recorded()) != 0 {
		t.Errorf("canceled merge should not execute commands")
	}
}

func TestMergePartsNoGroupsAndNilRunner(t *testing.T) {
	runner := &fakeRunner{}
	if err := MergeParts(context.Background(), runner, nil, false, "/"); err != nil {
		t.Errorf("empty groups error = %v", err)
	}
	if len(runner.recorded()) != 0 {
		t.Errorf("empty groups should not execute commands")
	}
	groups := GroupPartsByMergeTarget(splitResults(t, "/dst/big.bin", 100, 2, 10))
	err := MergeParts(context.Background(), nil, groups, false, "/")
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil runner error = %v, want ErrInvalidOption", err)
	}
	if !strings.Contains(err.Error(), "split-files policy requires a remote dst") {
		t.Errorf("nil runner message = %v", err)
	}
	// Parts passed unsorted are sorted before building the cat command.
	unsorted := MergeGroup{Target: "/dst/x", Parts: []TaskResult{groups[0].Parts[1], groups[0].Parts[0]}}
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("100\n__MERGE_OK__\n"), nil, 0, nil
	}}
	if err := MergeParts(context.Background(), runner, []MergeGroup{unsorted}, false, "/"); err != nil {
		t.Fatalf("unsorted MergeParts: %v", err)
	}
	cmd := runner.recorded()[0].command
	if !strings.Contains(cmd, ".part0000 ") || strings.Index(cmd, ".part0000") > strings.Index(cmd, ".part0001") {
		t.Errorf("parts not sorted in command: %q", cmd)
	}
}
