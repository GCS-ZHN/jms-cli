package transfer

import (
	"errors"
	"testing"
)

func TestPlanSmallFileSingleTask(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 100}}, PlanOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("got %d tasks, want 1", len(tasks))
	}
	task := tasks[0]
	if task.Start != 0 || task.End != 100 || task.ChunkSize() != 100 {
		t.Errorf("unexpected bounds: %+v", task)
	}
	if task.TotalChunks != 1 || task.IsChunked() || task.IsPartFile() || task.MergeTo != "" || task.WriteOffset != 0 {
		t.Errorf("unexpected task flags: %+v", task)
	}
}

func TestPlanChunkBoundariesSeek(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 101}}, PlanOptions{
		Workers: 4, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := [][2]int64{{0, 25}, {25, 50}, {50, 75}, {75, 100}, {100, 101}}
	if len(tasks) != len(want) {
		t.Fatalf("got %d tasks, want %d: %+v", len(tasks), len(want), tasks)
	}
	for i, w := range want {
		task := tasks[i]
		if task.Start != w[0] || task.End != w[1] {
			t.Errorf("task %d bounds = (%d,%d), want (%d,%d)", i, task.Start, task.End, w[0], w[1])
		}
		if task.WriteOffset != task.Start {
			t.Errorf("task %d write offset = %d, want %d", i, task.WriteOffset, task.Start)
		}
		if task.DstPath != "d" || task.MergeTo != "" || task.IsPartFile() {
			t.Errorf("task %d dst/merge unexpected: %+v", i, task)
		}
		if task.TotalChunks != 5 || !task.IsChunked() || task.ChunkIndex != i || task.TotalSize != 101 {
			t.Errorf("task %d metadata unexpected: %+v", i, task)
		}
	}
}

func TestPlanChunkSizeFloor(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 100}}, PlanOptions{
		Workers: 4, ChunkThreshold: 10, MinChunkSize: 40,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := [][2]int64{{0, 40}, {40, 80}, {80, 100}}
	if len(tasks) != len(want) {
		t.Fatalf("got %d tasks, want %d", len(tasks), len(want))
	}
	for i, w := range want {
		if tasks[i].Start != w[0] || tasks[i].End != w[1] {
			t.Errorf("task %d = (%d,%d), want (%d,%d)", i, tasks[i].Start, tasks[i].End, w[0], w[1])
		}
	}
}

func TestPlanSplitFilesPolicy(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "/dst/big.bin", Size: 100}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, SplitPolicy: ChunkSplitFiles, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	if tasks[0].DstPath != "/dst/big.bin.part0000" || tasks[1].DstPath != "/dst/big.bin.part0001" {
		t.Errorf("unexpected part paths: %q, %q", tasks[0].DstPath, tasks[1].DstPath)
	}
	for i, task := range tasks {
		if task.MergeTo != "/dst/big.bin" || task.WriteOffset != 0 || !task.IsPartFile() {
			t.Errorf("task %d unexpected: %+v", i, task)
		}
		if !task.IsChunked() || task.TotalChunks != 2 || task.ChunkIndex != i {
			t.Errorf("task %d metadata unexpected: %+v", i, task)
		}
	}
	if tasks[0].Start != 0 || tasks[0].End != 50 || tasks[1].Start != 50 || tasks[1].End != 100 {
		t.Errorf("unexpected part bounds: (%d,%d) (%d,%d)", tasks[0].Start, tasks[0].End, tasks[1].Start, tasks[1].End)
	}
}

func TestPlanFilesOnlyDisablesChunking(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 1000}}, PlanOptions{
		Workers: 4, ChunkThreshold: 10, Policy: ChunkPolicyFilesOnly, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 1 || tasks[0].IsChunked() || tasks[0].Start != 0 || tasks[0].End != 1000 {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
}

func TestPlanSingleWorkerDisablesChunking(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 1000}}, PlanOptions{
		Workers: 1, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 1 || tasks[0].IsChunked() {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
}

func TestPlanDefaults(t *testing.T) {
	// Default threshold is 256 MiB, strict greater-than: 256 MiB itself is not
	// split, one byte more is split with the default 16 MiB floor.
	exact := DefaultChunkThreshold
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: exact}}, PlanOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tasks) != 1 || tasks[0].IsChunked() {
		t.Fatalf("file exactly at threshold should not be chunked: %+v", tasks)
	}
	over := exact + 1
	tasks, err = PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: over}}, PlanOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// size/4 = 64 MiB+ => chunk size 64 MiB, so 5 chunks (4*64MiB + remainder).
	wantChunk := over / DefaultWorkers
	wantChunks := (over + wantChunk - 1) / wantChunk
	if len(tasks) != int(wantChunks) {
		t.Fatalf("got %d tasks, want %d", len(tasks), wantChunks)
	}
	if tasks[0].ChunkSize() != wantChunk {
		t.Errorf("first chunk size = %d, want %d", tasks[0].ChunkSize(), wantChunk)
	}
	// Minimum chunk size floor: a file just above threshold with many workers
	// would otherwise produce tiny chunks.
	tasks, err = PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 30 * 1024 * 1024}}, PlanOptions{
		Workers: 8, ChunkThreshold: 1024,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 30 MiB / 8 = 3.75 MiB < 16 MiB floor, so chunk size is 16 MiB -> 2 chunks.
	if len(tasks) != 2 || tasks[0].ChunkSize() != MinChunkSize || tasks[1].ChunkSize() != 30*1024*1024-MinChunkSize {
		t.Fatalf("unexpected floor tasks: %+v", tasks)
	}
}

