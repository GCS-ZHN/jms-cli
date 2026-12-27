package transfer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	xssh "golang.org/x/crypto/ssh"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	transportssh "github.com/GCS-ZHN/jms-cli/internal/transport/ssh"
)

// Connection is the single authenticated SSH connection to one remote
// endpoint. All SFTP clients/channels and remote exec commands of a direct
// transfer share it.
type Connection interface {
	// Client returns the authenticated x/crypto/ssh client. It is valid until
	// Close; the owner keeps keepalive and close state.
	Client() *xssh.Client
	// Close releases the connection. It must be safe to call more than once
	// and from multiple goroutines.
	Close() error
}

// Connector opens the SSH connection for a direct transfer.
//
// The production implementation is SSHConnector, which calls
// internal/transport/ssh.Dial with protocol "ssh" and connect_method
// "web_sftp" (one token and one SSH connection per endpoint per transfer).
// Tests inject an in-process connector; relay can reuse the engine with its
// own connections.
type Connector interface {
	Dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Connection, error)
}

// ConnectorFunc adapts a function to Connector.
type ConnectorFunc func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Connection, error)

// Dial implements Connector.
func (f ConnectorFunc) Dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Connection, error) {
	return f(ctx, session, asset)
}

// SSHConnector is the production connector: one KoKo connection token created
// with protocol "ssh" and connect_method "web_sftp" and one SSH connection per
// call. SFTP rides on the asset's ssh protocol; protocol="sftp" tokens are
// rejected by JumpServer.
type SSHConnector struct{}

// Dial implements Connector.
func (SSHConnector) Dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Connection, error) {
	conn, err := transportssh.Dial(ctx, session, asset, transportssh.DialOptions{
		Protocol:      "ssh",
		ConnectMethod: "web_sftp",
	})
	if err != nil {
		return nil, wrapSSHError(err)
	}
	return &sshConnection{conn: conn}, nil
}

type sshConnection struct {
	conn *transportssh.Conn
}

func (c *sshConnection) Client() *xssh.Client { return c.conn.Client }

func (c *sshConnection) Close() error { return c.conn.Close() }

// Options controls a direct (local <-> one remote) transfer via Direct.
//
// Zero values select Python's defaults: 4 workers, FULL chunking, threshold
// 256 MiB, minimum chunk 16 MiB, SEEK split policy, verification enabled,
// 3 retries, service chroot "/" (no translation), and the production
// SSHConnector. The CLI should pass Chroot "./" to match Python's CLI default,
// and sets NoVerify for --no-verify.
type Options struct {
	// Workers is the number of parallel workers; 0 selects DefaultWorkers
	// (4), negative values are rejected. The CLI validates --parallel > 0.
	Workers int
	// Policy is the chunk policy; empty selects FULL.
	Policy ChunkPolicy
	// SplitPolicy controls chunk writes; empty selects SEEK. Downloads always
	// use SEEK (local pwrite is safe), matching Python.
	SplitPolicy ChunkSplitPolicy
	// ChunkThreshold is the size strictly above which files are chunked;
	// 0 selects DefaultChunkThreshold (256 MiB). Tests inject small values.
	ChunkThreshold int64
	// MinChunkSize is the chunk floor; 0 selects MinChunkSize (16 MiB).
	MinChunkSize int64
	// NoVerify skips post-transfer MD5 verification and chunk-level retry
	// (--no-verify). SPLIT_FILES parts are still merged and cleaned up on
	// success.
	NoVerify bool
	// Recursive allows directory sources; without it a directory source is an
	// error.
	Recursive bool
	// SkipHidden skips entries whose name starts with "." (all components for
	// recursive local walks, each level for remote walks).
	SkipHidden bool
	// Chroot is the SFTP chroot in SSH-exec terms, used for md5sum and merge
	// commands. "" or "/" disables translation (service default); "./" or "."
	// maps to the exec working directory (HOME); other values prefix paths.
	Chroot string
	// MaxRetries is the number of re-transmit rounds after a failed md5
	// verification; 0 selects DefaultMaxRetries (3), negative is rejected.
	MaxRetries int
	// Progress receives transfer progress deltas; calls are serialized.
	Progress ProgressFunc
	// Status receives one-line status messages; nil logs at debug level.
	Status StatusFunc
	// Connector overrides the SSH connection factory; nil uses SSHConnector{}.
	Connector Connector
	// TransportConnector overrides Connector with a transport-level endpoint
	// factory (for example a tunnel adapter that creates SFTP clients with
	// sftp.NewClientPipe over a tunnel stream and runs commands through tunnel
	// RPC). When non-nil it takes precedence over Connector and is used for
	// both Direct and Relay; nil keeps the SSH connection path unchanged.
	TransportConnector TransportConnector

	// corrupt is a test-only fault injector; see corruptionFunc.
	corrupt corruptionFunc
}

