package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultForwardMaxConnections is the per-mapping accept limit.
	DefaultForwardMaxConnections = 64
	// MaxForwardMaxConnections bounds one explicit mapping limit.
	MaxForwardMaxConnections = 4096
)

// ForwardSpec describes one local TCP listener and the service reachable from
// its tunnel owner's asset. Bind is a local IP literal (or localhost); an empty
// value selects 127.0.0.1. TargetHost is resolved and connected from the asset,
// never by the local CLI.
type ForwardSpec struct {
	Bind           string `json:"bind,omitempty"`
	LocalPort      int    `json:"local_port"`
	TargetHost     string `json:"target_host"`
	TargetPort     int    `json:"target_port"`
	MaxConnections int    `json:"max_connections,omitempty"`
}

// ForwardMapping is the effective, non-secret view of one owner-owned
// listener. Bind and LocalPort are the actual bound values, including a
// selected ephemeral port when LocalPort was requested as zero.
type ForwardMapping struct {
	ID             string `json:"id"`
	Bind           string `json:"bind"`
	LocalPort      int    `json:"local_port"`
	TargetHost     string `json:"target_host"`
	TargetPort     int    `json:"target_port"`
	MaxConnections int    `json:"max_connections"`
	Active         int    `json:"active"`
	Foreground     bool   `json:"foreground,omitempty"`
	Exposed        bool   `json:"exposed,omitempty"`
}

// Forward control messages are carried only on the owner's local control
// connection (a Unix socket on Linux/macOS or a named pipe on Windows). The
// listener itself carries the TCP payload.
const (
	forwardActionAdd    = "add"
	forwardActionList   = "list"
	forwardActionRemove = "remove"
)

type forwardRequest struct {
	Action   string        `json:"action"`
	Mappings []ForwardSpec `json:"mappings,omitempty"`
	IDs      []string      `json:"ids,omitempty"`
	All      bool          `json:"all,omitempty"`
	// Foreground makes add mappings owned by this control connection. They
	// are removed when the connection ends.
	Foreground bool `json:"foreground,omitempty"`
}

type forwardResponse struct {
	Mappings  []ForwardMapping          `json:"mappings"`
	Telemetry []ForwardMappingTelemetry `json:"mapping_telemetry,omitempty"`
}

// NormalizeForwardSpec validates a mapping and fills the default bind address
// and connection limit. LocalPort zero remains a request for an ephemeral
// listener and is replaced by the bound port only in ForwardMapping snapshots.
func NormalizeForwardSpec(spec ForwardSpec) (ForwardSpec, error) {
	bind := strings.TrimSpace(spec.Bind)
	if bind == "" {
		bind = "127.0.0.1"
	}
	if bind == "localhost" {
		bind = "127.0.0.1"
	}
	addr, err := netip.ParseAddr(bind)
	if err != nil || addr.Zone() != "" {
		return ForwardSpec{}, fmt.Errorf("%w: bind address %q must be an IP literal or localhost", ErrForward, spec.Bind)
	}
	spec.Bind = addr.String()
	if spec.LocalPort < 0 || spec.LocalPort > 65535 {
		return ForwardSpec{}, fmt.Errorf("%w: local port %d is out of range", ErrForward, spec.LocalPort)
	}
	if err := validateForwardTarget(spec.TargetHost, spec.TargetPort); err != nil {
		return ForwardSpec{}, err
	}
	if spec.MaxConnections == 0 {
		spec.MaxConnections = DefaultForwardMaxConnections
	}
	if spec.MaxConnections < 1 || spec.MaxConnections > MaxForwardMaxConnections {
		return ForwardSpec{}, fmt.Errorf("%w: max connections %d must be between 1 and %d", ErrForward, spec.MaxConnections, MaxForwardMaxConnections)
	}
	return spec, nil
}

