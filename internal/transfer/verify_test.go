package transfer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

func TestParseMD5Line(t *testing.T) {
	const sum = "0123456789abcdef0123456789abcdef"
	cases := []struct {
		in   string
		want string
	}{
		{sum + "  /remote/file", sum},
		{strings.ToUpper(sum) + "  /f", sum},
		{"  " + sum + "  ./f\n", sum},
		{"", ""},
		{"md5sum: /x: No such file or directory", ""},
		{"zzzz" + sum[4:], ""},
		{sum[:31], ""},
		{sum + "0  /f", ""},
	}
	for _, tc := range cases {
		if got := parseMD5Line(tc.in); got != tc.want {
			t.Errorf("parseMD5Line(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTranslateRemotePath(t *testing.T) {
	cases := []struct{ chroot, path, want string }{
		{"/", "/a/b", "/a/b"},
		{"", "/a/b", "/a/b"},
		{"./", "/a/b", "./a/b"},
		{".", "a/b", "./a/b"},
		{"/tmp/", "/a", "/tmp/a"},
		{"/tmp", "/a", "/tmp/a"},
		{"./", "a/b", "./a/b"},
		{"/tmp", "a/b", "/tmp/a/b"},
		{"///", "/a", "/a"},
	}
	for _, tc := range cases {
		if got := TranslateRemotePath(tc.chroot, tc.path); got != tc.want {
			t.Errorf("TranslateRemotePath(%q, %q) = %q, want %q", tc.chroot, tc.path, got, tc.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "''"},
		{"/data/f.bin", "/data/f.bin"},
		{"abc_DEF-123@%+=:,./", "abc_DEF-123@%+=:,./"},
		{"/data/a b", "'/data/a b'"},
		{"a'b", `'a'"'"'b'`},
		{"$HOME", "'$HOME'"},
		{"a\nb", "'a\nb'"},
	}
	for _, tc := range cases {
		if got := shellQuote(tc.in); got != tc.want {
			t.Errorf("shellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ──── LocalHasher ────────────────────────────────────────────────

func TestLocalHasherFullAndRanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.bin")
	content := testContent(1000)
	writeTestFile(t, path, content)
	h := LocalHasher{}

	full, err := h.MD5Full(context.Background(), path)
	if err != nil || full != md5Hex(content) {
		t.Fatalf("MD5Full = %q, %v; want %q", full, err, md5Hex(content))
	}
	ranges := []ByteRange{{Start: 0, Length: 10}, {Start: 10, Length: 20}, {Start: 0, Length: 0}}
	got, err := h.MD5Ranges(context.Background(), path, ranges)
	if err != nil {
		t.Fatalf("MD5Ranges: %v", err)
	}
	want := []string{md5Hex(content[0:10]), md5Hex(content[10:30]), ""}
	if len(got) != len(want) {
		t.Fatalf("got %d ranges, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("range %d = %q, want %q", i, got[i], want[i])
		}
	}
	// A range extending past EOF hashes the bytes that exist.
	got, err = h.MD5Ranges(context.Background(), path, []ByteRange{{Start: 990, Length: 50}})
	if err != nil || len(got) != 1 || got[0] != md5Hex(content[990:]) {
		t.Errorf("short range = %v, %v; want digest of tail", got, err)
	}
	// Empty input does not touch the file.
	if got, err := h.MD5Ranges(context.Background(), path, nil); err != nil || len(got) != 0 {
		t.Errorf("empty ranges = %v, %v", got, err)
	}
}

func TestLocalHasherMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.bin")
	h := LocalHasher{}
	if _, err := h.MD5Full(context.Background(), path); !errors.Is(err, ErrLocalIO) {
		t.Errorf("MD5Full missing = %v, want ErrLocalIO", err)
	}
	if _, err := h.MD5Ranges(context.Background(), path, []ByteRange{{Start: 0, Length: 1}}); !errors.Is(err, ErrLocalIO) {
		t.Errorf("MD5Ranges missing = %v, want ErrLocalIO", err)
	}
}

func TestLocalHasherCanceled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.bin")
	writeTestFile(t, path, testContent(10))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (LocalHasher{}).MD5Full(ctx, path); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled MD5Full = %v, want context.Canceled", err)
	}
}

// ──── RemoteHasher with injected runner ─────────────────────────

type runnerCall struct {
	command string
	timeout time.Duration
}

type fakeRunner struct {
	mu      sync.Mutex
	calls   []runnerCall
	handler func(command string, timeout time.Duration) (stdout, stderr []byte, exitCode int, err error)
}

func (r *fakeRunner) Execute(ctx context.Context, command string, timeout time.Duration) ([]byte, []byte, int, error) {
	r.mu.Lock()
	r.calls = append(r.calls, runnerCall{command: command, timeout: timeout})
	handler := r.handler
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	if handler == nil {
		return nil, nil, 0, nil
	}
	return handler(command, timeout)
}

func (r *fakeRunner) recorded() []runnerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runnerCall(nil), r.calls...)
}

func TestRemoteHasherMD5Full(t *testing.T) {
	const sum = "0123456789abcdef0123456789abcdef"
	runner := &fakeRunner{handler: func(command string, timeout time.Duration) ([]byte, []byte, int, error) {
		if timeout != MD5FullTimeout {
			t.Errorf("timeout = %v, want %v", timeout, MD5FullTimeout)
		}
		return []byte(sum + "  /data/f.bin\n"), nil, 0, nil
	}}
	h := NewRemoteHasher(runner, "")
	got, err := h.MD5Full(context.Background(), "/data/f.bin")
	if err != nil || got != sum {
		t.Fatalf("MD5Full = %q, %v; want %q", got, err, sum)
	}
	calls := runner.recorded()
	if len(calls) != 1 || calls[0].command != "md5sum /data/f.bin" {
		t.Errorf("unexpected commands: %+v", calls)
	}
}

func TestRemoteHasherMD5FullChrootAndQuoting(t *testing.T) {
	const sum = "0123456789abcdef0123456789abcdef"
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte(sum + "  ./f.bin\n"), nil, 0, nil
	}}
	h := NewRemoteHasher(runner, "./")
	if got, err := h.MD5Full(context.Background(), "/f.bin"); err != nil || got != sum {
		t.Fatalf("MD5Full = %q, %v", got, err)
	}
	if calls := runner.recorded(); len(calls) != 1 || calls[0].command != "md5sum ./f.bin" {
		t.Errorf("unexpected command: %+v", calls)
	}

	// A path with spaces and a single quote is shell-quoted like shlex.quote.
	runner2 := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte(sum + "  x\n"), nil, 0, nil
	}}
	h2 := NewRemoteHasher(runner2, "/tmp")
	if _, err := h2.MD5Full(context.Background(), "/a b'c"); err != nil {
		t.Fatalf("MD5Full quoted: %v", err)
	}
	want := `md5sum '/tmp/a b'"'"'c'`
	if calls := runner2.recorded(); len(calls) != 1 || calls[0].command != want {
		t.Errorf("command = %+v, want %q", calls, want)
	}
}