// RunOptions configures RunTransfer, the relay-reusable orchestration layer
// with explicit opener factories, hashers and merge runner. Zero values get
// the same defaults as Options.
type RunOptions struct {
	Workers        int
	Policy         ChunkPolicy
	SplitPolicy    ChunkSplitPolicy
	ChunkThreshold int64
	MinChunkSize   int64
	MaxRetries     int
	// Direction is the human-readable direction used in status messages and
	// Summary ("upload", "download" or "relay"); empty selects "transfer".
	Direction string
	Progress  ProgressFunc
	Status    StatusFunc
	// SrcHasher and DstHasher enable verification when both are non-nil;
	// either nil (or both) skips verification, matching Python.
	SrcHasher Hasher
	DstHasher Hasher
	// MergeRunner executes the SPLIT_FILES merge command; required only when
	// SplitPolicy is SPLIT_FILES and part files exist.
	MergeRunner CommandRunner
	// MergeChroot is the chroot used for merge command path translation;
	// empty selects "/".
	MergeChroot string

	corrupt corruptionFunc
}

func (o RunOptions) withDefaults() (RunOptions, error) {
	plan, err := PlanOptions{
		Workers:        o.Workers,
		ChunkThreshold: o.ChunkThreshold,
		Policy:         o.Policy,
		SplitPolicy:    o.SplitPolicy,
		MinChunkSize:   o.MinChunkSize,
	}.withDefaults()
	if err != nil {
		return o, err
	}
	o.Workers = plan.Workers
	o.ChunkThreshold = plan.ChunkThreshold
	o.Policy = plan.Policy
	o.SplitPolicy = plan.SplitPolicy
	o.MinChunkSize = plan.MinChunkSize
	if o.MaxRetries < 0 {
		return o, optionErrorf("max retries must be >= 0, got %d", o.MaxRetries)
	}
	if o.MaxRetries == 0 {
		o.MaxRetries = DefaultMaxRetries
	}
	if o.Direction == "" {
		o.Direction = "transfer"
	}
	if o.MergeChroot == "" {
		o.MergeChroot = DefaultChroot
	}
	return o, nil
}

func (o Options) runOptions(direction string, srcHasher, dstHasher Hasher, mergeRunner CommandRunner) (RunOptions, error) {
	return RunOptions{
		Workers:        o.Workers,
		Policy:         o.Policy,
		SplitPolicy:    o.SplitPolicy,
		ChunkThreshold: o.ChunkThreshold,
		MinChunkSize:   o.MinChunkSize,
		MaxRetries:     o.MaxRetries,
		Direction:      direction,
		Progress:       o.Progress,
		Status:         o.Status,
		SrcHasher:      srcHasher,
		DstHasher:      dstHasher,
		MergeRunner:    mergeRunner,
		MergeChroot:    o.Chroot,
		corrupt:        o.corrupt,
	}.withDefaults()
}

func (o Options) validate() error {
	_, err := o.runOptions("transfer", nil, nil, nil)
	return err
}

