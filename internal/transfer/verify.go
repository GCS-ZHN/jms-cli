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
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

// Command timeouts, mirroring Python's verify.py / service.py constants.
const (
	// MD5FullTimeout bounds one full-file md5sum command (30 minutes).
	MD5FullTimeout = 30 * time.Minute
	// MD5ChunkTimeout is the base timeout for per-chunk md5 commands (10
	// minutes); the effective timeout is max(MD5ChunkTimeout,
	// MD5RangeTimeoutPerRange * number of ranges).
	MD5ChunkTimeout = 10 * time.Minute
	// MD5RangeTimeoutPerRange is added per chunk range for the combined
	// dd|md5sum command (30 seconds).
	MD5RangeTimeoutPerRange = 30 * time.Second
	// MergeTimeout bounds the remote cat/stat/rm merge command (1 hour).
	MergeTimeout = time.Hour
)

const (
	maxCommandStdout = 16 << 20
	maxCommandStderr = 256 << 10
	localHashChunk   = 4 << 20
)

// Hasher computes full-file and per-range MD5 digests on one side of a
// transfer. LocalHasher and *RemoteHasher implement it; relay can pair two
// RemoteHashers.
type Hasher interface {
	// MD5Full returns the lowercase hex MD5 of the whole file. An empty digest
	// with nil error means the command produced no usable digest.
	MD5Full(ctx context.Context, path string) (string, error)
	// MD5Ranges returns one hex MD5 per input range, in order. An empty entry
	// means that range's digest could not be computed.
	MD5Ranges(ctx context.Context, path string, ranges []ByteRange) ([]string, error)
}

// CommandRunner executes a remote shell command and returns its separate
// stdout/stderr streams and exit status. A non-zero exit status is a normal
// result (nil error); connection, start, wait, timeout and output-limit
// failures are returned as errors.
type CommandRunner interface {
	Execute(ctx context.Context, command string, timeout time.Duration) (stdout, stderr []byte, exitCode int, err error)
}

// TranslateRemotePath translates an SFTP-side path to the real (SSH-exec
// side) path, mirroring Python's translate_remote_path.
//
//   - "" or "/" disables translation.
//   - "." or "./" denotes HOME (the exec channel's working directory) and
//     yields "./" + path without leading slashes.
//   - any other chroot yields chroot (trailing slashes trimmed) + "/" + path
//     without leading slashes.
func TranslateRemotePath(chroot, sftpPath string) string {
	if chroot == "" || chroot == "/" {
		return sftpPath
	}
	trimmed := strings.TrimLeft(sftpPath, "/")
	if chroot == "." || chroot == "./" {
		return "./" + trimmed
	}
	return strings.TrimRight(chroot, "/") + "/" + trimmed
}

// shellQuote quotes s for a POSIX shell exactly like Python's shlex.quote.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if isShellSafe(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func isShellSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '@', c == '%', c == '+', c == '=', c == ':', c == ',', c == '.', c == '/', c == '-':
		default:
			return false
		}
	}
	return true
}

// parseMD5Line extracts a lowercase 32-char hex digest from one md5sum output
// line (or from the first whitespace-delimited token of arbitrary text).
func parseMD5Line(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	head := strings.ToLower(fields[0])
	if len(head) != 32 {
		return ""
	}
	for i := 0; i < len(head); i++ {
		c := head[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return head
}

// LocalHasher computes MD5 digests of local files in-process.
type LocalHasher struct{}

// MD5Full implements Hasher. Missing/unreadable files return a *LocalIOError.
func (LocalHasher) MD5Full(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", wrapLocalError("md5 open", path, err)
	}
	defer func() { _ = f.Close() }()
	h := md5.New()
	buf := make([]byte, localHashChunk)
	for {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%w: hashing %s", err, path)
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", wrapLocalError("md5 read", path, readErr)
		}
		if n == 0 {
			break
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MD5Ranges implements Hasher. Ranges with Length <= 0 yield "" without
// reading (matching Python); a short file hashes the bytes that exist.
func (LocalHasher) MD5Ranges(ctx context.Context, path string, ranges []ByteRange) ([]string, error) {
	if len(ranges) == 0 {
		return []string{}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, wrapLocalError("md5 open", path, err)
	}
	defer func() { _ = f.Close() }()
	out := make([]string, 0, len(ranges))
	buf := make([]byte, localHashChunk)
	for _, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: hashing %s", err, path)
		}
		if r.Length <= 0 {
			out = append(out, "")
			continue
		}
		if _, err := f.Seek(r.Start, io.SeekStart); err != nil {
			return nil, wrapLocalError("md5 seek", path, err)
		}
		h := md5.New()
		remaining := r.Length
		for remaining > 0 {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("%w: hashing %s", err, path)
			}
			want := int64(len(buf))
			if remaining < want {
				want = remaining
			}
			n, readErr := f.Read(buf[:want])
			if n > 0 {
				h.Write(buf[:n])
				remaining -= int64(n)
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				return nil, wrapLocalError("md5 read", path, readErr)
			}
			if n == 0 {
				break
			}
		}
		out = append(out, hex.EncodeToString(h.Sum(nil)))
	}
	return out, nil
}