func TestRemoteHasherMD5FullFailures(t *testing.T) {
	// Exit 0 with garbage output behaves like Python: empty digest, no error.
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte("md5sum: /x: No such file or directory\n"), []byte("noise"), 0, nil
	}}
	if got, err := NewRemoteHasher(runner, "/").MD5Full(context.Background(), "/x"); err != nil || got != "" {
		t.Errorf("garbage exit 0 = (%q, %v), want empty nil", got, err)
	}
	// Non-zero exit with no parsable digest is a typed remote command error
	// (missing md5sum, unreadable file).
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return nil, []byte("sh: md5sum: not found"), 127, nil
	}}
	_, err := NewRemoteHasher(runner, "/").MD5Full(context.Background(), "/x")
	if !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("missing md5sum error = %v, want ErrRemoteCommand", err)
	}
	if strings.Contains(err.Error(), "/x") == false && !strings.Contains(err.Error(), "md5sum") {
		t.Errorf("diagnostic should mention md5sum: %v", err)
	}
	// Runner failure propagates and keeps the context cause.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner = &fakeRunner{}
	_, err = NewRemoteHasher(runner, "/").MD5Full(ctx, "/x")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled error = %v, want context.Canceled", err)
	}
}

func TestRemoteHasherMD5Ranges(t *testing.T) {
	d1, d2 := md5Hex([]byte("a")), md5Hex([]byte("bb"))
	runner := &fakeRunner{handler: func(command string, timeout time.Duration) ([]byte, []byte, int, error) {
		return []byte("dd: some warning\n" + d1 + "  -\n" + d2 + "  -\n"), nil, 0, nil
	}}
	h := NewRemoteHasher(runner, "/")
	got, err := h.MD5Ranges(context.Background(), "/f", []ByteRange{{Start: 0, Length: 1}, {Start: 1, Length: 2}})
	if err != nil {
		t.Fatalf("MD5Ranges: %v", err)
	}
	if len(got) != 2 || got[0] != d1 || got[1] != d2 {
		t.Fatalf("digests = %v, want [%s %s]", got, d1, d2)
	}
	calls := runner.recorded()
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	cmd := calls[0].command
	if strings.Count(cmd, "dd if=/f") != 2 {
		t.Errorf("command should contain 2 dd pipelines: %q", cmd)
	}
	wantCmd := "dd if=/f bs=1M iflag=skip_bytes,count_bytes skip=0 count=1 status=none 2>/dev/null | md5sum; " +
		"dd if=/f bs=1M iflag=skip_bytes,count_bytes skip=1 count=2 status=none 2>/dev/null | md5sum"
	if cmd != wantCmd {
		t.Errorf("command = %q\nwant      %q", cmd, wantCmd)
	}
	if calls[0].timeout != MD5ChunkTimeout {
		t.Errorf("timeout = %v, want %v", calls[0].timeout, MD5ChunkTimeout)
	}
}