// Direct executes a direct upload (local -> remote) or download (remote ->
// local) for a resolved session and asset. The caller is responsible for
// choosing the server alias, authenticating and resolving the asset; Direct
// itself creates exactly one connection token/SSH connection for the remote
// endpoint via Options.Connector (default SSHConnector) and closes it before
// returning.
//
// Behavior matches Python's sftp_transfer: recursive listing, hidden-file
// skipping, cp-style destination resolution, chunk planning, parallel workers,
// inline spot checks, SPLIT_FILES merge via SSH cat, MD5 verification with
// chunk-level retry, status callbacks and part cleanup on success. Downloads
// force the SEEK split policy.
func Direct(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec TransferSpec, opts Options) (Summary, error) {
	if err := ctx.Err(); err != nil {
		return Summary{}, fmt.Errorf("%w: transfer canceled before start", err)
	}
	if err := opts.validate(); err != nil {
		return Summary{}, err
	}
	if spec.RemotePath == "" {
		return Summary{}, specErrorf("remote path is empty")
	}
	if spec.IsUpload {
		return upload(ctx, session, asset, spec, opts)
	}
	return download(ctx, session, asset, spec, opts)
}

// RunDirect parses src and dst, rejects remote-to-remote relay specs (not
// implemented by Direct), and executes the resulting direct transfer.
func RunDirect(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, src, dst string, opts Options) (Summary, error) {
	parsed, err := ParseTransferSpec(src, dst)
	if err != nil {
		return Summary{}, err
	}
	if parsed.Relay != nil {
		return Summary{}, fmt.Errorf("%w: remote-to-remote relay is not implemented by the direct transfer engine", ErrUnsupported)
	}
	return Direct(ctx, session, asset, *parsed.Direct, opts)
}

// dial opens the single remote endpoint transport for a direct transfer and
// arranges for it to be closed promptly when ctx ends (unblocking in-flight
// SFTP/exec or tunnel I/O). Options.TransportConnector takes precedence over
// the SSH Connector path; a nil Connector selects the production SSHConnector.
func dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, opts Options) (RemoteTransport, func(), error) {
	var (
		transport RemoteTransport
		err       error
	)
	if opts.TransportConnector != nil {
		transport, err = opts.TransportConnector.DialTransport(ctx, session, asset)
		if err != nil {
			return nil, nil, wrapSSHError(wrapWithContext(ctx, err))
		}
		if transport == nil {
			return nil, nil, fmt.Errorf("%w: transport connector returned no transport", ErrSSH)
		}
	} else {
		connector := opts.Connector
		if connector == nil {
			connector = SSHConnector{}
		}
		conn, dialErr := connector.Dial(ctx, session, asset)
		if dialErr != nil {
			return nil, nil, wrapSSHError(wrapWithContext(ctx, dialErr))
		}
		if conn == nil {
			return nil, nil, fmt.Errorf("%w: connector returned no connection", ErrSSH)
		}
		transport = &sshTransport{conn: conn}
	}
	stopWatcher := context.AfterFunc(ctx, func() { _ = transport.Close() })
	cleanup := func() {
		stopWatcher()
		_ = transport.Close()
	}
	return transport, cleanup, nil
}