// RemoteHasher computes full-file and per-range MD5 digests on a remote host
// through a CommandRunner using md5sum, dd and coreutils semantics. Paths are
// translated with TranslateRemotePath for the configured chroot.
type RemoteHasher struct {
	runner CommandRunner
	chroot string
}

// NewRemoteHasher returns a hasher that runs commands through runner and
// translates SFTP paths for chroot ("" and "/" disable translation).
func NewRemoteHasher(runner CommandRunner, chroot string) *RemoteHasher {
	if chroot == "" {
		chroot = DefaultChroot
	}
	return &RemoteHasher{runner: runner, chroot: chroot}
}

// MD5Full implements Hasher. It runs `md5sum <quoted translated path>` with
// MD5FullTimeout. A command that runs but prints no usable digest with a
// non-zero exit status (for example md5sum missing on the remote) returns a
// *RemoteCommandError; a zero exit with garbage output returns "" like
// Python.
func (h *RemoteHasher) MD5Full(ctx context.Context, path string) (string, error) {
	if h.runner == nil {
		return "", &RemoteCommandError{Op: "md5sum", Err: errors.New("nil command runner")}
	}
	realPath := TranslateRemotePath(h.chroot, path)
	cmd := "md5sum " + shellQuote(realPath)
	stdout, stderr, exitCode, err := h.runner.Execute(ctx, cmd, MD5FullTimeout)
	if err != nil {
		return "", err
	}
	if digest := parseMD5Line(string(stdout)); digest != "" {
		return digest, nil
	}
	if exitCode != 0 {
		return "", &RemoteCommandError{
			Op: "md5sum", Command: cmd, ExitCode: exitCode,
			Stdout: stdout, Stderr: stderr,
			Err: errors.New("no md5 digest in output"),
		}
	}
	return "", nil
}

// MD5Ranges implements Hasher. It chains one `dd ... | md5sum` pipeline per
// range with "; " and parses one digest per non-noise output line, padding
// missing lines with empty strings like Python.
func (h *RemoteHasher) MD5Ranges(ctx context.Context, path string, ranges []ByteRange) ([]string, error) {
	if len(ranges) == 0 {
		return []string{}, nil
	}
	if h.runner == nil {
		return nil, &RemoteCommandError{Op: "md5 ranges", Err: errors.New("nil command runner")}
	}
	quoted := shellQuote(TranslateRemotePath(h.chroot, path))
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		parts = append(parts, fmt.Sprintf(
			"dd if=%s bs=1M iflag=skip_bytes,count_bytes skip=%d count=%d status=none 2>/dev/null | md5sum",
			quoted, r.Start, r.Length))
	}
	cmd := strings.Join(parts, "; ")
	timeout := MD5ChunkTimeout
	if t := MD5RangeTimeoutPerRange * time.Duration(len(ranges)); t > timeout {
		timeout = t
	}
	stdout, stderr, exitCode, err := h.runner.Execute(ctx, cmd, timeout)
	if err != nil {
		return nil, err
	}
	digests := make([]string, 0, len(ranges))
	for _, line := range strings.Split(string(stdout), "\n") {
		if d := parseMD5Line(line); d != "" {
			digests = append(digests, d)
		}
	}
	if exitCode != 0 && len(digests) == 0 {
		return nil, &RemoteCommandError{
			Op: "md5 ranges", Command: cmd, ExitCode: exitCode,
			Stdout: stdout, Stderr: stderr,
			Err: errors.New("no md5 digests in output"),
		}
	}
	for len(digests) < len(ranges) {
		digests = append(digests, "")
	}
	return digests[:len(ranges)], nil
}

// SSHCommandRunner executes remote commands as SSH exec channels on a shared
// *x/crypto/ssh Client. It is safe for concurrent use (x/crypto opens an
// independent session channel per Execute).
type SSHCommandRunner struct {
	client     *xssh.Client
	abortGrace time.Duration
	maxStdout  int
	maxStderr  int
}

// NewSSHCommandRunner returns a runner that opens exec channels on client.
func NewSSHCommandRunner(client *xssh.Client) *SSHCommandRunner {
	return &SSHCommandRunner{
		client:     client,
		abortGrace: 2 * time.Second,
		maxStdout:  maxCommandStdout,
		maxStderr:  maxCommandStderr,
	}
}

