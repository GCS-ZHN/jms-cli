package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

const (
	// revalidateTimeout bounds one asset revalidation request through the
	// restored session.
	revalidateTimeout = 30 * time.Second
	// linkSetupTimeout bounds one SSH/helper link setup attempt.
	linkSetupTimeout = 40 * time.Second
	// pumpDrainGrace bounds how long a finished operation waits for its
	// output streams to reach EOF before being force-closed.
	pumpDrainGrace = 3 * time.Second
	// shutdownWriteGrace bounds the best-effort shutdown error frame before
	// an operation connection is closed.
	shutdownWriteGrace = 300 * time.Millisecond
	// cancelWaitGrace bounds how long a cancelled operation may take to
	// report its terminal result before the daemon force-closes it.
	cancelWaitGrace = 15 * time.Second
)

// daemon is one running tunnel owner. Exactly one daemon exists per target
// key because it holds the per-target lock for its lifetime.
type daemon struct {
	cfg       StartupConfig
	target    Target
	targetKey string
	buildInfo buildinfo.Info
	session   jumpserver.Session
	// sessionSlot is the same swappable session handed to the opener. It is
	// set by runDaemon; revalidate and link setup read the current session
	// through it after a CLI-driven renew.
	sessionSlot *sessionSlot
	opener      Opener
	forwards    *forwardManager

	endpointPath string
	lockPath     string
	lock         *targetLock
	listener     net.Listener
	endpointID   endpointIdentity
	pid          int

	// ctx is cancelled when shutdown begins so in-flight asset revalidation
	// and link setup abort promptly.
	ctx    context.Context
	cancel context.CancelFunc

	startedAt    time.Time
	startMono    time.Time
	idleTimeout  time.Duration
	idleDisabled bool

	mu sync.Mutex
	// authFailure is a non-blocking diagnostic bit: it records that the most
	// recent session-backed authentication attempt failed. It never rejects
	// operations on its own and is cleared by a successful revalidation,
	// link setup or session renew.
	authFailure      bool
	shuttingDown     bool
	activeOps        int
	pendingOpens     int
	activeByKind     map[OpKind]int
	operationCounts  map[OpKind]uint64
	usageSeen        map[string]time.Time
	lastActivity     time.Time
	forwardListeners int
	forwardCount     uint64
	peakOps          int
	peakByKind       map[OpKind]int
	verifiedLink     LinkInfo
	shutdownReq      bool

	// setupMu guards setupAttempt, the single in-flight link setup/rebuild
	// shared by concurrent operations while the link is down.
	setupMu      sync.Mutex
	setupAttempt *linkAttempt
	// renewMu serializes CLI-driven session hot-swaps so validation and swap
	// of one replacement cannot interleave with another.
	renewMu sync.Mutex

	activityCh      chan struct{}
	shutdownCh      chan struct{}
	shutdownReqOnce sync.Once
	shutdownOnce    sync.Once
	shutdownReason  string

	connsMu sync.Mutex
	conns   map[*serverConn]struct{}

	handlersWG sync.WaitGroup
	acceptWG   sync.WaitGroup

	telemetry     *daemonTelemetry
	telemetryWG   sync.WaitGroup
	probeWG       sync.WaitGroup
	probeInFlight atomic.Bool
}

// serverConn is one accepted local client connection.
type serverConn struct {
	d    *daemon
	conn net.Conn

	writeMu   sync.Mutex
	terminal  atomic.Bool
	closeOnce sync.Once
}

// writeFrame writes one frame to the client connection.
func (sc *serverConn) writeFrame(typ frameType, payload []byte) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	return writeFrame(sc.conn, typ, payload)
}

// writeJSON marshals and writes one JSON frame.
func (sc *serverConn) writeJSON(typ frameType, v any) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	return writeJSONFrame(sc.conn, typ, v)
}

// writeError sends the terminal error frame unless a terminal frame was
// already sent. Errors passed here must be secret-free.
func (sc *serverConn) writeError(err error) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	if sc.terminal.Load() {
		return nil
	}
	sc.terminal.Store(true)
	return writeErrorFrame(sc.conn, err)
}

// writeExit sends the terminal exit frame unless one was already sent.
func (sc *serverConn) writeExit(status ExitStatus) error {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	if sc.terminal.Load() {
		return nil
	}
	sc.terminal.Store(true)
	return writeJSONFrame(sc.conn, frameExit, exitMsg{Status: status})
}

// shutdown aborts this connection after a best-effort terminal error frame.
func (sc *serverConn) shutdown() {
	// A pump may hold writeMu while blocked writing to a slow client; giving
	// the connection a short write deadline unblocks it so this can proceed.
	_ = sc.conn.SetWriteDeadline(time.Now().Add(shutdownWriteGrace))
	if !sc.terminal.Load() {
		_ = sc.writeError(fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable))
	}
	sc.close()
}

// close closes the underlying connection once.
func (sc *serverConn) close() {
	sc.closeOnce.Do(func() { _ = sc.conn.Close() })
}

// stdinRelayQueue buffers credit-limited client stdin for one operation in the
// daemon. It is byte-bounded rather than frame-bounded: clients may send many
// small frames (interactive keystrokes, SFTP control bytes, partial rsync
// writes), so a slot-counted channel could fill while most of the 256KiB byte
// window is still unused and block the local control-frame reader. The byte
// limit matches stdinWindowBytes, and the half-close marker consumes no space.
// The backing buffer is a ring that grows lazily and is retained across chunks
// so a large stream does not allocate once per frame.
type stdinRelayQueue struct {
	mu     sync.Mutex
	buf    []byte
	head   int
	size   int
	eof    bool
	limit  int
	signal chan struct{}
}