func upload(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec TransferSpec, opts Options) (Summary, error) {
	// Match Python: validate and list the local source before connecting.
	localInfo, statErr := os.Stat(filepath.Clean(spec.LocalPath))
	isDir := statErr == nil && localInfo.IsDir()
	if isDir && !opts.Recursive {
		return Summary{}, optionErrorf("'%s' is a directory. Use -R to transfer recursively.", spec.LocalPath)
	}
	files, err := ListLocalFiles(spec.LocalPath, opts.Recursive, opts.SkipHidden)
	if err != nil {
		return Summary{}, err
	}
	if isDir {
		base := filepath.Clean(spec.LocalPath)
		remoteBase := strings.TrimRight(spec.RemotePath, "/")
		mapped := make([]FileInfo, 0, len(files))
		for _, f := range files {
			rel, relErr := filepath.Rel(base, f.SrcPath)
			if relErr != nil {
				return Summary{}, wrapLocalError("relative path", f.SrcPath, relErr)
			}
			mapped = append(mapped, FileInfo{
				SrcPath: f.SrcPath,
				DstPath: remoteBase + "/" + filepath.ToSlash(rel),
				Size:    f.Size,
			})
		}
		files = mapped
	}
	if len(files) == 0 {
		// An empty directory source has nothing to transfer; no token needed.
		ro, err := opts.runOptions("upload", nil, nil, nil)
		if err != nil {
			return Summary{}, err
		}
		emitStatus(ro.Status, "No files to transfer.")
		return Summary{Direction: "upload", Files: 0, Tasks: 0, Workers: ro.Workers}, nil
	}

	transport, cleanup, err := dial(ctx, session, asset, opts)
	if err != nil {
		return Summary{}, err
	}
	defer cleanup()

	baseClient, err := transport.NewSFTPClient(ctx)
	if err != nil {
		return Summary{}, wrapWithContext(ctx, wrapSFTPError("open subsystem", "", err))
	}
	defer func() { _ = baseClient.Close() }()

	if !isDir {
		// cp semantics: an existing remote directory receives the basename.
		files[0].DstPath = ResolveRemoteDst(baseClient, spec.RemotePath, filepath.Base(files[0].SrcPath))
	}

	srcFactory := LocalFactory{}
	dstFactory := newSFTPFactoryFromTransport(transport)
	runner := transport.CommandRunner()
	var srcHasher, dstHasher Hasher
	if !opts.NoVerify {
		srcHasher = LocalHasher{}
		dstHasher = NewRemoteHasher(runner, opts.Chroot)
	}
	ro, err := opts.runOptions("upload", srcHasher, dstHasher, runner)
	if err != nil {
		return Summary{}, err
	}
	return RunTransfer(ctx, files, srcFactory, dstFactory, ro)
}

func download(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset, spec TransferSpec, opts Options) (Summary, error) {
	transport, cleanup, err := dial(ctx, session, asset, opts)
	if err != nil {
		return Summary{}, err
	}
	defer cleanup()

	baseClient, err := transport.NewSFTPClient(ctx)
	if err != nil {
		return Summary{}, wrapWithContext(ctx, wrapSFTPError("open subsystem", "", err))
	}
	defer func() { _ = baseClient.Close() }()

	info, err := baseClient.Stat(spec.RemotePath)
	if err != nil {
		return Summary{}, &NotFoundError{Path: spec.RemotePath, Remote: true, Err: err}
	}
	if info.IsDir() && !opts.Recursive {
		return Summary{}, optionErrorf("'%s' is a directory. Use -R to transfer recursively.", spec.RemotePath)
	}
	files, err := ListRemoteFiles(ctx, baseClient, spec.RemotePath, opts.Recursive, opts.SkipHidden)
	if err != nil {
		return Summary{}, wrapWithContext(ctx, err)
	}
	mapped := make([]FileInfo, 0, len(files))
	if info.IsDir() {
		base := strings.TrimRight(spec.RemotePath, "/")
		for _, f := range files {
			rel := relativeRemote(base, f.SrcPath)
			mapped = append(mapped, FileInfo{
				SrcPath: f.SrcPath,
				DstPath: filepath.Join(spec.LocalPath, filepath.FromSlash(rel)),
				Size:    f.Size,
			})
		}
	} else {
		for _, f := range files {
			mapped = append(mapped, FileInfo{
				SrcPath: f.SrcPath,
				DstPath: ResolveLocalDst(spec.LocalPath, path.Base(f.SrcPath)),
				Size:    f.Size,
			})
		}
	}
	files = mapped

	ro, err := opts.runOptions("download", nil, nil, nil)
	if err != nil {
		return Summary{}, err
	}
	// Local dst: POSIX pwrite on a local fd is always safe, so SPLIT_FILES is
	// meaningless for downloads — force SEEK, matching Python.
	ro.SplitPolicy = ChunkSplitSeek
	if len(files) == 0 {
		emitStatus(ro.Status, "No files to transfer.")
		return Summary{Direction: "download", Files: 0, Tasks: 0, Workers: ro.Workers}, nil
	}

	srcFactory := newSFTPFactoryFromTransport(transport)
	dstFactory := LocalFactory{}
	runner := transport.CommandRunner()
	if !opts.NoVerify {
		ro.SrcHasher = NewRemoteHasher(runner, opts.Chroot)
		ro.DstHasher = LocalHasher{}
	}
	ro.MergeRunner = nil
	return RunTransfer(ctx, files, srcFactory, dstFactory, ro)
}