func TestRemoteHasherMD5RangesChrootAndPadding(t *testing.T) {
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte(md5Hex([]byte("a")) + "  -\n"), nil, 0, nil
	}}
	h := NewRemoteHasher(runner, "./")
	got, err := h.MD5Ranges(context.Background(), "/dir/f", []ByteRange{{Start: 0, Length: 1}, {Start: 1, Length: 2}})
	if err != nil {
		t.Fatalf("MD5Ranges: %v", err)
	}
	if len(got) != 2 || got[0] != md5Hex([]byte("a")) || got[1] != "" {
		t.Errorf("padded digests = %v", got)
	}
	if cmd := runner.recorded()[0].command; !strings.Contains(cmd, "dd if=./dir/f ") {
		t.Errorf("chroot not applied to ranges command: %q", cmd)
	}

	// Per-range timeout grows with the number of ranges.
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return nil, nil, 0, nil
	}}
	h = NewRemoteHasher(runner, "/")
	ranges := make([]ByteRange, 25)
	for i := range ranges {
		ranges[i] = ByteRange{Start: int64(i), Length: 1}
	}
	if _, err := h.MD5Ranges(context.Background(), "/f", ranges); err != nil {
		t.Fatalf("many ranges: %v", err)
	}
	if got := runner.recorded()[0].timeout; got != 25*MD5RangeTimeoutPerRange {
		t.Errorf("timeout = %v, want %v", got, 25*MD5RangeTimeoutPerRange)
	}
	// Empty ranges do not run a command.
	before := len(runner.recorded())
	if got, err := h.MD5Ranges(context.Background(), "/f", nil); err != nil || len(got) != 0 {
		t.Errorf("empty ranges = %v, %v", got, err)
	}
	if len(runner.recorded()) != before {
		t.Errorf("empty ranges should not execute a command")
	}
}

func TestRemoteHasherMD5RangesMissingCommand(t *testing.T) {
	runner := &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return nil, []byte("sh: md5sum: not found"), 127, nil
	}}
	_, err := NewRemoteHasher(runner, "/").MD5Ranges(context.Background(), "/f", []ByteRange{{Start: 0, Length: 1}})
	if !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("missing md5sum ranges error = %v, want ErrRemoteCommand", err)
	}
	// Non-zero exit that still printed enough digests is accepted like Python
	// (the pipeline status belongs to md5sum, which may have completed).
	runner = &fakeRunner{handler: func(string, time.Duration) ([]byte, []byte, int, error) {
		return []byte(md5Hex([]byte("a")) + "  -\n"), []byte("dd: warning"), 1, nil
	}}
	got, err := NewRemoteHasher(runner, "/").MD5Ranges(context.Background(), "/f", []ByteRange{{Start: 0, Length: 1}})
	if err != nil || len(got) != 1 || got[0] != md5Hex([]byte("a")) {
		t.Errorf("nonzero with digest = %v, %v", got, err)
	}
}

// ──── VerifyFiles with injected hashers ─────────────────────────

type fakeHasher struct {
	mu         sync.Mutex
	full       map[string]string
	fullErr    map[string]error
	ranges     map[string][]string
	rangesErr  error
	fullCalls  []string
	rangeCalls []struct {
		path   string
		ranges []ByteRange
	}
}

func (f *fakeHasher) MD5Full(ctx context.Context, path string) (string, error) {
	f.mu.Lock()
	f.fullCalls = append(f.fullCalls, path)
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := f.fullErr[path]; err != nil {
		return "", err
	}
	return f.full[path], nil
}

func (f *fakeHasher) MD5Ranges(ctx context.Context, path string, ranges []ByteRange) ([]string, error) {
	f.mu.Lock()
	f.rangeCalls = append(f.rangeCalls, struct {
		path   string
		ranges []ByteRange
	}{path: path, ranges: append([]ByteRange(nil), ranges...)})
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.rangesErr != nil {
		return nil, f.rangesErr
	}
	out := f.ranges[path]
	if out == nil {
		return make([]string, len(ranges)), nil
	}
	return out, nil
}