// newStdinRelayQueue returns an empty byte-bounded stdin relay queue.
func newStdinRelayQueue(limit int) *stdinRelayQueue {
	return &stdinRelayQueue{limit: limit, signal: make(chan struct{}, 1)}
}

// growLocked grows the ring to at least need bytes, copying buffered data in
// logical order. The caller holds q.mu.
func (q *stdinRelayQueue) growLocked(need int) {
	if len(q.buf) >= need {
		return
	}
	newCap := len(q.buf)
	if newCap == 0 {
		newCap = streamChunkSize
		if newCap > q.limit {
			newCap = q.limit
		}
	}
	for newCap < need {
		newCap *= 2
		if newCap > q.limit {
			newCap = q.limit
		}
	}
	if newCap < need {
		newCap = need
	}
	nb := make([]byte, newCap)
	for i := 0; i < q.size; i++ {
		nb[i] = q.buf[(q.head+i)%len(q.buf)]
	}
	q.buf = nb
	q.head = 0
}

// push appends a copy of data to the ring unless doing so would exceed the
// byte limit. It never blocks the local frame reader.
func (q *stdinRelayQueue) push(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	q.mu.Lock()
	if q.size+len(data) > q.limit {
		q.mu.Unlock()
		return false
	}
	q.growLocked(q.size + len(data))
	tail := (q.head + q.size) % len(q.buf)
	copied := copy(q.buf[tail:], data)
	if copied < len(data) {
		copy(q.buf, data[copied:])
	}
	q.size += len(data)
	q.mu.Unlock()
	q.notify()
	return true
}

// pushEOF records the half-close marker. It is idempotent.
func (q *stdinRelayQueue) pushEOF() {
	q.mu.Lock()
	q.eof = true
	q.mu.Unlock()
	q.notify()
}

// take copies up to len(dst) buffered bytes into dst. With no buffered bytes
// it reports eof for a queued half-close, otherwise ok=false.
func (q *stdinRelayQueue) take(dst []byte) (n int, eof, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size > 0 {
		n = len(dst)
		if n > q.size {
			n = q.size
		}
		first := len(q.buf) - q.head
		if first > n {
			first = n
		}
		copied := copy(dst[:n], q.buf[q.head:q.head+first])
		if copied < n {
			copy(dst[copied:n], q.buf[:n-copied])
		}
		q.head += n
		if q.head >= len(q.buf) {
			q.head -= len(q.buf)
		}
		q.size -= n
		if q.size == 0 {
			q.head = 0
		}
		return n, false, true
	}
	if q.eof {
		return 0, true, true
	}
	return 0, false, false
}

// halfClosed reports whether a half-close marker was queued.
func (q *stdinRelayQueue) halfClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.eof
}

// notify wakes a waiting stdin writer.
func (q *stdinRelayQueue) notify() {
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

// buildStatus assembles the structured owner status. compatible reflects the
// querying client's build identity. It performs no JumpServer call, does not
// count as a business operation and does not reset the idle timer.
func (d *daemon) buildStatus(compatible bool) Status {
	live := d.opener.LinkInfo()
	now := time.Now()

	d.mu.Lock()
	defer d.mu.Unlock()

	st := Status{
		ProtocolVersion:  ProtocolVersion,
		Daemon:           d.buildInfo,
		Compatible:       compatible,
		Target:           d.target,
		PID:              d.pid,
		StartedAt:        d.startedAt,
		Uptime:           now.Sub(d.startMono),
		Auth:             AuthValid,
		ActiveOps:        d.activeOps,
		IdleTimeout:      d.idleTimeout,
		IdleDisabled:     d.idleDisabled,
		ForwardListeners: d.forwardListeners,
		ForwardCount:     d.forwardCount,
	}
	if d.authFailure {
		st.Auth = AuthExpired
	}

	last := d.verifiedLink
	if live.Up {
		st.Link = LinkUp
		last = live
	} else {
		st.Link = LinkDown
	}
	st.Helper = HelperStatus{
		BuildInfo:    last.Helper,
		Protocol:     last.Protocol,
		Capabilities: sortedCapabilities(last.Capabilities),
	}
	if live.Up {
		st.Helper.ServePID = live.ServePID
		st.Helper.ServePort = live.ServePort
	}
	st.Capabilities = sortedCapabilities(last.Capabilities)

	switch {
	case d.shuttingDown:
		st.State = StateShuttingDown
	case !live.Up:
		st.State = StateDegraded
	default:
		st.State = StateReady
	}

	if d.activeOps > 0 {
		st.ActiveByKind = make(map[string]int, len(d.activeByKind))
		for kind, n := range d.activeByKind {
			st.ActiveByKind[string(kind)] = n
		}
		st.IdleFor = 0
	} else {
		idle := now.Sub(d.lastActivity)
		if idle < 0 {
			idle = 0
		}
		st.IdleFor = idle
	}
	if len(d.operationCounts) > 0 {
		st.OperationsByKind = make(map[string]uint64, len(d.operationCounts))
		for kind, count := range d.operationCounts {
			st.OperationsByKind[string(kind)] = count
		}
	}
	if d.telemetry != nil {
		load := LoadStats{PeakActive: d.peakOps}
		if len(d.peakByKind) > 0 {
			load.PeakByKind = make(map[string]int, len(d.peakByKind))
			for kind, peak := range d.peakByKind {
				load.PeakByKind[string(kind)] = peak
			}
		}
		st.Telemetry = &Telemetry{
			Load:    load,
			Latency: d.telemetry.latency(),
			Traffic: d.telemetry.traffic.snapshot(now),
			Probe:   d.telemetry.probeStats(),
		}
	}
	return st
}

// markAuthFailure records that the most recent session-backed authentication
// attempt failed. It is diagnostic only: operations keep trying, and a later
// successful renewal, revalidation or CLI hot-swap clears it.
func (d *daemon) markAuthFailure() {
	d.mu.Lock()
	d.authFailure = true
	d.mu.Unlock()
}

// clearAuthFailure clears the authentication diagnostic after a successful
// session-backed operation.
func (d *daemon) clearAuthFailure() {
	d.mu.Lock()
	d.authFailure = false
	d.mu.Unlock()
}

// forwardRequestSucceeded records one completed add request. Listener
// definitions suppress idle expiry regardless of the authentication
// diagnostic; they do not count as business operations or reset the idle
// clock on their own.
func (d *daemon) forwardRequestSucceeded(added int) {
	d.mu.Lock()
	d.forwardListeners += added
	d.forwardCount++
	d.mu.Unlock()
	d.signalActivity()
}

// forwardMappingsRemoved releases listener holds. Removing the last mapping
// gives the owner a fresh idle window so it need not expire immediately.
func (d *daemon) forwardMappingsRemoved(removed int) {
	d.mu.Lock()
	if removed > d.forwardListeners {
		d.forwardListeners = 0
	} else {
		d.forwardListeners -= removed
	}
	d.lastActivity = time.Now()
	d.mu.Unlock()
	d.signalActivity()
}

// authFailureNow reports whether the last session-backed authentication
// attempt failed. It is a diagnostic and never blocks operations.
func (d *daemon) authFailureNow() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.authFailure
}