func (r *SSHCommandRunner) grace() time.Duration {
	if r.abortGrace <= 0 {
		return 2 * time.Second
	}
	return r.abortGrace
}

func (r *SSHCommandRunner) limits() (int, int) {
	maxOut, maxErr := r.maxStdout, r.maxStderr
	if maxOut <= 0 {
		maxOut = maxCommandStdout
	}
	if maxErr <= 0 {
		maxErr = maxCommandStderr
	}
	return maxOut, maxErr
}

// Execute opens a session channel, runs command through the remote shell and
// waits for completion. stdout and stderr are captured separately with
// bounded buffers. A non-zero remote exit status is returned as exitCode with
// nil error; a missing exit-status (or signal termination) yields exitCode -1
// with nil error, matching Python's tolerance of missing statuses. Cancellation
// and timeout close the session and, as a last resort, the shared client, so
// Execute never hangs past its deadline.
func (r *SSHCommandRunner) Execute(ctx context.Context, command string, timeout time.Duration) (stdout, stderr []byte, exitCode int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, &RemoteCommandError{Op: "exec", Command: command, Err: fmt.Errorf("transfer canceled before command start: %w", err)}
	}
	if r.client == nil {
		return nil, nil, 0, &RemoteCommandError{Op: "exec", Command: command, Err: errors.New("nil SSH client")}
	}
	session, err := r.client.NewSession()
	if err != nil {
		return nil, nil, 0, &RemoteCommandError{Op: "open session", Command: command, Err: err}
	}
	defer func() { _ = session.Close() }()

	maxOut, maxErr := r.limits()
	stdoutBuf := newBoundedBuffer(maxOut)
	stderrBuf := newBoundedBuffer(maxErr)
	session.Stdout = stdoutBuf
	session.Stderr = stderrBuf

	if err := session.Start(command); err != nil {
		return nil, nil, 0, &RemoteCommandError{Op: "start", Command: command, Err: err}
	}

	// Wait in its own goroutine so a hung command cannot block past the
	// deadline. The channel is buffered so the goroutine can always exit.
	type outcome struct{ waitErr error }
	waitCh := make(chan outcome, 1)
	go func() { waitCh <- outcome{waitErr: session.Wait()} }()

	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var waitErr error
	var abortErr error
	select {
	case out := <-waitCh:
		waitErr = out.waitErr
	case <-execCtx.Done():
		abortErr = execCtx.Err()
		_ = session.Close()
		grace := time.NewTimer(r.grace())
		select {
		case out := <-waitCh:
			waitErr = out.waitErr
		case <-grace.C:
			// Last resort: drop the shared transport so Wait cannot hang.
			_ = r.client.Close()
			hard := time.NewTimer(r.grace())
			select {
			case out := <-waitCh:
				waitErr = out.waitErr
			case <-hard.C:
				waitErr = errors.New("session did not stop after close")
			}
			hard.Stop()
		}
		grace.Stop()
	}

	stdout = stdoutBuf.Bytes()
	stderr = stderrBuf.Bytes()
	if stdoutBuf.Truncated() || stderrBuf.Truncated() {
		return stdout, stderr, 0, &RemoteCommandError{
			Op: "exec", Command: command,
			Stdout: stdout, Stderr: stderr,
			Err: errors.New("command output exceeded buffer limit"),
		}
	}
	if abortErr != nil {
		cause := abortErr
		if errors.Is(abortErr, context.DeadlineExceeded) && ctx.Err() == nil {
			cause = fmt.Errorf("command timed out after %s: %w", timeout, context.DeadlineExceeded)
		}
		return stdout, stderr, 0, &RemoteCommandError{
			Op: "exec", Command: command,
			Stdout: stdout, Stderr: stderr,
			Err: fmt.Errorf("command aborted: %w", cause),
		}
	}
	if waitErr != nil {
		var exitErr *xssh.ExitError
		if errors.As(waitErr, &exitErr) {
			if status := exitErr.ExitStatus(); status >= 0 {
				return stdout, stderr, status, nil
			}
			// Signal termination: report -1 so callers rely on output.
			return stdout, stderr, -1, nil
		}
		var exitMissing *xssh.ExitMissingError
		if errors.As(waitErr, &exitMissing) {
			return stdout, stderr, -1, nil
		}
		return stdout, stderr, 0, &RemoteCommandError{
			Op: "wait", Command: command,
			Stdout: stdout, Stderr: stderr, Err: waitErr,
		}
	}
	return stdout, stderr, 0, nil
}