func validateForwardTarget(host string, port int) error {
	if host == "" || len(host) > 253 || strings.TrimSpace(host) != host {
		return fmt.Errorf("%w: target host %q is invalid", ErrForward, host)
	}
	for _, r := range host {
		if r <= 0x20 || r == 0x7f || r == '[' || r == ']' || r == '/' || r == '\\' {
			return fmt.Errorf("%w: target host %q is invalid", ErrForward, host)
		}
	}
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return fmt.Errorf("%w: target host %q is not a valid IPv6 address", ErrForward, host)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("%w: target port %d is out of range", ErrForward, port)
	}
	return nil
}

// forwardManager owns every local TCP listener created on one tunnel owner.
type forwardManager struct {
	d *daemon

	mu       sync.Mutex
	closed   bool
	next     uint64
	mappings map[string]*forwardMapping

	acceptWG sync.WaitGroup
	connWG   sync.WaitGroup
}

type forwardMapping struct {
	m *forwardManager

	id         string
	spec       ForwardSpec
	listener   *net.TCPListener
	foreground bool
	owner      *serverConn
	ctx        context.Context
	cancel     context.CancelFunc
	tokens     chan struct{}
	active     atomic.Int64

	// statsMu guards values recorded only at connection admission, successful
	// setup and status snapshots. The byte relay updates only atomic counters
	// through its trafficFlow and never takes this lock.
	statsMu  sync.Mutex
	peak     int
	accepted uint64
	open     latencyWindow
	traffic  trafficMeter

	mu     sync.Mutex
	closed bool
	conns  map[*net.TCPConn]struct{}
}

func newForwardManager(d *daemon) *forwardManager {
	return &forwardManager{d: d, mappings: make(map[string]*forwardMapping)}
}

// add atomically validates and binds all mappings. A conflict leaves every
// existing mapping unchanged and closes any listeners already bound for this
// request. Exact duplicates of an explicit existing mapping are idempotent.
func (m *forwardManager) add(specs []ForwardSpec, foreground bool, owner *serverConn) ([]ForwardMapping, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("%w: at least one mapping is required", ErrForward)
	}
	normalized := make([]ForwardSpec, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		next, err := NormalizeForwardSpec(spec)
		if err != nil {
			return nil, err
		}
		if next.LocalPort != 0 {
			key := net.JoinHostPort(next.Bind, strconv.Itoa(next.LocalPort))
			if _, ok := seen[key]; ok {
				return nil, fmt.Errorf("%w: duplicate local endpoint %s", ErrForward, key)
			}
			seen[key] = struct{}{}
		}
		normalized = append(normalized, next)
	}

	// Binding and commit must not race an idle shutdown. The hold becomes a
	// persistent listener count before this setup guard is released.
	m.d.openPendingStarted()
	defer m.d.openPendingFinished()
	if m.d.isShuttingDown() {
		return nil, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}

	created := make([]*forwardMapping, 0, len(normalized))
	result := make([]*forwardMapping, 0, len(normalized))
	rollback := func() {
		for _, fm := range created {
			fm.cancel()
			_ = fm.listener.Close()
		}
	}
	for _, spec := range normalized {
		if spec.LocalPort != 0 {
			key := net.JoinHostPort(spec.Bind, strconv.Itoa(spec.LocalPort))
			if existing := m.findExactLocked(spec); existing != nil {
				if foreground || existing.foreground {
					rollback()
					return nil, fmt.Errorf("%w: local mapping %s is already configured", ErrForward, net.JoinHostPort(spec.Bind, strconv.Itoa(spec.LocalPort)))
				}
				result = append(result, existing)
				continue
			}
			for _, existing := range m.mappings {
				addr := existing.listener.Addr().(*net.TCPAddr)
				if net.JoinHostPort(addr.IP.String(), strconv.Itoa(addr.Port)) == key {
					rollback()
					return nil, fmt.Errorf("%w: local endpoint %s is already mapped to %s:%d",
						ErrForward, key, existing.spec.TargetHost, existing.spec.TargetPort)
				}
			}
		}
		listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP(spec.Bind), Port: spec.LocalPort})
		if err != nil {
			rollback()
			return nil, fmt.Errorf("%w: bind %s: %v", ErrForward, net.JoinHostPort(spec.Bind, strconv.Itoa(spec.LocalPort)), err)
		}
		m.next++
		ctx, cancel := context.WithCancel(m.d.ctx)
		fm := &forwardMapping{
			m: m, id: fmt.Sprintf("f%d", m.next), spec: spec, listener: listener,
			foreground: foreground, owner: owner, ctx: ctx, cancel: cancel,
			tokens: make(chan struct{}, spec.MaxConnections), conns: make(map[*net.TCPConn]struct{}),
		}
		fm.traffic.sample(time.Now())
		created = append(created, fm)
		result = append(result, fm)
	}
	for _, fm := range created {
		m.mappings[fm.id] = fm
	}
	if len(created) > 0 {
		m.startAccepting(created)
	}
	m.d.forwardRequestSucceeded(len(created))
	return snapshots(result), nil
}