// isShuttingDown reports whether shutdown has been requested.
func (d *daemon) isShuttingDown() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.shuttingDown
}

// opStarted records a started business operation and wakes the idle loop.
func (d *daemon) opStarted(kind OpKind) {
	d.mu.Lock()
	d.activeOps++
	if d.activeOps > d.peakOps {
		d.peakOps = d.activeOps
	}
	if d.activeByKind == nil {
		d.activeByKind = make(map[OpKind]int)
	}
	d.activeByKind[kind]++
	if d.peakByKind == nil {
		d.peakByKind = make(map[OpKind]int)
	}
	if d.activeByKind[kind] > d.peakByKind[kind] {
		d.peakByKind[kind] = d.activeByKind[kind]
	}
	d.mu.Unlock()
	d.signalActivity()
}

// maxTrackedUsageIDs bounds the deduplication set for multi-channel
// user-visible operations. One CLI transfer normally uses far fewer channels;
// oldest entries are evicted only after this many distinct operations.
const maxTrackedUsageIDs = 4096

// recordUsage increments the owner's cumulative usage counter for one
// user-visible operation. Multiple channels carrying the same non-empty
// UsageID (for example the base client and worker SFTP sessions of one sftp
// transfer) count once. Internal operations with CountUsage false never
// affect these counters.
func (d *daemon) recordUsage(kind OpKind, count bool, usageID string) {
	if !count {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if usageID != "" {
		if _, seen := d.usageSeen[usageID]; seen {
			return
		}
		if d.usageSeen == nil {
			d.usageSeen = make(map[string]time.Time)
		}
		if len(d.usageSeen) >= maxTrackedUsageIDs {
			var oldestID string
			var oldest time.Time
			for id, when := range d.usageSeen {
				if oldestID == "" || when.Before(oldest) {
					oldestID, oldest = id, when
				}
			}
			delete(d.usageSeen, oldestID)
		}
		d.usageSeen[usageID] = time.Now()
	}
	if d.operationCounts == nil {
		d.operationCounts = make(map[OpKind]uint64)
	}
	d.operationCounts[kind]++
}

// opFinished records a finished business operation, restarts the idle clock
// and wakes the idle loop.
func (d *daemon) opFinished(kind OpKind) {
	d.mu.Lock()
	if d.activeOps > 0 {
		d.activeOps--
	}
	if d.activeByKind != nil {
		if d.activeByKind[kind] > 0 {
			d.activeByKind[kind]--
		}
		if d.activeByKind[kind] == 0 {
			delete(d.activeByKind, kind)
		}
	}
	d.lastActivity = time.Now()
	d.mu.Unlock()
	d.signalActivity()
}

// openPendingStarted marks an accepted operation request as in setup
// (link reuse or rebuild, process start). It keeps idle shutdown from racing
// the request before opStarted, without counting as a business operation or
// resetting the idle clock.
func (d *daemon) openPendingStarted() {
	d.mu.Lock()
	d.pendingOpens++
	d.mu.Unlock()
	d.signalActivity()
}

// openPendingFinished ends setup. Failed setup does not reset lastActivity;
// a started operation transitions to activeOps immediately afterwards.
func (d *daemon) openPendingFinished() {
	d.mu.Lock()
	if d.pendingOpens > 0 {
		d.pendingOpens--
	}
	d.mu.Unlock()
	d.signalActivity()
}

// signalActivity wakes the idle loop without blocking.
func (d *daemon) signalActivity() {
	select {
	case d.activityCh <- struct{}{}:
	default:
	}
}

// requestShutdown marks the daemon as shutting down and signals the main
// loop once. The first reason wins.
func (d *daemon) requestShutdown(reason string) {
	d.shutdownReqOnce.Do(func() {
		d.mu.Lock()
		d.shuttingDown = true
		d.shutdownReason = reason
		d.mu.Unlock()
		close(d.shutdownCh)
	})
}

// idleLoop triggers shutdown after the idle timeout elapses with no active
// operations. Active operations keep the owner alive; status queries and
// failed open attempts do not reset the idle clock.
func (d *daemon) idleLoop() {
	for {
		d.mu.Lock()
		active := d.activeOps + d.pendingOpens
		held := d.forwardListeners > 0
		shutting := d.shuttingDown
		disabled := d.idleDisabled
		last := d.lastActivity
		d.mu.Unlock()
		if shutting || disabled {
			return
		}
		if active > 0 || held {
			select {
			case <-d.activityCh:
			case <-d.shutdownCh:
				return
			}
			continue
		}
		remaining := d.idleTimeout - time.Since(last)
		if remaining <= 0 {
			d.requestShutdown("idle")
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-timer.C:
			// Re-check at the top of the loop; activity may have arrived.
		case <-d.activityCh:
			timer.Stop()
		case <-d.shutdownCh:
			timer.Stop()
			return
		}
	}
}

// isAuthError reports whether err is a JumpServer authentication rejection
// that the restored session may be able to renew. It covers 401 responses,
// explicit 403 authentication rejections and sessions that cannot renew
// themselves.
func isAuthError(err error) bool {
	return jumpserver.IsAuthenticationRejection(err)
}

// revalidateAssetWithSession resolves the bound asset through session and
// checks that its identity still matches target. It only issues authenticated
// GET requests; the session may renew a rejected Bearer once using its own
// in-memory credentials. Errors are secret-free and classified.
func revalidateAssetWithSession(ctx context.Context, session jumpserver.Session, target Target) (jumpserver.Asset, error) {
	// Revalidation must not simply echo the bound overrides: ResolveAsset
	// copies non-empty account/protocol overrides into its result, which
	// cannot prove that the current permissions still grant them. The
	// concrete session's RevalidateAsset checks the current asset detail
	// against the bound choices using GET requests only.
	checker, ok := session.(interface {
		RevalidateAsset(context.Context, string, string, string) (jumpserver.Asset, error)
	})
	if !ok {
		return jumpserver.Asset{}, fmt.Errorf("%w: restored session cannot revalidate account and protocol permissions", ErrUnavailable)
	}
	asset, err := checker.RevalidateAsset(ctx, target.AssetName, target.Account, target.Protocol)
	if err != nil {
		switch {
		case errors.Is(err, jumpserver.ErrAssetPermission):
			return jumpserver.Asset{}, fmt.Errorf("%w: %w", ErrIdentityChanged, err)
		case isAuthError(err):
			return jumpserver.Asset{}, fmt.Errorf("%w: %w", ErrAuthExpired, err)
		case errors.Is(err, jumpserver.ErrAssetNotFound):
			return jumpserver.Asset{}, fmt.Errorf("%w: %w", ErrAssetNotFound, err)
		default:
			return jumpserver.Asset{}, fmt.Errorf("%w: revalidate asset: %w", ErrUnavailable, err)
		}
	}
	if err := matchAssetIdentity(session, target, asset); err != nil {
		return jumpserver.Asset{}, err
	}
	return asset, nil
}

// matchAssetIdentity compares a freshly resolved asset and the session's
// server URL with the identity bound at startup.
func matchAssetIdentity(session jumpserver.Session, target Target, asset jumpserver.Asset) error {
	if normalizeBaseURL(session.BaseURL()) != normalizeBaseURL(target.Server.BaseURL) {
		return fmt.Errorf("%w: server URL changed", ErrIdentityChanged)
	}
	if asset.ID != target.AssetID {
		return fmt.Errorf("%w: asset id changed from %q to %q", ErrIdentityChanged, target.AssetID, asset.ID)
	}
	if asset.Account != target.Account {
		return fmt.Errorf("%w: asset account changed from %q to %q", ErrIdentityChanged, target.Account, asset.Account)
	}
	if asset.Protocol != target.Protocol {
		return fmt.Errorf("%w: asset protocol changed from %q to %q", ErrIdentityChanged, target.Protocol, asset.Protocol)
	}
	return nil
}

// revalidate resolves the bound asset through the restored session and
// checks that its identity still matches. The session may renew its Bearer
// from in-memory credentials first; an authentication rejection that remains
// after that bounded renewal is recorded as a non-blocking diagnostic and
// reported as ErrAuthExpired. A successful session-authenticated
// revalidation clears the diagnostic.
func (d *daemon) revalidate(ctx context.Context) (jumpserver.Asset, error) {
	asset, err := revalidateAssetWithSession(ctx, d.session, d.target)
	if err != nil {
		switch {
		case errors.Is(err, ErrAuthExpired):
			d.markAuthFailure()
		case errors.Is(err, ErrIdentityChanged), errors.Is(err, ErrAssetNotFound):
			// The authenticated API calls succeeded; only the bound identity
			// or permission set changed.
			d.clearAuthFailure()
		}
		return jumpserver.Asset{}, err
	}
	d.clearAuthFailure()
	return asset, nil
}

// matchAsset compares a freshly resolved asset and the restored session's
// server URL with the identity bound at startup.
func (d *daemon) matchAsset(asset jumpserver.Asset) error {
	return matchAssetIdentity(d.session, d.target, asset)
}

// verifyLink checks helper identity, RPC protocol and required capabilities
// against the configured expectations. It returns a secret-free error.
func (d *daemon) verifyLink(info LinkInfo) error {
	if !info.Up {
		return fmt.Errorf("%w: asset link is not up", ErrHelper)
	}
	if !info.Helper.Equal(d.cfg.Helper.BuildInfo) {
		return fmt.Errorf("%w: helper build %s does not match configured build %s", ErrHelper, info.Helper, d.cfg.Helper.BuildInfo)
	}
	if info.Protocol != d.cfg.Helper.Protocol {
		return fmt.Errorf("%w: helper RPC protocol %d does not match configured protocol %d", ErrHelper, info.Protocol, d.cfg.Helper.Protocol)
	}
	for _, required := range d.cfg.Helper.RequiredCapabilities {
		if !supports(info.Capabilities, required) {
			return fmt.Errorf("%w: helper does not advertise required capability %q", ErrHelper, required)
		}
	}
	if info.ServePID <= 0 || info.ServePort <= 0 || info.ServePort > 65535 {
		return fmt.Errorf("%w: helper reported an invalid loopback endpoint", ErrHelper)
	}
	return nil
}

// classifyLinkError maps an Ensure failure to a classified error and records
// an authentication diagnostic when the session was rejected. The diagnostic
// does not latch: later operations retry authentication.
func (d *daemon) classifyLinkError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrAuthExpired) {
		d.markAuthFailure()
		return err
	}
	if isAuthError(err) {
		d.markAuthFailure()
		return fmt.Errorf("%w: %w", ErrAuthExpired, err)
	}
	if errors.Is(err, ErrHelper) || errors.Is(err, ErrIncompatible) || errors.Is(err, ErrUnsupported) ||
		errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrHelper, err)
}