func TestVerifyFilesMatch(t *testing.T) {
	const contentSum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	src := &fakeHasher{full: map[string]string{"/s/f": contentSum}}
	dst := &fakeHasher{full: map[string]string{"/d/f": contentSum}}
	results := []TaskResult{{Task: FileTask{SrcPath: "/s/f", DstPath: "/d/f", Start: 0, End: 10, TotalSize: 10, ChunkIndex: 0, TotalChunks: 1}, MD5: md5Hex([]byte("0123456789"))}}
	out, err := VerifyFiles(context.Background(), results, src, dst)
	if err != nil {
		t.Fatalf("VerifyFiles: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("got %d results, want 1", len(out))
	}
	fr := out[0]
	if !fr.OK || fr.SrcMD5 != contentSum || fr.DstMD5 != contentSum || len(fr.BadTasks) != 0 {
		t.Errorf("unexpected verification result: %+v", fr)
	}
	if len(dst.rangeCalls) != 0 {
		t.Errorf("matching full md5 must not trigger range digests")
	}
}

func TestVerifyFilesMismatchDrillsDownToBadChunk(t *testing.T) {
	content := testContent(20)
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "/s/f", DstPath: "/d/f", Size: 20}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	streamGood := md5Hex(content[:10])
	streamBad := md5Hex(content[10:])
	results := []TaskResult{
		{Task: tasks[1], BytesDone: 10, MD5: streamBad},
		{Task: tasks[0], BytesDone: 10, MD5: streamGood},
	}
	src := &fakeHasher{full: map[string]string{"/s/f": md5Hex(content)}}
	dst := &fakeHasher{
		full:   map[string]string{"/d/f": md5Hex([]byte("corrupted"))},
		ranges: map[string][]string{"/d/f": {streamGood, md5Hex([]byte("wrong"))}},
	}
	out, err := VerifyFiles(context.Background(), results, src, dst)
	if err != nil {
		t.Fatalf("VerifyFiles: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("got %d results, want 1", len(out))
	}
	fr := out[0]
	if fr.OK || fr.SrcMD5 != md5Hex(content) || fr.DstMD5 != md5Hex([]byte("corrupted")) {
		t.Errorf("unexpected full result: %+v", fr)
	}
	if len(fr.BadTasks) != 1 || fr.BadTasks[0] != tasks[1] {
		t.Errorf("bad tasks = %+v, want only chunk 1 (%+v)", fr.BadTasks, tasks[1])
	}
	// Ranges must be sorted by chunk index even though results were out of order.
	if len(dst.rangeCalls) != 1 {
		t.Fatalf("got %d range calls, want 1", len(dst.rangeCalls))
	}
	wantRanges := []ByteRange{{Start: 0, Length: 10}, {Start: 10, Length: 10}}
	if got := dst.rangeCalls[0].ranges; len(got) != 2 || got[0] != wantRanges[0] || got[1] != wantRanges[1] {
		t.Errorf("ranges = %+v, want %+v", got, wantRanges)
	}
	if len(src.rangeCalls) != 0 {
		t.Errorf("source ranges should not be hashed")
	}
}

func TestVerifyFilesNoCorruptChunkAndEmptyStreams(t *testing.T) {
	tasks, err := PlanTransfer([]FileInfo{{SrcPath: "/s/f", DstPath: "/d/f", Size: 20}}, PlanOptions{
		Workers: 2, ChunkThreshold: 10, MinChunkSize: 1,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	stream := []string{md5Hex([]byte("good")), ""}
	results := []TaskResult{
		{Task: tasks[0], MD5: stream[0]},
		{Task: tasks[1], MD5: stream[1]},
	}
	dst := &fakeHasher{
		full:   map[string]string{"/d/f": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		ranges: map[string][]string{"/d/f": {stream[0], stream[0]}},
	}
	out, err := VerifyFiles(context.Background(), results, &fakeHasher{full: map[string]string{"/s/f": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}, dst)
	if err != nil {
		t.Fatalf("VerifyFiles: %v", err)
	}
	if len(out) != 1 || out[0].OK || len(out[0].BadTasks) != 0 {
		t.Errorf("expected mismatch with no blameable chunk, got %+v", out)
	}

	// An empty destination range digest marks a chunk with streamed bytes bad.
	dst.ranges["/d/f"] = []string{"", ""}
	out, err = VerifyFiles(context.Background(), results, &fakeHasher{full: map[string]string{"/s/f": "a"}}, dst)
	if err != nil {
		t.Fatalf("VerifyFiles: %v", err)
	}
	if len(out) != 1 || len(out[0].BadTasks) != 1 || out[0].BadTasks[0] != tasks[0] {
		t.Errorf("empty dst range should blame task 0: %+v", out)
	}

	// Missing / failing remote md5: empty dst digest is not OK, and chunks can
	// be re-checked without panicking.
	dst = &fakeHasher{
		full:   map[string]string{},
		ranges: map[string][]string{"/d/f": {stream[0], md5Hex([]byte("x"))}},
	}
	out, err = VerifyFiles(context.Background(), results, &fakeHasher{full: map[string]string{"/s/f": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}, dst)
	if err != nil {
		t.Fatalf("VerifyFiles: %v", err)
	}
	if out[0].OK || out[0].DstMD5 != "" || len(out[0].BadTasks) != 0 {
		t.Errorf("empty dst full digest should be not-ok with matching ranges only: %+v", out[0])
	}
}

func TestVerifyFilesHasherErrors(t *testing.T) {
	task := FileTask{SrcPath: "/s/f", DstPath: "/d/f", Start: 0, End: 10, TotalSize: 10, ChunkIndex: 0, TotalChunks: 1}
	results := []TaskResult{{Task: task, MD5: md5Hex([]byte("0123456789"))}}
	boom := errors.New("boom")

	src := &fakeHasher{fullErr: map[string]error{"/s/f": &RemoteCommandError{Op: "md5sum", ExitCode: 127, Err: boom}}}
	if _, err := VerifyFiles(context.Background(), results, src, &fakeHasher{}); !errors.Is(err, ErrVerify) || !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("src hasher error = %v, want ErrVerify + ErrRemoteCommand", err)
	}
	var verificationErr *VerificationError
	if _, err := VerifyFiles(context.Background(), results, src, &fakeHasher{}); !errors.As(err, &verificationErr) {
		t.Errorf("src hasher error %v should be *VerificationError", err)
	}
	dst := &fakeHasher{fullErr: map[string]error{"/d/f": &LocalIOError{Op: "md5 open", Path: "/d/f", Err: boom}}}
	if _, err := VerifyFiles(context.Background(), results, &fakeHasher{}, dst); !errors.Is(err, ErrVerify) || !errors.Is(err, ErrLocalIO) {
		t.Errorf("dst hasher error = %v, want ErrVerify + ErrLocalIO", err)
	}
	dst = &fakeHasher{
		full:      map[string]string{"/d/f": "b"},
		rangesErr: &RemoteCommandError{Op: "md5 ranges", ExitCode: 127},
	}
	if _, err := VerifyFiles(context.Background(), results, &fakeHasher{full: map[string]string{"/s/f": "a"}}, dst); !errors.Is(err, ErrVerify) || !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("range hasher error = %v, want ErrVerify + ErrRemoteCommand", err)
	}
	// Hasher returning the wrong number of range digests is an error.
	dst = &fakeHasher{full: map[string]string{"/d/f": "b"}, ranges: map[string][]string{"/d/f": {"x", "y"}}}
	if _, err := VerifyFiles(context.Background(), results, &fakeHasher{full: map[string]string{"/s/f": "a"}}, dst); !errors.Is(err, ErrVerify) {
		t.Errorf("digest count mismatch error = %v, want ErrVerify", err)
	}
	// Both hashers are required.
	if _, err := VerifyFiles(context.Background(), results, nil, &fakeHasher{}); !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil hasher error = %v, want ErrInvalidOption", err)
	}
	// Canceled context stops verification.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifyFiles(ctx, results, &fakeHasher{}, &fakeHasher{}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled verify error = %v, want context.Canceled", err)
	}
}

func TestGroupTasksByFile(t *testing.T) {
	part0 := FileTask{SrcPath: "/s/f", DstPath: "/d/f.part0000", ChunkIndex: 0, MergeTo: "/d/f"}
	part1 := FileTask{SrcPath: "/s/f", DstPath: "/d/f.part0001", ChunkIndex: 1, MergeTo: "/d/f"}
	other := FileTask{SrcPath: "/s/g", DstPath: "/d/g", ChunkIndex: 0}
	groups := GroupTasksByFile([]FileTask{part1, part0, other})
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(groups))
	}
	if groups[0].SrcPath != "/s/f" || groups[0].DstPath != "/d/f" || len(groups[0].Tasks) != 2 {
		t.Errorf("first group unexpected: %+v", groups[0])
	}
	if groups[0].Tasks[0].ChunkIndex != 0 || groups[0].Tasks[1].ChunkIndex != 1 {
		t.Errorf("group tasks not sorted: %+v", groups[0].Tasks)
	}
	if groups[1].SrcPath != "/s/g" || groups[1].DstPath != "/d/g" || len(groups[1].Tasks) != 1 {
		t.Errorf("second group unexpected: %+v", groups[1])
	}
}