// RunTransfer runs a transfer for files with explicit opener factories,
// hashers and merge runner. It is the relay-reusable orchestration layer used
// by Direct: plan tasks, execute them in parallel, merge SPLIT_FILES parts,
// then verify MD5 digests file-by-file and retransmit only the chunks whose
// destination bytes disagree (up to MaxRetries rounds).
//
// With verification disabled (either hasher nil), SPLIT_FILES parts are
// merged and removed on success. With verification enabled, parts are kept
// until a verification round succeeds and are then removed; on failure
// (mismatch, missing command, retries exhausted) parts remain for diagnosis,
// as in Python.
func RunTransfer(ctx context.Context, files []FileInfo, srcFactory, dstFactory OpenerFactory, opts RunOptions) (Summary, error) {
	ro, err := opts.withDefaults()
	if err != nil {
		return Summary{}, err
	}
	if len(files) == 0 {
		emitStatus(ro.Status, "No files to transfer.")
		return Summary{Direction: ro.Direction, Workers: ro.Workers}, nil
	}
	if srcFactory == nil || dstFactory == nil {
		return Summary{}, optionErrorf("source and destination opener factories are required")
	}

	tasks, err := PlanTransfer(files, PlanOptions{
		Workers:        ro.Workers,
		ChunkThreshold: ro.ChunkThreshold,
		Policy:         ro.Policy,
		SplitPolicy:    ro.SplitPolicy,
		MinChunkSize:   ro.MinChunkSize,
	})
	if err != nil {
		return Summary{}, err
	}
	var totalBytes int64
	for _, f := range files {
		totalBytes += f.Size
	}
	slog.Debug("transfer: run",
		"direction", ro.Direction, "files", len(files), "tasks", len(tasks),
		"workers", ro.Workers, "bytes", totalBytes,
		"policy", ro.Policy, "split", ro.SplitPolicy)

	verifyEnabled := ro.SrcHasher != nil && ro.DstHasher != nil
	if !verifyEnabled && ro.SplitPolicy == ChunkSplitFiles {
		slog.Debug("transfer: verification disabled; SPLIT_FILES parts will be cleaned up after merge")
	}

	executeTasks := func(current []FileTask) ([]TaskResult, error) {
		return execute(ctx, current, srcFactory, dstFactory, ro.Workers, ro.Progress, ro.corrupt)
	}
	mergeParts := func(results []TaskResult, cleanup bool) error {
		if ro.SplitPolicy != ChunkSplitFiles {
			return nil
		}
		groups := GroupPartsByMergeTarget(results)
		if len(groups) == 0 {
			return nil
		}
		if ro.MergeRunner == nil {
			return optionErrorf("split-files policy requires a remote dst with SSH exec access; merge runner not supplied")
		}
		return MergeParts(ctx, ro.MergeRunner, groups, cleanup, ro.MergeChroot)
	}
	sumBytes := func(results []TaskResult) int64 {
		var total int64
		for _, r := range results {
			total += r.BytesDone
		}
		return total
	}

	results, err := executeTasks(tasks)
	if err != nil {
		return Summary{}, err
	}
	reportSpotCheckFailures(results)
	// When verification is disabled the merge is the final step, so clean up
	// part files right away (no temporary files left on success). With
	// verification enabled parts stay until a round verifies, matching Python.
	if err := mergeParts(results, !verifyEnabled); err != nil {
		return Summary{}, err
	}
	total := sumBytes(results)

	if verifyEnabled {
		for attempt := 1; attempt <= ro.MaxRetries+1; attempt++ {
			emitStatus(ro.Status, "[verify] round %d: computing md5sum on both sides ...", attempt)
			fileResults, err := VerifyFiles(ctx, results, ro.SrcHasher, ro.DstHasher)
			if err != nil {
				return Summary{}, err
			}
			allOK := true
			for _, fr := range fileResults {
				if fr.OK {
					emitStatus(ro.Status, "[OK] md5 match: %s (%s)", fr.DstPath, fr.SrcMD5)
				} else {
					allOK = false
					emitStatus(ro.Status, "[FAIL] md5 mismatch: %s (src=%s, dst=%s, bad_chunks=%d)",
						fr.DstPath, orQuestion(fr.SrcMD5), orQuestion(fr.DstMD5), len(fr.BadTasks))
				}
			}
			if allOK {
				// Final cleanup of part files on successful verify.
				if err := mergeParts(results, true); err != nil {
					return Summary{}, err
				}
				break
			}

			var badTasks []FileTask
			for _, fr := range fileResults {
				badTasks = append(badTasks, fr.BadTasks...)
			}
			if len(badTasks) == 0 {
				return Summary{}, verifyErrorf(
					"md5 mismatch but no chunk identified as corrupt; the streamed bytes may not match the real source file. Refusing to retry blindly")
			}
			if attempt > ro.MaxRetries {
				return Summary{}, verifyErrorf(
					"md5 mismatch after %d retries; giving up. %d chunk(s) still bad",
					ro.MaxRetries, len(badTasks))
			}

			emitStatus(ro.Status, "[retry] re-transmitting %d corrupt chunk(s) ...", len(badTasks))
			newResults, err := executeTasks(badTasks)
			if err != nil {
				return Summary{}, err
			}
			reportSpotCheckFailures(newResults)
			results = replaceResults(results, newResults)
			// Re-merge after retry (idempotent overwrite).
			if err := mergeParts(results, false); err != nil {
				return Summary{}, err
			}
			total = sumBytes(results)
		}
	}

	emitStatus(ro.Status, "[OK] %s complete: %d bytes (%d file(s), %d workers).",
		capitalize(ro.Direction), total, len(files), ro.Workers)
	return Summary{
		Direction:  ro.Direction,
		Files:      len(files),
		Tasks:      len(tasks),
		Workers:    ro.Workers,
		TotalBytes: total,
	}, nil
}

func emitStatus(status StatusFunc, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if status == nil {
		slog.Debug(msg)
		return
	}
	status(msg)
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func reportSpotCheckFailures(results []TaskResult) {
	for _, r := range results {
		if r.Verified {
			continue
		}
		target := r.Task.MergeTo
		if target == "" {
			target = r.Task.DstPath
		}
		slog.Warn("transfer: inline spot check failed all attempts; relying on md5 verify pass to catch / retry",
			"chunk", r.Task.ChunkIndex, "path", target, "attempts", r.Attempts)
	}
}

// replaceResults substitutes retried task results into the original result
// list, keyed by task, preserving order (Python replaces by object identity).
func replaceResults(results, newResults []TaskResult) []TaskResult {
	byTask := make(map[FileTask]TaskResult, len(newResults))
	for _, r := range newResults {
		byTask[r.Task] = r
	}
	out := make([]TaskResult, len(results))
	copy(out, results)
	for i, r := range out {
		if nr, ok := byTask[r.Task]; ok {
			out[i] = nr
		}
	}
	return out
}
