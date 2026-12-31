package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// Manager locates, starts, inspects and stops local tunnel owners. The zero
// value is usable: BuildInfo must be set (or supplied on each Query /
// StartRequest), Executable defaults to the current executable and RuntimeDir
// defaults to the owner-only per-user runtime directory.
//
// A Manager holds no live connections; every method is independent. It is
// safe for concurrent use when its configuration fields are not mutated.
type Manager struct {
	// BuildInfo is this CLI's build identity. It is the fallback for
	// Query.BuildInfo and StartRequest.BuildInfo and is required by List.
	BuildInfo buildinfo.Info
	// Executable is the program re-executed with HiddenDaemonCommand. Empty
	// selects os.Executable().
	Executable string
	// RuntimeDir overrides the owner-only runtime directory. Empty selects
	// $XDG_RUNTIME_DIR/jms-tunnel or <temp>/jms-tunnel-<uid> on Linux/macOS and
	// %LocalAppData%\jms\tunnel on Windows.
	RuntimeDir string
	// StartupTimeout bounds waiting for a spawned daemon's readiness line.
	// Zero selects DefaultStartupTimeout.
	StartupTimeout time.Duration
	// StopTimeout bounds waiting for an owner to stop after Down.
	// Zero selects DefaultStopTimeout.
	StopTimeout time.Duration
	// ProbeTimeout bounds one status probe during scans.
	// Zero selects DefaultProbeTimeout.
	ProbeTimeout time.Duration
	// DaemonStderr receives the spawned daemon's stderr diagnostics. Nil
	// discards it. Secrets are never written to daemon stderr.
	DaemonStderr io.Writer
}

// ownerSnapshot is one live owner discovered by scanning the runtime
// directory.
type ownerSnapshot struct {
	path      string
	targetKey string
	status    Status
}

// Find locates a live, compatible owner matching q without contacting
// JumpServer or logging in. It returns:
//
//   - the unique compatible matching owner as a Client;
//   - ErrNotFound when no live owner matches;
//   - ErrAmbiguous when more than one owner matches (for example when Account
//     or Protocol is empty and owners differ only in those fields);
//   - ErrIncompatible when a matching owner exists but has a different build
//     identity or wire protocol (no takeover happens);
//   - ErrUnavailable for local socket/directory failures.
//
// Read-only status probes used by Find do not count as business operations
// and do not reset any owner's idle timer.
func (m *Manager) Find(ctx context.Context, q Query) (*Client, error) {
	buildInfo, err := m.effectiveBuild(q.BuildInfo)
	if err != nil {
		return nil, err
	}
	if err := checkQueryProtocol(q); err != nil {
		return nil, err
	}
	if err := q.validate(); err != nil {
		return nil, err
	}
	snaps, err := m.scanOwners(ctx, buildInfo)
	if err != nil {
		return nil, err
	}
	var compatible, incompatible []ownerSnapshot
	for _, s := range snaps {
		if !q.matches(s.status) {
			continue
		}
		if s.status.Daemon.Equal(buildInfo) && s.status.ProtocolVersion == ProtocolVersion {
			compatible = append(compatible, s)
		} else {
			incompatible = append(incompatible, s)
		}
	}
	if len(compatible) > 1 {
		return nil, ambiguousError(compatible)
	}
	if len(compatible) == 1 {
		return m.clientFromSnapshot(compatible[0], buildInfo), nil
	}
	if len(incompatible) > 0 {
		return nil, incompatibleError(incompatible, buildInfo)
	}
	return nil, fmt.Errorf("%w: no live tunnel owner for asset %q on server %s", ErrNotFound, q.AssetName, serverLabel(q.Server))
}