func TestGroupPartsByMergeTarget(t *testing.T) {
	makeResult := func(src, dst string, idx int, mergeTo string, bytes int64) TaskResult {
		return TaskResult{Task: FileTask{
			SrcPath: src, DstPath: dst, ChunkIndex: idx, TotalChunks: 2,
			Start: int64(idx) * 10, End: int64(idx)*10 + 10, TotalSize: 20,
			MergeTo: mergeTo, WriteOffset: 0,
		}, BytesDone: bytes}
	}
	results := []TaskResult{
		makeResult("/s/f", "/d/f.part0001", 1, "/d/f", 10),
		makeResult("/s/plain", "/d/plain", 0, "", 10),
		makeResult("/s/f", "/d/f.part0000", 0, "/d/f", 10),
		makeResult("/s/g", "/d/g.part0001", 1, "/d/g", 5),
		makeResult("/s/g", "/d/g.part0000", 0, "/d/g", 5),
	}
	groups := GroupPartsByMergeTarget(results)
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2: %+v", len(groups), groups)
	}
	if groups[0].Target != "/d/f" || len(groups[0].Parts) != 2 || groups[0].Parts[0].Task.ChunkIndex != 0 || groups[0].Parts[1].Task.ChunkIndex != 1 {
		t.Errorf("group 0 unexpected: %+v", groups[0])
	}
	if groups[1].Target != "/d/g" || len(groups[1].Parts) != 2 || groups[1].Parts[0].Task.ChunkIndex != 0 {
		t.Errorf("group 1 unexpected: %+v", groups[1])
	}
	if len(GroupPartsByMergeTarget(nil)) != 0 {
		t.Errorf("expected no groups for empty input")
	}
	if len(GroupPartsByMergeTarget([]TaskResult{{Task: FileTask{SrcPath: "s", DstPath: "d"}}})) != 0 {
		t.Errorf("non-part results should produce no merge groups")
	}
}