// linkAttempt is one in-flight link establishment/rebuild shared by every
// concurrent operation that needs the link while it is down. Both its result
// and its error are observed by all callers that joined the attempt.
type linkAttempt struct {
	done chan struct{}
	info LinkInfo
	err  error
}

// ensureLink returns the live asset link, establishing or rebuilding it when
// unavailable. A healthy link is returned without contacting JumpServer: once
// the SSH/helper path exists, operations and accepted forward connections are
// pure data-plane traffic. Only establishing or rebuilding the link validates
// the bound asset before creating a fresh one-use connection token. Concurrent
// callers share the same in-flight attempt and its result (including a failed
// validation), so a burst of data connections cannot replay one failed rebuild
// serially. Failures never start an operation and are not retried here beyond
// the transport's own fresh-token retry. An operation that has started is never
// retried.
func (d *daemon) ensureLink(ctx context.Context) (LinkInfo, error) {
	d.setupMu.Lock()
	if d.isShuttingDown() {
		d.setupMu.Unlock()
		return LinkInfo{}, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}
	if attempt := d.setupAttempt; attempt != nil {
		d.setupMu.Unlock()
		select {
		case <-attempt.done:
			return attempt.info, attempt.err
		case <-ctx.Done():
			if d.isShuttingDown() {
				return LinkInfo{}, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
			}
			return LinkInfo{}, fmt.Errorf("%w: %w", ErrCancelled, ctx.Err())
		}
	}
	// Fast path: the link was already verified when it was established. Do not
	// issue asset API requests or tokens for operations reusing it.
	if info := d.opener.LinkInfo(); info.Up {
		d.setupMu.Unlock()
		return d.recordVerifiedLink(info)
	}
	attempt := &linkAttempt{done: make(chan struct{})}
	d.setupAttempt = attempt
	d.setupMu.Unlock()

	info, err := d.establishLink(ctx)

	d.setupMu.Lock()
	attempt.info, attempt.err = info, err
	if d.setupAttempt == attempt {
		d.setupAttempt = nil
	}
	close(attempt.done)
	d.setupMu.Unlock()
	return info, err
}