func (m *forwardManager) findExactLocked(spec ForwardSpec) *forwardMapping {
	for _, fm := range m.mappings {
		if fm.spec.Bind == spec.Bind && fm.spec.LocalPort == spec.LocalPort &&
			fm.spec.TargetHost == spec.TargetHost && fm.spec.TargetPort == spec.TargetPort &&
			fm.spec.MaxConnections == spec.MaxConnections {
			return fm
		}
	}
	return nil
}

// remove deletes selected mappings, closes their listeners and accepted
// connections. The returned owners identify foreground control sessions that
// should be closed after the remove response is written.
func (m *forwardManager) remove(ids []string, all bool, requester *serverConn) ([]ForwardMapping, []*serverConn, int, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, 0, fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}
	selected := make([]*forwardMapping, 0)
	if all {
		for _, fm := range m.mappings {
			selected = append(selected, fm)
		}
	} else {
		wanted := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			wanted[id] = struct{}{}
		}
		for _, fm := range m.mappings {
			if _, ok := wanted[fm.id]; ok {
				selected = append(selected, fm)
				delete(wanted, fm.id)
			}
		}
		if len(wanted) > 0 {
			missing := make([]string, 0, len(wanted))
			for id := range wanted {
				missing = append(missing, id)
			}
			sort.Strings(missing)
			m.mu.Unlock()
			return nil, nil, 0, fmt.Errorf("%w: unknown forwarding mapping %s", ErrForward, strings.Join(missing, ", "))
		}
	}
	for _, fm := range selected {
		delete(m.mappings, fm.id)
	}
	m.mu.Unlock()

	owners := make([]*serverConn, 0)
	seenOwner := make(map[*serverConn]struct{})
	for _, fm := range selected {
		fm.close()
		if fm.foreground && fm.owner != nil && fm.owner != requester {
			if _, ok := seenOwner[fm.owner]; !ok {
				seenOwner[fm.owner] = struct{}{}
				owners = append(owners, fm.owner)
			}
		}
	}
	if len(selected) > 0 {
		m.d.forwardMappingsRemoved(len(selected))
	}
	return m.list(), owners, len(selected), nil
}

func (m *forwardManager) list() []ForwardMapping {
	m.mu.Lock()
	mappings := make([]*forwardMapping, 0, len(m.mappings))
	for _, fm := range m.mappings {
		mappings = append(mappings, fm)
	}
	m.mu.Unlock()
	return snapshots(mappings)
}

func (m *forwardManager) listWithTelemetry(now time.Time) ([]ForwardMapping, []ForwardMappingTelemetry) {
	m.mu.Lock()
	mappings := make([]*forwardMapping, 0, len(m.mappings))
	for _, fm := range m.mappings {
		mappings = append(mappings, fm)
	}
	m.mu.Unlock()
	out := snapshots(mappings)
	stats := make([]ForwardMappingTelemetry, 0, len(mappings))
	for _, fm := range mappings {
		stats = append(stats, ForwardMappingTelemetry{ID: fm.id, Telemetry: fm.telemetry(now)})
	}
	sort.Slice(stats, func(i, j int) bool { return forwardIDLess(stats[i].ID, stats[j].ID) })
	return out, stats
}