// ──── SSHCommandRunner against the real in-process SSH server ────

func newTestSSHClient(t *testing.T, srv *testSSHServer) *xssh.Client {
	t.Helper()
	client, err := dialTestClient(context.Background(), srv.addr())
	if err != nil {
		t.Fatalf("dial test server: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSSHCommandRunnerStreamsAndExitCodes(t *testing.T) {
	requirePOSIXShellServer(t)
	srv := newTestSSHServer(t)
	client := newTestSSHClient(t, srv)
	runner := NewSSHCommandRunner(client)

	stdout, stderr, exitCode, err := runner.Execute(context.Background(), `printf 'out'; printf 'err' >&2; exit 7`, 5*time.Second)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if exitCode != 7 {
		t.Errorf("exit code = %d, want 7", exitCode)
	}
	if string(stdout) != "out" || string(stderr) != "err" {
		t.Errorf("stdout=%q stderr=%q, want out/err separated", stdout, stderr)
	}

	stdout, stderr, exitCode, err = runner.Execute(context.Background(), `printf 'ok'`, 5*time.Second)
	if err != nil || exitCode != 0 || string(stdout) != "ok" || len(stderr) != 0 {
		t.Errorf("success result = (%q, %q, %d, %v)", stdout, stderr, exitCode, err)
	}
	if stats := srv.stats(); stats.ExecSessions != 2 {
		t.Errorf("exec sessions = %d, want 2", stats.ExecSessions)
	}
}

func TestSSHCommandRunnerMissingCommandExitCode(t *testing.T) {
	requirePOSIXShellServer(t)
	srv := newTestSSHServer(t)
	srv.setExecPath("/nonexistent")
	client := newTestSSHClient(t, srv)
	runner := NewSSHCommandRunner(client)
	stdout, stderr, exitCode, err := runner.Execute(context.Background(), "md5sum /etc/hosts", 5*time.Second)
	if err != nil {
		t.Fatalf("missing command should be a normal non-zero result, got error: %v", err)
	}
	if exitCode == 0 {
		t.Errorf("exit code = 0 for a missing command")
	}
	if len(stdout) != 0 {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if len(stderr) == 0 {
		t.Errorf("expected shell diagnostic on stderr")
	}
	// RemoteHasher turns the missing command into a typed remote-command error.
	_, hashErr := NewRemoteHasher(runner, "/").MD5Full(context.Background(), "/etc/hosts")
	if !errors.Is(hashErr, ErrRemoteCommand) {
		t.Errorf("missing md5sum hasher error = %v, want ErrRemoteCommand", hashErr)
	}
	_, rangesErr := NewRemoteHasher(runner, "/").MD5Ranges(context.Background(), "/etc/hosts", []ByteRange{{Start: 0, Length: 4}})
	if !errors.Is(rangesErr, ErrRemoteCommand) {
		t.Errorf("missing md5sum ranges error = %v, want ErrRemoteCommand", rangesErr)
	}
}

func TestSSHCommandRunnerTimeoutAndCancel(t *testing.T) {
	requirePOSIXShellServer(t)
	srv := newTestSSHServer(t)
	client := newTestSSHClient(t, srv)
	runner := NewSSHCommandRunner(client)
	runner.abortGrace = 500 * time.Millisecond

	start := time.Now()
	_, _, _, err := runner.Execute(context.Background(), "while :; do :; done", 150*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout error = %v, want context.DeadlineExceeded", err)
	}
	if !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("timeout error = %v, want ErrRemoteCommand", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("timeout took %v, should abort promptly", elapsed)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, _, _, err = runner.Execute(ctx, "while :; do :; done", 5*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("canceled error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("cancellation took %v, should abort promptly", elapsed)
	}

	// Already-canceled context returns without opening a session.
	before := srv.stats().ExecSessions
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	_, _, _, err = runner.Execute(cctx, "printf x", 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled error = %v, want context.Canceled", err)
	}
	if got := srv.stats().ExecSessions; got != before {
		t.Errorf("pre-canceled Execute opened %d session(s)", got-before)
	}
}

func TestSSHCommandRunnerOutputLimit(t *testing.T) {
	requirePOSIXShellServer(t)
	srv := newTestSSHServer(t)
	client := newTestSSHClient(t, srv)
	runner := NewSSHCommandRunner(client)
	runner.maxStdout = 8
	stdout, _, _, err := runner.Execute(context.Background(), "printf '0123456789'", 5*time.Second)
	if !errors.Is(err, ErrRemoteCommand) {
		t.Errorf("output-limit error = %v, want ErrRemoteCommand", err)
	}
	if len(stdout) > 8 {
		t.Errorf("captured %d bytes despite limit 8", len(stdout))
	}
}

func TestRemoteHasherAgainstRealFiles(t *testing.T) {
	requirePOSIXShellServer(t)
	// Relative SFTP paths under the server's working directory with chroot "./"
	// exercise the real md5sum/dd commands and path translation end to end.
	root := t.TempDir()
	srv := newTestSSHServer(t, withSFTPWorkDir(root), withExecDir(root))
	client := newTestSSHClient(t, srv)
	content := testContent(1000)
	writeTestFile(t, filepath.Join(root, "sub", "data.bin"), content)
	runner := NewSSHCommandRunner(client)

	h := NewRemoteHasher(runner, "./")
	full, err := h.MD5Full(context.Background(), "sub/data.bin")
	if err != nil || full != md5Hex(content) {
		t.Fatalf("real md5sum full = %q, %v; want %q", full, err, md5Hex(content))
	}
	digests, err := h.MD5Ranges(context.Background(), "sub/data.bin", []ByteRange{{Start: 0, Length: 100}, {Start: 100, Length: 400}})
	if err != nil {
		t.Fatalf("real md5 ranges: %v", err)
	}
	if len(digests) != 2 || digests[0] != md5Hex(content[:100]) || digests[1] != md5Hex(content[100:500]) {
		t.Errorf("real range digests = %v", digests)
	}
	stats := srv.stats()
	if len(stats.Commands) != 2 {
		t.Fatalf("commands = %v, want 2", stats.Commands)
	}
	if stats.Commands[0] != "md5sum ./sub/data.bin" {
		t.Errorf("full command = %q, want md5sum ./sub/data.bin", stats.Commands[0])
	}
	if !strings.Contains(stats.Commands[1], "dd if=./sub/data.bin ") {
		t.Errorf("ranges command = %q, want translated ./sub/data.bin", stats.Commands[1])
	}
	if diags, err := NewRemoteHasher(runner, "./").MD5Full(context.Background(), "missing.bin"); !errors.Is(err, ErrRemoteCommand) || diags != "" {
		// md5sum of a missing file exits non-zero with no digest -> typed error.
		t.Errorf("missing file md5 = (%q, %v), want empty + ErrRemoteCommand", diags, err)
	}
}

func TestLocalFilesAndResolveLocalDst(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a.txt"), []byte("aaa"))
	writeTestFile(t, filepath.Join(dir, ".hidden"), []byte("h"))
	writeTestFile(t, filepath.Join(dir, "sub", "b.txt"), []byte("bbbbb"))
	writeTestFile(t, filepath.Join(dir, "sub", ".h2"), []byte("x"))
	writeTestFile(t, filepath.Join(dir, ".hdir", "c.txt"), []byte("c"))
	if err := os.MkdirAll(filepath.Join(dir, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Single file.
	files, err := ListLocalFiles(filepath.Join(dir, "a.txt"), false, false)
	if err != nil || len(files) != 1 || files[0].Size != 3 || files[0].SrcPath != filepath.Join(dir, "a.txt") {
		t.Errorf("single file listing = %+v, %v", files, err)
	}
	// Non-recursive directory lists only top-level files.
	files, err = ListLocalFiles(dir, false, false)
	if err != nil {
		t.Fatalf("list non-recursive: %v", err)
	}
	names := map[string]bool{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = true
	}
	if len(names) != 2 || !names["a.txt"] || !names[".hidden"] {
		t.Errorf("non-recursive names = %v, want a.txt and .hidden", names)
	}
	// Recursive lists files in subdirectories (including hidden) but does not
	// treat empty directories as files.
	files, err = ListLocalFiles(dir, true, false)
	if err != nil {
		t.Fatalf("list recursive: %v", err)
	}
	names = map[string]bool{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = true
	}
	if len(names) != 5 || !names["a.txt"] || !names[".hidden"] || !names["b.txt"] || !names[".h2"] || !names["c.txt"] {
		t.Errorf("recursive names = %v", names)
	}
	// skipHidden skips hidden files and hidden directories at every level.
	files, err = ListLocalFiles(dir, true, true)
	if err != nil {
		t.Fatalf("list recursive skip hidden: %v", err)
	}
	names = map[string]bool{}
	for _, f := range files {
		names[filepath.Base(f.SrcPath)] = true
	}
	if len(names) != 2 || !names["a.txt"] || !names["b.txt"] {
		t.Errorf("visible names = %v, want a.txt and b.txt", names)
	}
	// Missing local path.
	if _, err := ListLocalFiles(filepath.Join(dir, "nope"), false, false); !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrLocalIO) {
		t.Errorf("missing local error = %v, want ErrNotFound+ErrLocalIO", err)
	}
	// Cleaned path for a single file (pathlib-like normalization).
	cleaned, err := ListLocalFiles(filepath.Join(dir, ".", "a.txt"), false, false)
	if err != nil || len(cleaned) != 1 || cleaned[0].SrcPath != filepath.Join(dir, "a.txt") {
		t.Errorf("cleaned path listing = %+v, %v", cleaned, err)
	}

	// ResolveLocalDst: existing dir gets basename; missing path verbatim.
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ResolveLocalDst(outDir, "f.bin"); got != filepath.Join(outDir, "f.bin") {
		t.Errorf("ResolveLocalDst dir = %q", got)
	}
	if got := ResolveLocalDst(outDir+"/", "f.bin"); got != filepath.Join(outDir, "f.bin") {
		t.Errorf("ResolveLocalDst trailing slash = %q", got)
	}
	missing := filepath.Join(dir, "new.bin")
	if got := ResolveLocalDst(missing, "f.bin"); got != missing {
		t.Errorf("ResolveLocalDst missing = %q, want verbatim %q", got, missing)
	}
}

func TestRelativeRemote(t *testing.T) {
	cases := []struct{ base, path, want string }{
		{"/data", "/data/a.txt", "a.txt"},
		{"/data", "/data/sub/b.txt", "sub/b.txt"},
		{"/data/", "/data/a", "a"}, // callers pass trimmed base; not matched otherwise
		{"/", "/a/b", "b"},         // callers trim the base first ("/" -> "")
		{"", "/a/b", "a/b"},
		{"data", "data/sub/b", "sub/b"},
		{"data", "other/b", "b"},
	}
	for _, tc := range cases {
		if got := relativeRemote(tc.base, tc.path); got != tc.want {
			t.Errorf("relativeRemote(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}

func TestBoundedBuffer(t *testing.T) {
	b := newBoundedBuffer(5)
	n, err := b.Write([]byte("abc"))
	if err != nil || n != 3 {
		t.Fatalf("write = %d, %v", n, err)
	}
	n, err = b.Write([]byte("defgh"))
	if err != nil || n != 5 {
		t.Fatalf("over-limit write = %d, %v", n, err)
	}
	if string(b.Bytes()) != "abcde" || !b.Truncated() {
		t.Errorf("buffer = %q truncated=%v, want abcde/true", b.Bytes(), b.Truncated())
	}
	if !bytes.Equal(newBoundedBuffer(0).Bytes(), nil) {
		t.Errorf("empty buffer should be empty")
	}
}