// establishLink performs one asset validation followed by SSH/helper link
// setup. It is called by the leader of a single linkAttempt; other callers wait
// for its result instead of duplicating API calls.
func (d *daemon) establishLink(ctx context.Context) (LinkInfo, error) {
	started := time.Now()
	// Establishing or rebuilding the link is the only data-path setup that
	// requires authentication and a fresh permission/identity check.
	revalCtx, cancelReval := context.WithTimeout(ctx, revalidateTimeout)
	asset, err := d.revalidate(revalCtx)
	cancelReval()
	if err != nil {
		return LinkInfo{}, err
	}
	if d.isShuttingDown() {
		return LinkInfo{}, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}
	setupCtx, cancel := context.WithTimeout(ctx, linkSetupTimeout)
	defer cancel()
	info, err := d.opener.Ensure(setupCtx, asset)
	if err != nil {
		return LinkInfo{}, d.classifyLinkError(err)
	}
	// Establishing or verifying the link used the current session (including
	// creating a fresh one-use token), so any previous authentication failure
	// diagnostic is stale.
	d.clearAuthFailure()
	verified, err := d.recordVerifiedLink(info)
	if err == nil && d.telemetry != nil {
		now := time.Now()
		d.telemetry.recordLinkSetup(now, now.Sub(started))
	}
	return verified, err
}