func TestPlanMultipleFilesKeepsOrder(t *testing.T) {
	files := []FileInfo{
		{SrcPath: "s1", DstPath: "d1", Size: 100},
		{SrcPath: "s2", DstPath: "d2", Size: 0},
		{SrcPath: "s3", DstPath: "d3", Size: 1000},
	}
	tasks, err := PlanTransfer(files, PlanOptions{Workers: 2, ChunkThreshold: 500, MinChunkSize: 1})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// s1 (100 <= 500) -> 1 task; s2 (0) -> 1 task; s3 (1000 > 500) -> chunk 500 -> 2 tasks.
	if len(tasks) != 4 {
		t.Fatalf("got %d tasks, want 4: %+v", len(tasks), tasks)
	}
	if tasks[0].SrcPath != "s1" || tasks[1].SrcPath != "s2" || tasks[2].SrcPath != "s3" || tasks[3].SrcPath != "s3" {
		t.Errorf("unexpected task order: %+v", tasks)
	}
	if tasks[1].End != 0 || tasks[1].ChunkSize() != 0 {
		t.Errorf("empty file task should have zero length: %+v", tasks[1])
	}
}

func TestPlanValidation(t *testing.T) {
	cases := []struct {
		name string
		opts PlanOptions
	}{
		{name: "negative workers", opts: PlanOptions{Workers: -1}},
		{name: "bad policy", opts: PlanOptions{Policy: ChunkPolicy("nope")}},
		{name: "bad split policy", opts: PlanOptions{SplitPolicy: ChunkSplitPolicy("nope")}},
		{name: "negative threshold", opts: PlanOptions{ChunkThreshold: -1}},
		{name: "negative min chunk", opts: PlanOptions{MinChunkSize: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: 1}}, tc.opts); !errors.Is(err, ErrInvalidOption) {
				t.Errorf("error %v does not wrap ErrInvalidOption", err)
			}
		})
	}
	if _, err := PlanTransfer([]FileInfo{{SrcPath: "s", DstPath: "d", Size: -5}}, PlanOptions{}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("negative file size should be rejected")
	}
}

func TestParsePolicies(t *testing.T) {
	for _, in := range []string{"", "full", "FULL"} {
		got, err := ParseChunkPolicy(in)
		if err != nil || got != ChunkPolicyFull {
			t.Errorf("ParseChunkPolicy(%q) = %q, %v; want full", in, got, err)
		}
	}
	if got, err := ParseChunkPolicy("Files_Only"); err != nil || got != ChunkPolicyFilesOnly {
		t.Errorf("ParseChunkPolicy Files_Only = %q, %v", got, err)
	}
	if _, err := ParseChunkPolicy("bogus"); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("bad chunk policy error not ErrInvalidOption: %v", err)
	}
	for _, in := range []string{"", "seek", "SEEK"} {
		got, err := ParseSplitPolicy(in)
		if err != nil || got != ChunkSplitSeek {
			t.Errorf("ParseSplitPolicy(%q) = %q, %v; want seek", in, got, err)
		}
	}
	if got, err := ParseSplitPolicy("Split-Files"); err != nil || got != ChunkSplitFiles {
		t.Errorf("ParseSplitPolicy Split-Files = %q, %v", got, err)
	}
	if _, err := ParseSplitPolicy("bogus"); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("bad split policy error not ErrInvalidOption: %v", err)
	}
}

func TestFileTaskHelpers(t *testing.T) {
	task := FileTask{SrcPath: "/src/a.bin", DstPath: "/dst/a.bin.part0001", Start: 50, End: 100, MergeTo: "/dst/a.bin"}
	if task.ChunkSize() != 50 || !task.IsPartFile() || task.Filename() != "a.bin" {
		t.Errorf("unexpected helpers on part task: %+v", task)
	}
	whole := FileTask{SrcPath: "dir/sub/f.txt", DstPath: "d", Start: 0, End: 1}
	if whole.Filename() != "f.txt" || whole.IsChunked() || whole.IsPartFile() {
		t.Errorf("unexpected helpers on whole task: %+v", whole)
	}
}