// Start reuses an existing compatible owner for the resolved target, or
// spawns one. The caller must have logged in and resolved Target in the
// foreground and supplies the authenticated session state. SessionState is
// passed to the daemon only through the inherited stdin pipe.
//
// Start never takes over an owner with a different build identity: it returns
// ErrIncompatible. If another caller races to start the same target, the
// loser reuses the winner after the per-target lock rejects the duplicate.
func (m *Manager) Start(ctx context.Context, req StartRequest) (*Client, error) {
	buildInfo, err := m.effectiveBuild(req.BuildInfo)
	if err != nil {
		return nil, err
	}
	target := req.Target.normalize()
	if target.Server.BaseURL == "" {
		target.Server.BaseURL = normalizeBaseURL(req.SessionState.BaseURL)
	}
	if err := target.validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStartup, err)
	}
	session := req.SessionState
	if normalizeBaseURL(session.BaseURL) == "" || session.BearerToken == "" || session.SessionID == "" {
		return nil, fmt.Errorf("%w: session state is incomplete", ErrStartup)
	}
	if normalizeBaseURL(session.BaseURL) != target.Server.BaseURL {
		return nil, fmt.Errorf("%w: target server URL does not match the session URL", ErrIdentityChanged)
	}
	if err := req.Helper.validate(); err != nil {
		return nil, fmt.Errorf("%w: helper: %v", ErrStartup, err)
	}
	idle := req.IdleTimeout
	if idle < 0 {
		return nil, fmt.Errorf("%w: idle timeout must not be negative", ErrStartup)
	}
	if req.DisableIdle {
		// Zero means "never expire" in this mode.
		idle = 0
	} else if idle == 0 {
		idle = DefaultIdleTimeout
	}

	// Resolve the runtime directory early so parent and child agree on paths.
	dir, err := runtimeDirPath(m.RuntimeDir, true)
	if err != nil {
		return nil, err
	}
	targetKey := target.key()
	endpointPath, _, err := socketPathFor(dir, targetKey)
	if err != nil {
		return nil, err
	}

	// Reuse an existing owner for exactly this target.
	if snaps, err := m.scanOwners(ctx, buildInfo); err == nil {
		for _, s := range snaps {
			if s.targetKey != targetKey && s.status.Target.key() != targetKey {
				continue
			}
			if s.status.Daemon.Equal(buildInfo) && s.status.ProtocolVersion == ProtocolVersion {
				return m.clientFromSnapshot(s, buildInfo), nil
			}
			return nil, incompatibleError([]ownerSnapshot{s}, buildInfo)
		}
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	config := StartupConfig{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       buildInfo,
		Target:          target,
		Session:         session,
		Helper:          req.Helper,
		IdleTimeout:     idle,
		DisableIdle:     req.DisableIdle,
		RuntimeDir:      dir,
	}
	client, err := m.spawn(ctx, config, targetKey, endpointPath)
	if err == nil {
		return client, nil
	}
	if !errors.Is(err, ErrOwnerExists) {
		return nil, err
	}
	// Another caller won the per-target lock. Wait for the winner to report
	// readiness and reuse it, but never take over an incompatible owner.
	return m.waitForExisting(ctx, targetKey, endpointPath, buildInfo)
}

// Status returns the structured status of the unique live owner matching q.
// It never logs in or creates an asset session. A matching owner with a
// different build identity is still reported, with Compatible=false and its
// daemon identity exposed; callers can display the mismatch. A wire protocol
// mismatch cannot be queried and returns ErrIncompatible.
func (m *Manager) Status(ctx context.Context, q Query) (Status, error) {
	buildInfo, err := m.effectiveBuild(q.BuildInfo)
	if err != nil {
		return Status{}, err
	}
	if err := checkQueryProtocol(q); err != nil {
		return Status{}, err
	}
	if err := q.validate(); err != nil {
		return Status{}, err
	}
	snaps, err := m.scanOwners(ctx, buildInfo)
	if err != nil {
		return Status{}, err
	}
	var matches []ownerSnapshot
	for _, s := range snaps {
		if q.matches(s.status) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		return Status{}, fmt.Errorf("%w: no live tunnel owner for asset %q on server %s", ErrNotFound, q.AssetName, serverLabel(q.Server))
	}
	if len(matches) > 1 {
		return Status{}, ambiguousError(matches)
	}
	status := matches[0].status
	status.Compatible = status.Daemon.Equal(buildInfo) && status.ProtocolVersion == ProtocolVersion
	return status, nil
}