// sampleTelemetry reads each mapping's flow atomics on the owner's sampler
// goroutine. It does not hold the manager lock while taking flow snapshots.
func (m *forwardManager) sampleTelemetry(now time.Time) {
	m.mu.Lock()
	mappings := make([]*forwardMapping, 0, len(m.mappings))
	for _, fm := range m.mappings {
		mappings = append(mappings, fm)
	}
	m.mu.Unlock()
	for _, fm := range mappings {
		fm.traffic.sample(now)
	}
}

func (fm *forwardMapping) telemetry(now time.Time) *ForwardTelemetry {
	fm.statsMu.Lock()
	peak, accepted := fm.peak, fm.accepted
	open := fm.open.summary(now)
	fm.statsMu.Unlock()
	return &ForwardTelemetry{
		PeakActive: peak,
		Accepted:   accepted,
		Open:       open,
		Traffic:    fm.traffic.snapshot(now),
	}
}

func snapshots(mappings []*forwardMapping) []ForwardMapping {
	out := make([]ForwardMapping, 0, len(mappings))
	for _, fm := range mappings {
		addr := fm.listener.Addr().(*net.TCPAddr)
		out = append(out, ForwardMapping{
			ID: fm.id, Bind: addr.IP.String(), LocalPort: addr.Port,
			TargetHost: fm.spec.TargetHost, TargetPort: fm.spec.TargetPort,
			MaxConnections: fm.spec.MaxConnections, Active: int(fm.active.Load()),
			Foreground: fm.foreground, Exposed: !addr.IP.IsLoopback(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return forwardIDLess(out[i].ID, out[j].ID) })
	return out
}

func forwardIDLess(a, b string) bool {
	ai, _ := strconv.ParseUint(strings.TrimPrefix(a, "f"), 10, 64)
	bi, _ := strconv.ParseUint(strings.TrimPrefix(b, "f"), 10, 64)
	return ai < bi
}

func (m *forwardManager) startAccepting(mappings []*forwardMapping) {
	for _, fm := range mappings {
		m.acceptWG.Add(1)
		go func(fm *forwardMapping) {
			defer m.acceptWG.Done()
			for {
				select {
				case fm.tokens <- struct{}{}:
				case <-fm.ctx.Done():
					return
				}
				conn, err := fm.listener.AcceptTCP()
				if err != nil {
					<-fm.tokens
					return
				}
				acceptedAt := time.Now()
				if !fm.register(conn) {
					<-fm.tokens
					_ = conn.Close()
					return
				}
				m.connWG.Add(1)
				go func() {
					defer m.connWG.Done()
					defer fm.release(conn)
					m.d.serveForwardConn(fm, conn, acceptedAt)
				}()
			}
		}(fm)
	}
}

func (fm *forwardMapping) register(conn *net.TCPConn) bool {
	fm.mu.Lock()
	if fm.closed || fm.ctx.Err() != nil {
		fm.mu.Unlock()
		return false
	}
	fm.conns[conn] = struct{}{}
	current := int(fm.active.Add(1))
	fm.mu.Unlock()

	fm.statsMu.Lock()
	fm.accepted++
	if current > fm.peak {
		fm.peak = current
	}
	fm.statsMu.Unlock()
	return true
}

func (fm *forwardMapping) release(conn *net.TCPConn) {
	fm.mu.Lock()
	delete(fm.conns, conn)
	fm.mu.Unlock()
	fm.active.Add(-1)
	_ = conn.Close()
	<-fm.tokens
}

func (fm *forwardMapping) close() {
	fm.mu.Lock()
	if fm.closed {
		fm.mu.Unlock()
		return
	}
	fm.closed = true
	conns := make([]*net.TCPConn, 0, len(fm.conns))
	for conn := range fm.conns {
		conns = append(conns, conn)
	}
	fm.mu.Unlock()
	fm.cancel()
	_ = fm.listener.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// closeAll closes every listener and accepted connection. wait must only be
// called after closeAll, when no accept loop can add another accepted
// connection.
func (m *forwardManager) closeAll() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	mappings := make([]*forwardMapping, 0, len(m.mappings))
	for _, fm := range m.mappings {
		mappings = append(mappings, fm)
	}
	m.mappings = make(map[string]*forwardMapping)
	m.mu.Unlock()
	for _, fm := range mappings {
		fm.close()
	}
	if len(mappings) > 0 {
		m.d.forwardMappingsRemoved(len(mappings))
	}
}

func (m *forwardManager) wait() {
	m.acceptWG.Wait()
	m.connWG.Wait()
}

func (d *daemon) serveForwardConn(fm *forwardMapping, conn *net.TCPConn, acceptedAt time.Time) {
	opener, ok := d.opener.(ForwardOpener)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(fm.ctx)
	defer cancel()

	// A healthy link is pure forwarding: no per-connection JumpServer API
	// validation. ensureLink validates only when it must establish or rebuild
	// the asset link.
	if _, err := d.ensureLink(ctx); err != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	stream, err := opener.OpenForward(ctx, fm.spec.TargetHost, fm.spec.TargetPort)
	if err != nil {
		return
	}
	defer stream.Close()
	if ctx.Err() != nil {
		return
	}
	if d.telemetry != nil {
		now := time.Now()
		d.telemetry.recordOpen(now, now.Sub(acceptedAt))
		fm.statsMu.Lock()
		fm.open.record(now, now.Sub(acceptedAt))
		fm.statsMu.Unlock()
	}
	d.opStarted(OpForward)
	defer d.opFinished(OpForward)
	var flow *trafficFlow
	if d.telemetry != nil {
		flow = &trafficFlow{}
		d.telemetry.traffic.register(flow)
		fm.traffic.register(flow)
		defer d.telemetry.traffic.unregister(flow)
		defer fm.traffic.unregister(flow)
	}
	bridgeForwardTraffic(ctx, conn, stream, flow)
}

// bridgeForward copies both directions independently. A clean EOF only
// half-closes the opposite writer; it does not end the other direction. Any
// I/O error, cancellation or final completion closes both ends.
func bridgeForward(ctx context.Context, local *net.TCPConn, remote ForwardStream) {
	bridgeForwardTraffic(ctx, local, remote, nil)
}

func bridgeForwardTraffic(ctx context.Context, local *net.TCPConn, remote ForwardStream, flow *trafficFlow) {
	var closeOnce sync.Once
	abort := func() {
		closeOnce.Do(func() {
			_ = local.Close()
			_ = remote.Close()
		})
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			abort()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		abort()
	}()

	errc := make(chan error, 2)
	go func() {
		var dst io.Writer = remote
		if flow != nil {
			dst = &trafficWriter{w: remote, flow: flow, out: true}
		}
		_, err := io.Copy(dst, local)
		if err == nil {
			err = remote.CloseWrite()
		}
		errc <- err
	}()
	go func() {
		var dst io.Writer = local
		if flow != nil {
			dst = &trafficWriter{w: local, flow: flow}
		}
		_, err := io.Copy(dst, remote)
		if err == nil {
			err = local.CloseWrite()
		}
		errc <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-errc; err != nil {
			abort()
		}
	}
}

// trafficWriter counts only bytes accepted by the destination. It adds no
// buffer and no per-write lock; the owner samples the flow's atomics once per
// second on a separate goroutine.
type trafficWriter struct {
	w    io.Writer
	flow *trafficFlow
	out  bool
}

func (w *trafficWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if w.out {
		w.flow.addOut(n)
	} else {
		w.flow.addIn(n)
	}
	return n, err
}