// recordVerifiedLink validates helper metadata and records the last verified
// link without performing any network I/O.
func (d *daemon) recordVerifiedLink(info LinkInfo) (LinkInfo, error) {
	if err := d.verifyLink(info); err != nil {
		return LinkInfo{}, err
	}
	verified := LinkInfo{
		Up:           true,
		Helper:       info.Helper,
		Protocol:     info.Protocol,
		Capabilities: append([]string(nil), info.Capabilities...),
		ServePID:     info.ServePID,
		ServePort:    info.ServePort,
	}
	d.mu.Lock()
	d.verifiedLink = verified
	d.mu.Unlock()
	return verified, nil
}

// supportsKind reports whether the last verified helper capabilities include
// the operation kind.
func (d *daemon) supportsKind(kind OpKind) bool {
	live := d.opener.LinkInfo()
	caps := live.Capabilities
	if !live.Up {
		d.mu.Lock()
		caps = append([]string(nil), d.verifiedLink.Capabilities...)
		d.mu.Unlock()
	}
	return supports(caps, string(kind))
}

// acceptLoop accepts local client connections until the listener closes.
func (d *daemon) acceptLoop() {
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			return
		}
		// Verify the connecting process belongs to the same user before any
		// protocol work. The endpoint directory/ACL already enforces this;
		// peer credentials are defense in depth.
		if err := verifyListenerPeer(conn); err != nil {
			_ = conn.Close()
			continue
		}
		if d.isShuttingDown() {
			_ = conn.Close()
			continue
		}
		d.handlersWG.Add(1)
		go d.serveConn(conn)
	}
}

// serveConn handles one local client connection.
func (d *daemon) serveConn(conn net.Conn) {
	defer d.handlersWG.Done()
	sc := &serverConn{d: d, conn: conn}
	d.connsMu.Lock()
	d.conns[sc] = struct{}{}
	d.connsMu.Unlock()
	defer func() {
		d.connsMu.Lock()
		delete(d.conns, sc)
		d.connsMu.Unlock()
		sc.close()
	}()
	// Ensure a client that never finishes its hello cannot pin a handler
	// forever. A long-lived operation clears the deadline after hello.
	_ = conn.SetReadDeadline(time.Now().Add(probeHelloTimeout))
	f, err := readFrame(conn)
	if err != nil {
		return
	}
	if f.typ != frameHello {
		_ = sc.writeError(fmt.Errorf("%w: expected hello frame, got type %d", ErrProtocol, f.typ))
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	var hello helloMsg
	if err := decodeJSONFrame(f, &hello); err != nil {
		_ = sc.writeError(err)
		return
	}
	if hello.ProtocolVersion != ProtocolVersion {
		_ = sc.writeError(fmt.Errorf("%w: client protocol version %d, daemon %d", ErrIncompatible, hello.ProtocolVersion, ProtocolVersion))
		return
	}
	if hello.TargetKey != "" && hello.TargetKey != d.targetKey {
		_ = sc.writeError(fmt.Errorf("%w: target key does not match this owner", ErrIncompatible))
		return
	}
	switch hello.Kind {
	case kindStatus, kindDown:
	case kindOpen, kindForward, kindRenew:
		if hello.TargetKey == "" {
			_ = sc.writeError(fmt.Errorf("%w: request requires a target key", ErrIncompatible))
			return
		}
	default:
		_ = sc.writeError(fmt.Errorf("%w: unknown request kind %q", ErrProtocol, hello.Kind))
		return
	}
	compatible := hello.BuildInfo.Equal(d.buildInfo)
	if (hello.Kind == kindOpen || hello.Kind == kindForward || hello.Kind == kindRenew) && !compatible {
		_ = sc.writeError(fmt.Errorf("%w: daemon build %s, client build %s", ErrIncompatible, d.buildInfo, hello.BuildInfo))
		return
	}
	if err := sc.writeJSON(frameHelloOK, helloOKMsg{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       d.buildInfo,
		Target:          d.target,
		TargetKey:       d.targetKey,
	}); err != nil {
		return
	}
	switch hello.Kind {
	case kindStatus:
		_ = sc.writeJSON(frameStatusOK, d.buildStatus(compatible))
	case kindDown:
		if err := sc.writeJSON(frameDownOK, downOKMsg{PID: d.pid}); err != nil {
			return
		}
		d.requestShutdown("down")
	case kindOpen:
		d.handleOpen(sc)
	case kindForward:
		d.handleForward(sc)
	case kindRenew:
		d.handleRenew(sc)
	}
}

// probeHelloTimeout bounds reading the initial hello of a connection so an
// idle or malicious client cannot hold a handler indefinitely.
const probeHelloTimeout = 5 * time.Second

// handleOpen serves one open request after hello. The daemon reuses the
// established link without contacting JumpServer; only when that link must be
// established or rebuilt does it validate the bound asset. It then starts the
// operation and relays streams until a terminal status.
func (d *daemon) handleOpen(sc *serverConn) {
	f, err := readFrame(sc.conn)
	if err != nil {
		return
	}
	if f.typ != frameOpen {
		_ = sc.writeError(fmt.Errorf("%w: expected open frame, got type %d", ErrProtocol, f.typ))
		return
	}
	var spec OperationSpec
	if err := decodeJSONFrame(f, &spec); err != nil {
		_ = sc.writeError(err)
		return
	}
	if err := spec.validate(); err != nil {
		_ = sc.writeError(err)
		return
	}
	if !d.supportsKind(spec.Kind) {
		_ = sc.writeError(fmt.Errorf("%w: helper does not advertise %q capability", ErrUnsupported, string(spec.Kind)))
		return
	}
	openStarted := time.Now()
	d.openPendingStarted()
	pending := true
	defer func() {
		if pending {
			d.openPendingFinished()
		}
	}()

	if _, err := d.ensureLink(d.ctx); err != nil {
		_ = sc.writeError(err)
		return
	}
	if d.isShuttingDown() {
		_ = sc.writeError(fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable))
		return
	}

	// The operation context lives for the whole operation; cancel/close
	// paths end it. Setup (SSH/token/helper) happens before any operation
	// starts and is never retried after Open has been sent.
	opCtx, opCancel := context.WithCancel(context.Background())
	defer opCancel()
	op, err := d.opener.Open(opCtx, spec)
	if err != nil {
		_ = sc.writeError(classifyOperationError(err))
		return
	}
	if d.isShuttingDown() {
		opCancel()
		op.Cancel()
		_ = op.Close()
		_ = sc.writeError(fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable))
		return
	}

	if d.telemetry != nil {
		now := time.Now()
		d.telemetry.recordOpen(now, now.Sub(openStarted))
	}
	d.opStarted(spec.Kind)
	d.recordUsage(spec.Kind, spec.CountUsage, spec.UsageID)
	var flow *trafficFlow
	if d.telemetry != nil {
		flow = &trafficFlow{}
		d.telemetry.traffic.register(flow)
		defer d.telemetry.traffic.unregister(flow)
	}
	pending = false
	d.openPendingFinished()
	defer d.opFinished(spec.Kind)

	initialWindow := 0
	if spec.Kind != OpExec {
		initialWindow = stdinWindowBytes
	}
	if err := sc.writeJSON(frameOpenOK, openOKMsg{Kind: spec.Kind, StdinWindow: initialWindow}); err != nil {
		opCancel()
		op.Cancel()
		_ = op.Close()
		return
	}
	d.relayOperation(sc, op, spec, opCancel, flow)
}