// boundedBuffer is a concurrency-safe output buffer that caps retained bytes
// and records truncation. Write always reports success so the SSH copy
// goroutines keep draining the channel.
type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		room := b.max - b.buf.Len()
		if room > 0 {
			_, _ = b.buf.Write(p[:room])
		}
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *boundedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// VerifyFiles runs full-file md5sum on each logical destination file.
//
// If the full digests disagree (or either is empty), it drills down to
// per-chunk md5 over the destination range and compares it with the MD5 the
// worker recorded while streaming; chunks whose destination bytes differ (or
// whose destination digest is empty) are returned in BadTasks for
// retransmission. Groups keep first-seen order (see GroupTasksByFile).
//
// Hasher failures (connection loss, missing remote command, local I/O errors)
// are returned as errors wrapping ErrVerify; the original classification
// (ErrRemoteCommand/ErrLocalIO/context errors) remains discoverable with
// errors.Is.
func VerifyFiles(ctx context.Context, results []TaskResult, srcHasher, dstHasher Hasher) ([]FileVerifyResult, error) {
	if srcHasher == nil || dstHasher == nil {
		return nil, optionErrorf("verification requires both source and destination hashers")
	}
	type key struct{ src, dst string }
	type group struct {
		key     key
		tasks   []FileTask
		streams []string
	}
	order := make([]key, 0)
	byKey := make(map[key]*group)
	for _, r := range results {
		dst := r.Task.MergeTo
		if dst == "" {
			dst = r.Task.DstPath
		}
		k := key{r.Task.SrcPath, dst}
		g, ok := byKey[k]
		if !ok {
			g = &group{key: k}
			byKey[k] = g
			order = append(order, k)
		}
		g.tasks = append(g.tasks, r.Task)
		g.streams = append(g.streams, r.MD5)
	}

	out := make([]FileVerifyResult, 0, len(order))
	for _, k := range order {
		if err := ctx.Err(); err != nil {
			return nil, verificationError("verification canceled", err)
		}
		g := byKey[k]
		// Stable sort by chunk index, keeping each task's streamed MD5 paired.
		type paired struct {
			task FileTask
			md5  string
		}
		pairs := make([]paired, len(g.tasks))
		for i := range g.tasks {
			pairs[i] = paired{task: g.tasks[i], md5: g.streams[i]}
		}
		sort.SliceStable(pairs, func(i, j int) bool {
			return pairs[i].task.ChunkIndex < pairs[j].task.ChunkIndex
		})

		srcMD5, err := srcHasher.MD5Full(ctx, k.src)
		if err != nil {
			return nil, verificationError("source md5 of "+k.src, err)
		}
		dstMD5, err := dstHasher.MD5Full(ctx, k.dst)
		if err != nil {
			return nil, verificationError("destination md5 of "+k.dst, err)
		}
		slog.Debug("transfer: verify file",
			"src", k.src, "src_md5", orQuestion(srcMD5),
			"dst", k.dst, "dst_md5", orQuestion(dstMD5))
		if srcMD5 != "" && dstMD5 != "" && srcMD5 == dstMD5 {
			out = append(out, FileVerifyResult{
				SrcPath: k.src, DstPath: k.dst,
				SrcMD5: srcMD5, DstMD5: dstMD5, OK: true,
			})
			continue
		}

		// Drill down: per-chunk md5 on the destination.
		ranges := make([]ByteRange, 0, len(pairs))
		for _, p := range pairs {
			ranges = append(ranges, ByteRange{Start: p.task.Start, Length: p.task.ChunkSize()})
		}
		dstChunkMD5s, err := dstHasher.MD5Ranges(ctx, k.dst, ranges)
		if err != nil {
			return nil, verificationError("destination chunk md5 of "+k.dst, err)
		}
		if len(dstChunkMD5s) != len(pairs) {
			return nil, verifyErrorf("destination chunk md5 of %s returned %d digest(s) for %d range(s)",
				k.dst, len(dstChunkMD5s), len(pairs))
		}
		bad := make([]FileTask, 0)
		for i, p := range pairs {
			streamMD5 := p.md5
			if streamMD5 == "" {
				continue
			}
			dstChunkMD5 := dstChunkMD5s[i]
			if dstChunkMD5 == "" || dstChunkMD5 != streamMD5 {
				slog.Warn("transfer: chunk md5 mismatch",
					"chunk", p.task.ChunkIndex, "dst", k.dst,
					"stream_md5", streamMD5, "dst_md5", orQuestion(dstChunkMD5),
					"start", p.task.Start, "end", p.task.End)
				bad = append(bad, p.task)
			}
		}
		out = append(out, FileVerifyResult{
			SrcPath: k.src, DstPath: k.dst,
			SrcMD5: srcMD5, DstMD5: dstMD5,
			OK: false, BadTasks: bad,
		})
	}
	return out, nil
}