// Down explicitly stops the unique live owner matching q. It works across
// tool builds that speak the same wire protocol so an incompatible owner can
// be stopped deliberately. It returns once the owner acknowledged the request
// and its socket stopped accepting connections, or ErrNotFound/ErrAmbiguous
// when q does not identify one owner.
func (m *Manager) Down(ctx context.Context, q Query) error {
	buildInfo := q.BuildInfo
	if buildInfo == (buildinfo.Info{}) {
		buildInfo = m.BuildInfo
	}
	if err := checkQueryProtocol(q); err != nil {
		return err
	}
	if err := q.validate(); err != nil {
		return err
	}
	snaps, err := m.scanOwners(ctx, buildInfo)
	if err != nil {
		return err
	}
	var matches []ownerSnapshot
	for _, s := range snaps {
		if q.matches(s.status) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("%w: no live tunnel owner for asset %q on server %s", ErrNotFound, q.AssetName, serverLabel(q.Server))
	}
	if len(matches) > 1 {
		return ambiguousError(matches)
	}
	snap := matches[0]
	oldPID := snap.status.PID
	var lockPath string
	if dir, ok, dirErr := m.existingRuntimeDir(); dirErr != nil {
		return fmt.Errorf("%w: locate runtime directory: %v", ErrUnavailable, dirErr)
	} else if ok {
		_, lockPath, dirErr = socketPathFor(dir, snap.targetKey)
		if dirErr != nil {
			return fmt.Errorf("%w: locate target lock: %v", ErrUnavailable, dirErr)
		}
	}
	conn, _, err := dialHello(ctx, snap.path, buildInfo, snap.targetKey, kindDown, m.probeTimeout())
	if err != nil {
		return err
	}
	f, rerr := readFrame(conn)
	_ = conn.Close()
	if rerr != nil {
		return fmt.Errorf("%w: read down acknowledgement: %v", ErrUnavailable, rerr)
	}
	switch f.typ {
	case frameDownOK:
	case frameError:
		var msg errorMsg
		if err := decodeJSONFrame(f, &msg); err != nil {
			return err
		}
		return errForCode(msg.Code, msg.Message)
	default:
		return fmt.Errorf("%w: unexpected frame type %d for down", ErrProtocol, f.typ)
	}

	stopTimeout := m.stopTimeout()
	deadline := time.Now().Add(stopTimeout)
	for {
		if stopped, replaced := m.ownerStopState(ctx, snap.path, buildInfo, oldPID); stopped {
			if replaced {
				// A different live owner already took over the target; the old
				// owner is gone and its lock is intentionally held by the
				// replacement, so there is nothing left for Down to wait for.
				return nil
			}
			released, lockErr := targetLockReleased(lockPath)
			if lockErr != nil {
				return fmt.Errorf("%w: inspect target lock: %v", ErrUnavailable, lockErr)
			}
			if released {
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: owner did not stop within %s", ErrUnavailable, stopTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// targetLockReleased reports whether the per-target lock can be acquired. Down
// waits for this after the owner's endpoint disappears: Windows may report an
// unreachable pipe before the daemon closes its lock, and a following Start
// must not observe the dying owner as a live lock holder.
func targetLockReleased(lockPath string) (bool, error) {
	if lockPath == "" {
		return true, nil
	}
	lock, err := acquireTargetLock(lockPath)
	if err != nil {
		if errors.Is(err, ErrOwnerExists) {
			return false, nil
		}
		return false, err
	}
	return true, lock.Close()
}

// List returns the status of every live, owned tunnel endpoint in the runtime
// directory, sorted by target. Statuses for owners with a different build
// identity are included with Compatible=false. Stale or foreign endpoint
// entries are skipped. Manager.BuildInfo is required for compatibility
// comparison.
func (m *Manager) List(ctx context.Context) ([]Status, error) {
	buildInfo, err := m.effectiveBuild(m.BuildInfo)
	if err != nil {
		return nil, err
	}
	snaps, err := m.scanOwners(ctx, buildInfo)
	if err != nil {
		return nil, err
	}
	statuses := make([]Status, 0, len(snaps))
	for _, s := range snaps {
		st := s.status
		st.Compatible = st.Daemon.Equal(buildInfo) && st.ProtocolVersion == ProtocolVersion
		statuses = append(statuses, st)
	}
	sort.Slice(statuses, func(i, j int) bool {
		a, b := statuses[i].Target, statuses[j].Target
		if a.Server.Name != b.Server.Name {
			return a.Server.Name < b.Server.Name
		}
		if a.AssetName != b.AssetName {
			return a.AssetName < b.AssetName
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		return a.AssetID < b.AssetID
	})
	return statuses, nil
}

// effectiveBuild resolves the build identity for an operation and requires
// it to be verifiable.
func (m *Manager) effectiveBuild(info buildinfo.Info) (buildinfo.Info, error) {
	if info == (buildinfo.Info{}) {
		info = m.BuildInfo
	}
	if err := info.Validate(); err != nil {
		return buildinfo.Info{}, fmt.Errorf("%w: build identity: %v", ErrIncompatible, err)
	}
	return info, nil
}

// checkQueryProtocol rejects a query that asks for another client protocol.
func checkQueryProtocol(q Query) error {
	if q.ProtocolVersion != 0 && q.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("%w: client protocol version %d is not supported (this build speaks %d)", ErrIncompatible, q.ProtocolVersion, ProtocolVersion)
	}
	return nil
}

func (m *Manager) probeTimeout() time.Duration {
	if m.ProbeTimeout > 0 {
		return m.ProbeTimeout
	}
	return DefaultProbeTimeout
}

func (m *Manager) startupTimeout() time.Duration {
	if m.StartupTimeout > 0 {
		return m.StartupTimeout
	}
	return DefaultStartupTimeout
}

func (m *Manager) stopTimeout() time.Duration {
	if m.StopTimeout > 0 {
		return m.StopTimeout
	}
	return DefaultStopTimeout
}

// existingRuntimeDir returns the runtime directory only if it already exists
// and passes the owner-only checks. A missing directory yields ok=false.
func (m *Manager) existingRuntimeDir() (string, bool, error) {
	dir, err := runtimeDirPath(m.RuntimeDir, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return dir, true, nil
}

// scanOwners probes every owned local endpoint in the runtime directory and
// returns the live owners in endpoint-name order. Unreachable or foreign
// endpoints and owners we cannot handshake with are skipped. The scan never
// mutates the directory.
func (m *Manager) scanOwners(ctx context.Context, buildInfo buildinfo.Info) ([]ownerSnapshot, error) {
	dir, ok, err := m.existingRuntimeDir()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	sockets, err := listLocalEndpoints(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: scan runtime directory: %v", ErrUnavailable, err)
	}
	if len(sockets) == 0 {
		return nil, nil
	}
	results := make([]*ownerSnapshot, len(sockets))
	var wg sync.WaitGroup
	for i, path := range sockets {
		wg.Add(1)
		go func(i int, path string) {
			defer wg.Done()
			conn, hello, err := dialHello(ctx, path, buildInfo, "", kindStatus, m.probeTimeout())
			if err != nil {
				return
			}
			defer conn.Close()
			status, err := readStatus(conn, hello, buildInfo, ProtocolVersion, "")
			if err != nil {
				return
			}
			if status.Target.key() != hello.TargetKey {
				return
			}
			results[i] = &ownerSnapshot{path: path, targetKey: hello.TargetKey, status: status}
		}(i, path)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snaps := make([]ownerSnapshot, 0, len(sockets))
	for _, r := range results {
		if r != nil {
			snaps = append(snaps, *r)
		}
	}
	return snaps, nil
}

// clientFromSnapshot builds a Client for a compatible owner.
func (m *Manager) clientFromSnapshot(s ownerSnapshot, buildInfo buildinfo.Info) *Client {
	return &Client{
		target:          s.status.Target,
		targetKey:       s.targetKey,
		socketPath:      s.path,
		buildInfo:       buildInfo,
		protocolVersion: ProtocolVersion,
		daemon:          s.status.Daemon,
		probeTimeout:    m.probeTimeout(),
	}
}

// ownerStopped reports whether the owner with oldPID has stopped and its
// endpoint is gone (or has been replaced by a different live owner). An
// endpoint that still exists but no longer accepts connections is mid-shutdown;
// Down keeps waiting for the daemon's cleanup so a following command sees a
// clean runtime directory.
func (m *Manager) ownerStopped(ctx context.Context, path string, buildInfo buildinfo.Info, oldPID int) bool {
	stopped, _ := m.ownerStopState(ctx, path, buildInfo, oldPID)
	return stopped
}

// ownerStopState reports whether the old owner is gone and, if so, whether a
// different live owner has already replaced it at the same endpoint.
func (m *Manager) ownerStopState(ctx context.Context, path string, buildInfo buildinfo.Info, oldPID int) (stopped, replaced bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	conn, hello, err := dialHello(probeCtx, path, buildInfo, "", kindStatus, 300*time.Millisecond)
	if err != nil {
		if !errors.Is(err, ErrUnavailable) {
			return false, false
		}
		_, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			return true, false
		}
		// On Windows the named-pipe listener disappears with the owner before
		// its descriptor file is unlinked. The down acknowledgement was already
		// received, so an unreachable endpoint is treated as stopped instead of
		// waiting for a descriptor that may be unlinked a moment later (or be
		// left stale by a crashed cleanup). Unix keeps waiting for the socket
		// unlink so a following command sees a clean runtime directory.
		return statErr == nil && unreachableEndpointIsStopped(), false
	}
	defer conn.Close()
	status, err := readStatus(conn, hello, buildInfo, ProtocolVersion, "")
	if err != nil {
		return false, false
	}
	if status.PID == oldPID {
		return false, false
	}
	return true, true
}

// waitForExisting waits for a racing winner to become ready and returns its
// Client. An incompatible winner returns ErrIncompatible; if nothing appears
// before the startup timeout the original ErrOwnerExists is returned.
func (m *Manager) waitForExisting(ctx context.Context, targetKey, endpointPath string, buildInfo buildinfo.Info) (*Client, error) {
	deadline := time.Now().Add(m.startupTimeout())
	for {
		if snaps, err := m.scanOwners(ctx, buildInfo); err == nil {
			for _, s := range snaps {
				if s.targetKey != targetKey && s.status.Target.key() != targetKey {
					continue
				}
				if s.status.Daemon.Equal(buildInfo) && s.status.ProtocolVersion == ProtocolVersion {
					return m.clientFromSnapshot(s, buildInfo), nil
				}
				// A racing owner with the same target but another build must
				// be reported immediately rather than waiting for the timeout.
				return nil, incompatibleError([]ownerSnapshot{s}, buildInfo)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: another tunnel owner holds the per-target lock but did not become ready", ErrOwnerExists)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// spawn starts a daemon process for config and waits for its readiness line.
// It returns ErrOwnerExists when the per-target lock is already held.
func (m *Manager) spawn(ctx context.Context, config StartupConfig, targetKey, endpointPath string) (*Client, error) {
	exe := m.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("%w: locate current executable: %v", ErrStartup, err)
		}
	}
	configData, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("%w: encode startup configuration", ErrStartup)
	}
	// Never retain secrets longer than needed; config still flows only through
	// the inherited stdin pipe.
	config.Session = jumpserver.SessionState{}

	configR, configW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: create startup pipe: %v", ErrStartup, err)
	}
	cleanupConfigPipes := func() {
		_ = configR.Close()
		_ = configW.Close()
	}

	cmd := exec.Command(exe, HiddenDaemonCommand)
	cmd.Stdin = configR
	cmd.Stdout = nil
	if m.DaemonStderr != nil {
		cmd.Stderr = m.DaemonStderr
	}
	// The readiness channel is platform-specific: an inherited descriptor on
	// Linux/macOS and a parent-created owner-only named pipe on Windows.
	readiness, err := newDaemonReadinessChannel(cmd)
	if err != nil {
		cleanupConfigPipes()
		return nil, fmt.Errorf("%w: create readiness channel: %v", ErrStartup, err)
	}
	defer readiness.close()
	if err := cmd.Start(); err != nil {
		cleanupConfigPipes()
		return nil, fmt.Errorf("%w: start daemon: %v", ErrStartup, err)
	}
	readiness.afterStart()
	// Parent no longer needs the child's ends.
	_ = configR.Close()

	// Hold the daemon's process object before cmd.Wait can reap it. On Windows
	// the readiness channel verifies the connecting client's token user SID
	// through this handle, which stays valid even if the daemon writes its
	// readiness line and exits immediately (for example an owner_exists loser).
	daemonProc, procErr := openDaemonProcessHandle(cmd.Process.Pid)

	// Reap the daemon for its whole lifetime. exited closes when the process
	// exits, so readiness waits and failed-child cleanup observe an early exit
	// without racing a second Wait.
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	if procErr != nil {
		m.killChild(cmd, exited)
		cleanupConfigPipes()
		return nil, fmt.Errorf("%w: prepare daemon process identity: %v", ErrStartup, procErr)
	}
	defer daemonProc.Close()

	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := configW.Write(configData)
		cerr := configW.Close()
		// Drop the secret-bearing bytes as soon as they reached the pipe.
		for i := range configData {
			configData[i] = 0
		}
		if werr == nil {
			werr = cerr
		}
		writeErrCh <- werr
	}()

	deadline := time.Now().Add(m.startupTimeout())
	readyReader, waitErr := readiness.wait(ctx, time.Until(deadline), cmd.Process.Pid, exited, daemonProc)
	var ready *Readiness
	if waitErr == nil {
		defer readyReader.Close()
		ready, waitErr = readReadiness(ctx, readyReader, time.Until(deadline), exited)
	}
	if waitErr != nil {
		// Kill first so a child that never read its stdin closes the pipe and
		// the configuration writer cannot stay blocked on a full pipe.
		m.killChild(cmd, exited)
		select {
		case <-writeErrCh:
		case <-time.After(time.Second):
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrStartup, waitErr)
	}
	writeErr := <-writeErrCh
	if writeErr != nil {
		m.killChild(cmd, exited)
		return nil, fmt.Errorf("%w: deliver startup configuration: %v", ErrStartup, writeErr)
	}
	if !ready.OK {
		m.killChild(cmd, exited)
		err := errForCode(ready.Code, ready.Error)
		if errors.Is(err, ErrOwnerExists) {
			return nil, err
		}
		return nil, err
	}
	if ready.ProtocolVersion != ProtocolVersion || ready.Target.key() != targetKey || !ready.BuildInfo.Equal(config.BuildInfo) || ready.PID <= 0 {
		m.killChild(cmd, exited)
		return nil, fmt.Errorf("%w: daemon readiness does not match the requested owner", ErrIncompatible)
	}
	// The waiter goroutine keeps reaping the daemon when it eventually exits.
	return &Client{
		target:          config.Target,
		targetKey:       targetKey,
		socketPath:      endpointPath,
		buildInfo:       config.BuildInfo,
		protocolVersion: ProtocolVersion,
		daemon:          ready.BuildInfo,
		probeTimeout:    m.probeTimeout(),
	}, nil
}

// readReadiness reads the single readiness line from r with a bounded timeout
// and ctx cancellation. exited closes when the daemon process exits. It
// returns (nil, err) on failure.
func readReadiness(ctx context.Context, r io.Reader, timeout time.Duration, exited <-chan struct{}) (*Readiness, error) {
	if timeout <= 0 {
		return nil, errors.New("timed out waiting for daemon readiness")
	}
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, 64*1024))
		ch <- result{data: data, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var res result
	select {
	case res = <-ch:
	case <-exited:
		// The daemon exited. Give the reader a short moment to drain a
		// readiness line that was written just before the exit.
		select {
		case res = <-ch:
		case <-time.After(readinessExitDrainGrace):
			return nil, errors.New("daemon exited without reporting readiness")
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("timed out after %s waiting for daemon readiness", timeout)
	}
	if res.err != nil {
		return nil, fmt.Errorf("read readiness: %w", res.err)
	}
	data := strings.TrimSpace(string(res.data))
	if data == "" {
		return nil, errors.New("daemon exited without reporting readiness")
	}
	var ready Readiness
	if err := json.Unmarshal([]byte(data), &ready); err != nil {
		return nil, errors.New("daemon readiness is not valid JSON")
	}
	return &ready, nil
}

// killChild kills and reaps a failed daemon process, bounded in time. exited
// is closed by the process wait goroutine started in spawn.
func (m *Manager) killChild(cmd *exec.Cmd, exited <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
	}
}

// ambiguousError reports multiple matching owners with their non-secret
// target identities so the caller can narrow the query.
func ambiguousError(snaps []ownerSnapshot) error {
	parts := make([]string, 0, len(snaps))
	for _, s := range snaps {
		t := s.status.Target
		parts = append(parts, fmt.Sprintf("%s account=%q protocol=%q pid=%d", t.summary(), t.Account, t.Protocol, s.status.PID))
	}
	sort.Strings(parts)
	return fmt.Errorf("%w: %s", ErrAmbiguous, strings.Join(parts, "; "))
}

// incompatibleError reports matching owners whose build or wire protocol does
// not match the client, including both build identities.
func incompatibleError(snaps []ownerSnapshot, client buildinfo.Info) error {
	parts := make([]string, 0, len(snaps))
	for _, s := range snaps {
		parts = append(parts, fmt.Sprintf("%s daemon protocol=%d daemon build=%s pid=%d",
			s.status.Target.summary(), s.status.ProtocolVersion, s.status.Daemon, s.status.PID))
	}
	sort.Strings(parts)
	return fmt.Errorf("%w: existing owner (%s), client protocol=%d client build=%s", ErrIncompatible, strings.Join(parts, "; "), ProtocolVersion, client)
}

// serverLabel renders a non-secret server identity for diagnostics.
func serverLabel(s ServerIdentity) string {
	switch {
	case s.Name != "":
		return s.Name
	case s.ID != "":
		return s.ID
	default:
		return normalizeBaseURL(s.BaseURL)
	}
}
