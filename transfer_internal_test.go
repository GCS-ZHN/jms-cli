package jms

import (
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/transfer"
)

func TestTransferOptionsConversion(t *testing.T) {
	var (
		gotTasks    []FileTask
		gotDeltas   []int64
		gotMessages []string
	)
	opts := TransferOptions{
		Workers:        7,
		Policy:         ChunkPolicyFilesOnly,
		SplitPolicy:    ChunkSplitFiles,
		ChunkThreshold: 1234,
		MinChunkSize:   99,
		NoVerify:       true,
		Recursive:      true,
		SkipHidden:     true,
		Chroot:         "./",
		MaxRetries:     2,
		Progress: func(task FileTask, bytesDone int64) {
			gotTasks = append(gotTasks, task)
			gotDeltas = append(gotDeltas, bytesDone)
		},
		Status: func(message string) { gotMessages = append(gotMessages, message) },
	}
	internal := opts.toInternal()
	if internal.Workers != 7 ||
		internal.Policy != transfer.ChunkPolicyFilesOnly ||
		internal.SplitPolicy != transfer.ChunkSplitFiles ||
		internal.ChunkThreshold != 1234 ||
		internal.MinChunkSize != 99 ||
		!internal.NoVerify ||
		!internal.Recursive ||
		!internal.SkipHidden ||
		internal.Chroot != "./" ||
		internal.MaxRetries != 2 {
		t.Fatalf("converted options = %+v", internal)
	}
	if internal.Connector != nil {
		t.Error("facade injected a connector; the engine must use the production connector")
	}
	if internal.Progress == nil || internal.Status == nil {
		t.Fatal("callbacks were not forwarded to the internal options")
	}

	task := transfer.FileTask{
		SrcPath:     "/local/a.bin",
		DstPath:     "/remote/a.bin.part0001",
		Start:       10,
		End:         20,
		TotalSize:   100,
		ChunkIndex:  1,
		TotalChunks: 2,
		MergeTo:     "/remote/a.bin",
		WriteOffset: 10,
	}
	internal.Progress(task, 42)
	if len(gotTasks) != 1 || len(gotDeltas) != 1 {
		t.Fatalf("progress callback captured %d tasks and %d deltas, want 1 and 1", len(gotTasks), len(gotDeltas))
	}
	want := FileTask{
		SrcPath:     "/local/a.bin",
		DstPath:     "/remote/a.bin.part0001",
		Start:       10,
		End:         20,
		TotalSize:   100,
		ChunkIndex:  1,
		TotalChunks: 2,
		MergeTo:     "/remote/a.bin",
		WriteOffset: 10,
	}
	if gotTasks[0] != want {
		t.Errorf("progress task = %+v, want %+v", gotTasks[0], want)
	}
	if gotDeltas[0] != 42 {
		t.Errorf("progress delta = %d, want 42", gotDeltas[0])
	}
	if gotTasks[0].ChunkSize() != 10 || !gotTasks[0].IsChunked() || !gotTasks[0].IsPartFile() || gotTasks[0].Filename() != "a.bin" {
		t.Errorf("public FileTask helpers returned wrong values for %+v", gotTasks[0])
	}

	internal.Status("verification round 1")
	if len(gotMessages) != 1 || gotMessages[0] != "verification round 1" {
		t.Errorf("status callback = %v, want one forwarded message", gotMessages)
	}
}

func TestTransferOptionsZeroCallbacks(t *testing.T) {
	internal := (TransferOptions{}).toInternal()
	if internal.Progress != nil || internal.Status != nil {
		t.Error("zero-value callbacks should stay nil")
	}
	if internal.Connector != nil {
		t.Error("zero options must not inject a connector")
	}
	if internal.Workers != 0 || internal.Policy != "" || internal.SplitPolicy != "" ||
		internal.ChunkThreshold != 0 || internal.MinChunkSize != 0 || internal.MaxRetries != 0 ||
		internal.NoVerify || internal.Recursive || internal.SkipHidden || internal.Chroot != "" {
		t.Errorf("zero options were changed during conversion: %+v", internal)
	}
}