// classifyOperationError maps an opener failure to a secret-free classified
// error. Setup failures before an operation starts are never retried.
func classifyOperationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrHelper) || errors.Is(err, ErrUnsupported) || errors.Is(err, ErrIncompatible) ||
		errors.Is(err, ErrUnavailable) || errors.Is(err, ErrCancelled) || errors.Is(err, ErrAuthExpired) ||
		errors.Is(err, ErrIdentityChanged) || errors.Is(err, ErrAssetNotFound) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrHelper, err)
}

// relayOperation connects the local client frames to the asset-side
// operation and emits exactly one terminal frame (exit or error).
func (d *daemon) relayOperation(sc *serverConn, op AssetOperation, spec OperationSpec, opCancel context.CancelFunc, flow *trafficFlow) {
	opDone := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(opDone) }) }
	defer stop()

	var (
		callerLost      atomic.Bool
		cancelRequested atomic.Bool
		stdinCredit     atomic.Int64
	)
	stdinCredit.Store(stdinWindowBytes)

	var protoMu sync.Mutex
	var protoErr error
	setProtoErr := func(err error) {
		protoMu.Lock()
		if protoErr == nil {
			protoErr = err
		}
		protoMu.Unlock()
	}
	getProtoErr := func() error {
		protoMu.Lock()
		defer protoMu.Unlock()
		return protoErr
	}

	// cancelSignal wakes the main wait when cancellation, caller loss or a
	// client protocol violation is observed.
	cancelSignal := make(chan struct{})
	var cancelSignalOnce sync.Once
	notifyCancel := func() { cancelSignalOnce.Do(func() { close(cancelSignal) }) }

	// Output pumps. Blocking writes to the local connection bound reads from
	// the helper, propagating backpressure end to end.
	var pumpWG sync.WaitGroup
	pump := func(reader io.Reader, typ frameType) {
		defer pumpWG.Done()
		if reader == nil {
			return
		}
		buf := make([]byte, streamChunkSize)
		for {
			n, err := reader.Read(buf)
			if n > 0 {
				if werr := sc.writeFrame(typ, buf[:n]); werr != nil {
					callerLost.Store(true)
					notifyCancel()
					opCancel()
					op.Cancel()
					sc.close()
					return
				}
				flow.addIn(n)
			}
			if err != nil {
				return
			}
		}
	}
	pumpWG.Add(2)
	go pump(op.Stdout(), frameStdout)
	go pump(op.Stderr(), frameStderr)

	// Stdin writer. Client stdin is credit-limited, so this byte-bounded queue
	// can never fill for a compliant client and the local frame reader stays
	// free to process cancel and resize even while the helper applies
	// backpressure.
	stdinQ := newStdinRelayQueue(stdinWindowBytes)
	var stdinWG sync.WaitGroup
	if stdin := op.Stdin(); stdin != nil {
		stdinWG.Add(1)
		go func() {
			defer stdinWG.Done()
			buf := make([]byte, streamChunkSize)
			for {
				select {
				case <-opDone:
					return
				default:
				}
				n, eof, ok := stdinQ.take(buf)
				if ok {
					if eof {
						if err := stdin.Close(); err != nil {
							opCancel()
							op.Cancel()
							return
						}
						continue
					}
					written := 0
					for written < n {
						w, err := stdin.Write(buf[written:n])
						if w > 0 {
							stdinCredit.Add(int64(w))
							flow.addOut(w)
							if werr := sc.writeJSON(frameStdinWindow, windowMsg{Bytes: w}); werr != nil {
								callerLost.Store(true)
								notifyCancel()
								opCancel()
								op.Cancel()
								return
							}
							written += w
						}
						if err != nil {
							opCancel()
							op.Cancel()
							return
						}
						if w == 0 {
							opCancel()
							op.Cancel()
							return
						}
					}
					continue
				}
				select {
				case <-opDone:
					return
				case <-stdinQ.signal:
				}
			}
		}()
	}

	// Local frame reader: stdin, stdin EOF, resize, cancel and caller loss.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			f, err := readFrame(sc.conn)
			if err != nil {
				select {
				case <-opDone:
				default:
					callerLost.Store(true)
					notifyCancel()
					opCancel()
					op.Cancel()
				}
				return
			}
			switch f.typ {
			case frameStdin:
				if op.Stdin() == nil {
					setProtoErr(fmt.Errorf("%w: stdin is not available for this operation", ErrProtocol))
					notifyCancel()
					opCancel()
					op.Cancel()
					return
				}
				if stdinQ.halfClosed() {
					setProtoErr(fmt.Errorf("%w: stdin is already half-closed", ErrProtocol))
					notifyCancel()
					opCancel()
					op.Cancel()
					return
				}
				n := int64(len(f.payload))
				ok := false
				for {
					cur := stdinCredit.Load()
					if cur < n {
						break
					}
					if stdinCredit.CompareAndSwap(cur, cur-n) {
						ok = true
						break
					}
				}
				if !ok {
					setProtoErr(fmt.Errorf("%w: client exceeded the stdin flow-control window", ErrProtocol))
					notifyCancel()
					opCancel()
					op.Cancel()
					return
				}
				if !stdinQ.push(f.payload) {
					setProtoErr(fmt.Errorf("%w: client exceeded the stdin flow-control window", ErrProtocol))
					notifyCancel()
					opCancel()
					op.Cancel()
					return
				}
			case frameStdinEOF:
				if op.Stdin() == nil {
					continue
				}
				stdinQ.pushEOF()
			case frameResize:
				var msg resizeMsg
				if err := decodeJSONFrame(f, &msg); err != nil {
					setProtoErr(err)
					notifyCancel()
					opCancel()
					op.Cancel()
					return
				}
				_ = op.Resize(msg.Cols, msg.Rows)
			case frameCancel:
				cancelRequested.Store(true)
				notifyCancel()
				opCancel()
				op.Cancel()
			default:
				setProtoErr(fmt.Errorf("%w: unexpected frame type %d during operation", ErrProtocol, f.typ))
				notifyCancel()
				opCancel()
				op.Cancel()
				return
			}
		}
	}()

	// Wait for the operation to finish. On cancel/caller loss, bound how long
	// Wait may take before the daemon force-closes the operation.
	waitCh := make(chan waitResult, 1)
	go func() {
		status, err := op.Wait(context.Background())
		waitCh <- waitResult{status: status, err: err}
	}()

	var res waitResult
	select {
	case res = <-waitCh:
	case <-cancelSignal:
		timer := time.NewTimer(cancelWaitGrace)
		select {
		case res = <-waitCh:
			timer.Stop()
		case <-timer.C:
			res.err = fmt.Errorf("%w: operation did not stop after cancellation", ErrCancelled)
		}
	}

	// Stop the stdin writer and finish stream delivery before the terminal
	// frame so output frames always precede exit/error frames.
	stop()

	pumpDone := make(chan struct{})
	go func() {
		pumpWG.Wait()
		stdinWG.Wait()
		close(pumpDone)
	}()
	select {
	case <-pumpDone:
	case <-time.After(pumpDrainGrace):
		_ = op.Close()
		select {
		case <-pumpDone:
		case <-time.After(time.Second):
		}
	}
	_ = op.Close()
	opCancel()

	if callerLost.Load() {
		sc.close()
	} else if proto := getProtoErr(); proto != nil {
		_ = sc.writeError(proto)
	} else if cancelRequested.Load() {
		_ = sc.writeError(fmt.Errorf("%w: operation cancelled by caller", ErrCancelled))
	} else if res.err != nil {
		_ = sc.writeError(classifyOperationError(res.err))
	} else {
		_ = sc.writeExit(res.status)
	}
	sc.close()
	// The local reader unblocks on connection close; wait briefly for a clean
	// handler exit without ever hanging shutdown.
	select {
	case <-readerDone:
	case <-time.After(time.Second):
	}
}

// waitResult carries an operation's terminal result across a goroutine.
type waitResult struct {
	status ExitStatus
	err    error
}