func TestFileTaskConversionRoundTrip(t *testing.T) {
	public := FileTask{
		SrcPath:     "/src/a.bin",
		DstPath:     "/dst/a.bin.part0002",
		Start:       40,
		End:         60,
		TotalSize:   100,
		ChunkIndex:  2,
		TotalChunks: 3,
		MergeTo:     "/dst/a.bin",
		WriteOffset: 40,
	}
	internal := fileTaskToInternal(public)
	if internal.SrcPath != public.SrcPath || internal.DstPath != public.DstPath ||
		internal.Start != public.Start || internal.End != public.End ||
		internal.TotalSize != public.TotalSize || internal.ChunkIndex != public.ChunkIndex ||
		internal.TotalChunks != public.TotalChunks || internal.MergeTo != public.MergeTo ||
		internal.WriteOffset != public.WriteOffset {
		t.Fatalf("fileTaskToInternal = %+v, want %+v", internal, public)
	}
	if got := fileTaskFromInternal(internal); got != public {
		t.Errorf("round trip = %+v, want %+v", got, public)
	}
	if public.ChunkSize() != 20 || !public.IsChunked() || !public.IsPartFile() {
		t.Errorf("ChunkSize/IsChunked/IsPartFile = %d/%v/%v, want 20/true/true", public.ChunkSize(), public.IsChunked(), public.IsPartFile())
	}
	if got := public.Filename(); got != "a.bin" {
		t.Errorf("Filename() = %q, want merge target base a.bin", got)
	}

	whole := FileTask{
		SrcPath:     "/src/whole.txt",
		DstPath:     "/dst/whole.txt",
		Start:       0,
		End:         12,
		TotalSize:   12,
		ChunkIndex:  0,
		TotalChunks: 1,
	}
	if whole.ChunkSize() != 12 || whole.IsChunked() || whole.IsPartFile() {
		t.Errorf("whole-file helpers = %d/%v/%v, want 12/false/false", whole.ChunkSize(), whole.IsChunked(), whole.IsPartFile())
	}
	if got := whole.Filename(); got != "whole.txt" {
		t.Errorf("whole Filename() = %q, want whole.txt", got)
	}
}

func TestTransferSummaryConversion(t *testing.T) {
	summary := transferSummaryFromInternal(transfer.Summary{
		Direction:  "relay",
		Files:      3,
		Tasks:      7,
		Workers:    4,
		TotalBytes: 12345,
	})
	want := TransferSummary{Direction: "relay", Files: 3, Tasks: 7, Workers: 4, TotalBytes: 12345}
	if summary != want {
		t.Errorf("transferSummaryFromInternal = %+v, want %+v", summary, want)
	}
}

func TestBasicTypeConversions(t *testing.T) {
	server := ServerConfig{
		Name:         "prod",
		ID:           "id-1",
		Host:         "https://jump.example.com",
		Username:     "alice",
		Password:     "pw",
		OTPSecret:    "otp",
		Backend:      BackendKeyring,
		HasOTPSecret: true,
	}
	if got := serverConfigFromInternal(server.toInternal()); got != server {
		t.Errorf("ServerConfig round trip = %+v, want %+v", got, server)
	}
	if got := server.BaseURL(); got != "https://jump.example.com" {
		t.Errorf("ServerConfig.BaseURL() = %q", got)
	}

	asset := Asset{
		ID:       "a",
		Name:     "n",
		Address:  "addr",
		Platform: "p",
		Type:     "t",
		OrgID:    "o",
		Account:  "@USER",
		Protocol: "ssh",
	}
	if got := assetFromInternal(assetToInternal(asset)); got != asset {
		t.Errorf("Asset round trip = %+v, want %+v", got, asset)
	}

	for _, backend := range []CredentialBackend{BackendAuto, BackendKeyring, BackendAES} {
		if got := credentialBackendFromInternal(backend.toInternal()); got != backend {
			t.Errorf("CredentialBackend round trip = %q, want %q", got, backend)
		}
	}
}
