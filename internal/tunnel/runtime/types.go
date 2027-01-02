package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

const (
	// HiddenDaemonCommand is the single argument the CLI passes when it
	// re-executes itself as a tunnel daemon. The hidden CLI command must call
	// RunDaemon.
	HiddenDaemonCommand = "__tunnel-daemon"

	// ProtocolVersion is the local owner/client wire protocol version. A client
	// and daemon may only exchange messages when both agree on it. The
	// transport is a Unix socket on Linux/macOS and a named pipe on Windows;
	// the frames are identical on both.
	//
	// The version intentionally stays 2. The renew request kind and
	// frameRenew/frameRenewOK frames are appended to protocol 2 as an additive
	// extension served only to same-build owners, so a newer CLI can still
	// query status and explicit down on older v1.1/v1.2 protocol-2 owners.
	// The asset-side helper RPC protocol is independent and remains 3.
	ProtocolVersion = 2

	// ReadinessFD is the inherited descriptor (ExtraFiles[0] in the child)
	// used by the daemon to report readiness to its parent on Linux and macOS.
	// Windows cannot pass extra descriptors, so it names an owner-only readiness
	// pipe in ReadinessPipeEnv instead.
	ReadinessFD = 3

	// ReadinessPipeEnv is the environment variable through which the parent
	// CLI passes the non-secret, parent-created Windows readiness pipe name to
	// the daemon. Startup configuration and session credentials never travel
	// through the environment.
	ReadinessPipeEnv = "JMS_TUNNEL_READINESS_PIPE"

	// DefaultIdleTimeout is how long an owner with no active operations stays
	// alive after its last business operation finished.
	DefaultIdleTimeout = 30 * time.Minute

	// DefaultStartupTimeout bounds how long Manager.Start waits for a newly
	// spawned daemon to report readiness. The daemon bounds asset
	// revalidation and link setup separately, below this total.
	DefaultStartupTimeout = 90 * time.Second

	// DefaultProbeTimeout bounds one connection/handshake to an existing
	// owner during Find/Status/List scans.
	DefaultProbeTimeout = 2 * time.Second

	// DefaultStopTimeout bounds how long Manager.Down waits for a stopped
	// owner's local endpoint to disappear.
	DefaultStopTimeout = 5 * time.Second

	// DefaultCancelGrace bounds how long shutdown waits for operation
	// handlers to finish after their connections are closed.
	DefaultCancelGrace = 3 * time.Second
)

// maxStartupConfigSize bounds the StartupConfig read from stdin.
const maxStartupConfigSize = 1 << 20

// OpKind identifies one local operation kind.
type OpKind string

const (
	// OpExec runs one command with separate stdout/stderr and an exit status.
	OpExec OpKind = "exec"
	// OpPTY runs an interactive login shell on a real PTY with merged output.
	OpPTY OpKind = "pty"
	// OpStdio runs one full-duplex command: stdin, separate stdout/stderr and
	// a half-close on stdin EOF.
	OpStdio OpKind = "stdio"
	// OpSFTP runs the trusted SFTP server with raw SFTP bytes on stdin/stdout.
	OpSFTP OpKind = "sftp"
	// OpForward is one accepted local TCP connection forwarded through the
	// helper's TCP RPC operation. It is owned by a daemon mapping, not opened
	// by a local operation request.
	OpForward OpKind = "forward"
)

// ServerIdentity identifies the JumpServer server bound to an owner. ID is
// the stable configuration id and BaseURL is the normalized HTTP(S) base URL;
// together (and BaseURL alone when no ID is available) they form the stable
// server identity used for target keys. Name is a display alias only: when a
// query and owner both carry an ID, the ID (plus BaseURL when queried) decides
// the match, so renaming an alias does not create a second owner for the same
// server. At least one of ID, Name or BaseURL must be set.
type ServerIdentity struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

// Target is the identity bound when a tunnel owner is created. Server,
// AssetID, Account and Protocol are validated when the asset link is
// established or rebuilt and compared with the bound identity; AssetName is
// the name used to resolve the asset again. Healthy operations and forwarded
// connections reuse the link without revalidating the target.
type Target struct {
	Server    ServerIdentity `json:"server"`
	AssetName string         `json:"asset_name"`
	AssetID   string         `json:"asset_id"`
	Account   string         `json:"account"`
	Protocol  string         `json:"protocol"`
}

// Query locates live owners without contacting JumpServer. Account and
// Protocol are optional filters: an empty value matches any owner, which is
// only unambiguous when a single owner matches. A zero BuildInfo or
// ProtocolVersion falls back to the Manager's configured values.
type Query struct {
	Server          ServerIdentity `json:"server"`
	AssetName       string         `json:"asset_name"`
	Account         string         `json:"account,omitempty"`
	Protocol        string         `json:"protocol,omitempty"`
	BuildInfo       buildinfo.Info `json:"build_info"`
	ProtocolVersion int            `json:"protocol_version,omitempty"`
}

// HelperConfig describes the configured asset-side helper. Command is an
// executable path or name on the asset (quoted as one shell word); Args are
// passed to it as individual shell-quoted arguments. BuildInfo and Protocol
// are the expected helper build identity and RPC protocol version; the
// daemon refuses to accept ready (and never sends the RPC token) unless the
// helper announcement matches both. RequiredCapabilities, when non-empty,
// are capability names the helper must announce before the token is sent.
type HelperConfig struct {
	Command              string         `json:"command"`
	Args                 []string       `json:"args,omitempty"`
	BuildInfo            buildinfo.Info `json:"build_info"`
	Protocol             int            `json:"protocol"`
	RequiredCapabilities []string       `json:"required_capabilities,omitempty"`
}

// StartRequest is the input for Manager.Start. SessionState is secret and is
// only transported to the spawned daemon over the inherited stdin pipe. The
// caller is expected to have logged in and resolved Target in the foreground;
// Target.AssetID, Account and Protocol must be populated. A zero BuildInfo
// falls back to the Manager's build identity.
type StartRequest struct {
	Target       Target
	SessionState jumpserver.SessionState
	BuildInfo    buildinfo.Info
	Helper       HelperConfig
	IdleTimeout  time.Duration
	// DisableIdle disables idle expiry entirely when true, so a zero
	// IdleTimeout means "never expire" instead of the 30-minute default.
	// When false, a zero IdleTimeout selects DefaultIdleTimeout.
	DisableIdle bool
}

// StartupConfig is the secret-bearing configuration a daemon reads from its
// inherited stdin pipe. It is never written to disk or passed in argv or the
// environment. Session contains bearer/cookie credentials; do not log or
// format a StartupConfig (its String and GoString methods redact it).
type StartupConfig struct {
	ProtocolVersion int                     `json:"protocol_version"`
	BuildInfo       buildinfo.Info          `json:"build_info"`
	Target          Target                  `json:"target"`
	Session         jumpserver.SessionState `json:"session"`
	Helper          HelperConfig            `json:"helper"`
	IdleTimeout     time.Duration           `json:"idle_timeout,omitempty"`
	// DisableIdle disables idle expiry when true. Zero IdleTimeout with
	// DisableIdle false selects DefaultIdleTimeout.
	DisableIdle bool `json:"disable_idle,omitempty"`
	// RuntimeDir overrides the runtime directory selected by the parent. It
	// is non-secret and lets the parent and child agree on one location.
	RuntimeDir string `json:"runtime_dir,omitempty"`
}

// Readiness is the single JSON line a daemon writes to its readiness channel
// (fd 3 on Linux/macOS, the parent-created readiness pipe on Windows) before it
// starts serving or exits on startup failure.
type Readiness struct {
	OK              bool           `json:"ok"`
	Code            string         `json:"code,omitempty"`
	Error           string         `json:"error,omitempty"`
	ProtocolVersion int            `json:"protocol_version,omitempty"`
	BuildInfo       buildinfo.Info `json:"build_info,omitempty"`
	Target          Target         `json:"target,omitempty"`
	PID             int            `json:"pid,omitempty"`
}

// State is the high-level daemon state reported in Status.
type State string

const (
	// StateReady means the asset link is up and operations can be served.
	StateReady State = "ready"
	// StateDegraded means the asset link is down (helper or transport lost)
	// and a new operation will try to re-establish it once.
	StateDegraded State = "degraded"
	// StateAuthExpired is the legacy authentication state. Owners never report
	// it anymore: a rejected session is an internal diagnostic (see Auth on
	// Status) and does not block the tunnel, so State is always ready, degraded
	// or shutting_down. The constant is retained for source compatibility.
	StateAuthExpired State = "auth_expired"
	// StateShuttingDown means the owner is stopping.
	StateShuttingDown State = "shutting_down"
)

// LinkState is the state of the SSH/helper link to the asset.
type LinkState string

const (
	// LinkUp means the helper shell and loopback listener are usable.
	LinkUp LinkState = "up"
	// LinkDown means the asset link is not established or was lost.
	LinkDown LinkState = "down"
)

// AuthState is the daemon's internal authentication diagnostic. It is not a
// tunnel state and does not block the asset link or existing streams; the CLI
// may use it to decide whether to renew the session proactively.
type AuthState string

const (
	// AuthValid means the most recent session-authenticated request succeeded
	// (or no rejection was observed since the owner started).
	AuthValid AuthState = "valid"
	// AuthExpired means the most recent automatic Bearer renewal or asset
	// revalidation failed while establishing/rebuilding a link. The owner can
	// still serve operations that do not need the API, retries authentication
	// on the next link rebuild, and returns to AuthValid after a successful
	// renewal, revalidation or CLI hot-swap.
	AuthExpired AuthState = "expired"
)

// HelperStatus is the verified helper identity and its asset-side listener.
// When the link is down, ServePID and ServePort are zero and the remaining
// fields remember the last verified helper identity and capabilities.
type HelperStatus struct {
	BuildInfo    buildinfo.Info `json:"build_info"`
	Protocol     int            `json:"protocol"`
	ServePID     int            `json:"serve_pid,omitempty"`
	ServePort    int            `json:"serve_port,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
}

// Status is the structured owner status. It contains no tokens or cookies.
// Human rendering belongs to the CLI.
type Status struct {
	ProtocolVersion int            `json:"protocol_version"`
	Daemon          buildinfo.Info `json:"daemon"`
	// Compatible is computed against the querying client's build identity. It
	// is true only when both builds validate and are equal.
	Compatible bool          `json:"compatible"`
	Target     Target        `json:"target"`
	PID        int           `json:"pid"`
	StartedAt  time.Time     `json:"started_at"`
	Uptime     time.Duration `json:"uptime"`
	State      State         `json:"state"`
	Link       LinkState     `json:"link_state"`
	// Auth is an internal diagnostic for the CLI's renewal decision. It is
	// not a tunnel state, is not a user-facing status field and is not shown
	// by the CLI; State remains ready while the link is usable even when Auth
	// is expired.
	Auth         AuthState      `json:"auth"`
	Helper       HelperStatus   `json:"helper"`
	Capabilities []string       `json:"capabilities,omitempty"`
	ActiveOps    int            `json:"active_ops"`
	ActiveByKind map[string]int `json:"active_by_kind,omitempty"`
	// OperationsByKind holds cumulative high-level operation usage for this
	// owner since it started. Unlike ActiveByKind, completed operations stay
	// counted. Keys are operation kinds ("exec", "pty", "sftp", "stdio").
	OperationsByKind map[string]uint64 `json:"operations_by_kind,omitempty"`
	IdleTimeout      time.Duration     `json:"idle_timeout"`
	// IdleDisabled reports that idle expiry is disabled. In that case
	// IdleTimeout is zero and the owner stays alive until down or signal.
	IdleDisabled bool `json:"idle_disabled,omitempty"`
	// IdleFor is the time since the last business operation finished while
	// no operation is active; it is zero while operations are active.
	IdleFor time.Duration `json:"idle_for"`
	// ForwardListeners is the number of persistent and foreground port
	// mappings currently owned by this daemon. While this is nonzero the owner
	// is not idle-expired, even if the last API authentication attempt failed.
	ForwardListeners int `json:"forward_listeners"`
	// ForwardCount counts successful add requests (one per CLI `forward up`)
	// for this owner's lifetime.
	ForwardCount uint64 `json:"forward_count,omitempty"`
	// Telemetry is a bounded, optional real-time view of load, traffic and
	// latency. It is absent for owners predating these measurements.
	Telemetry *Telemetry `json:"telemetry,omitempty"`
}

// ExitStatus is the terminal status of an operation that exited on its own.
// Code is the exit status, or 128+signal when Signal is non-zero.
type ExitStatus struct {
	Code   int `json:"code"`
	Signal int `json:"signal,omitempty"`
}

// OperationSpec describes one operation to open on a tunnel owner.
//
// Kind selects the operation. Command is required for OpExec and OpStdio and
// ignored otherwise. LoginShell requests a login shell for OpExec and
// OpStdio. Term, Cols, Rows and Env configure OpPTY; Env keys must be in the
// helper's allowlist (terminal preference variables). OpSFTP ignores Command
// and runs the helper's configured SFTP server.
type OperationSpec struct {
	Kind       OpKind            `json:"kind"`
	Command    string            `json:"command,omitempty"`
	LoginShell bool              `json:"login_shell,omitempty"`
	Term       string            `json:"term,omitempty"`
	Cols       int               `json:"cols,omitempty"`
	Rows       int               `json:"rows,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	// CountUsage marks one request belonging to a user-visible CLI operation
	// for the owner's cumulative usage counters. Internal helper operations
	// (for example SFTP verification commands) leave this false.
	CountUsage bool `json:"count_usage,omitempty"`
	// UsageID groups several request channels that are one user-visible
	// operation. A sftp transfer may open multiple SFTP sessions and shares
	// one ID, so it increments the sftp counter once. Empty IDs count each
	// operation independently.
	UsageID string `json:"usage_id,omitempty"`
}

// validate checks an operation spec before it is sent to a daemon.
func (s OperationSpec) validate() error {
	if len(s.UsageID) > 128 {
		return fmt.Errorf("%w: usage id is too long", ErrUnsupported)
	}
	if s.UsageID != "" && !s.CountUsage {
		return fmt.Errorf("%w: usage id requires count_usage", ErrUnsupported)
	}
	switch s.Kind {
	case OpExec, OpStdio:
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("%w: %s operation requires a command", ErrUnsupported, s.Kind)
		}
	case OpPTY:
		if s.Cols < 0 || s.Rows < 0 {
			return fmt.Errorf("%w: pty size must not be negative", ErrUnsupported)
		}
	case OpSFTP:
	default:
		return fmt.Errorf("%w: unknown operation kind %q", ErrUnsupported, s.Kind)
	}
	return nil
}

// String returns a redacted description; session credentials are never
// included.
func (c StartupConfig) String() string {
	return fmt.Sprintf("runtime.StartupConfig{build:%s target:%s helper:%s session:<redacted>}", c.BuildInfo, c.Target.summary(), c.Helper.Command)
}

// GoString returns a redacted description for %#v.
func (c StartupConfig) GoString() string { return c.String() }

// String returns a redacted description; session credentials are never
// included.
func (r StartRequest) String() string {
	return fmt.Sprintf("runtime.StartRequest{build:%s target:%s helper:%s session:<redacted>}", r.BuildInfo, r.Target.summary(), r.Helper.Command)
}

// GoString returns a redacted description for %#v.
func (r StartRequest) GoString() string { return r.String() }

// summary renders non-secret target identity for diagnostics.
func (t Target) summary() string {
	return fmt.Sprintf("%s@%s#%s(%s)", t.AssetName, t.Server.Name, t.AssetID, t.Protocol)
}

// normalizeBaseURL trims whitespace and a trailing slash.
func normalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// normalize returns a copy with canonical server BaseURL.
func (t Target) normalize() Target {
	t.Server.BaseURL = normalizeBaseURL(t.Server.BaseURL)
	return t
}

// validate checks that a fully resolved target is usable. It does not require
// Server.Name (a config alias may be absent); at least one server anchor is
// required.
func (t Target) validate() error {
	t = t.normalize()
	if t.Server.ID == "" && t.Server.Name == "" && t.Server.BaseURL == "" {
		return errors.New("target server identity is empty")
	}
	if strings.TrimSpace(t.AssetName) == "" {
		return errors.New("target asset name is empty")
	}
	if strings.TrimSpace(t.AssetID) == "" {
		return errors.New("target asset id is empty")
	}
	if strings.TrimSpace(t.Account) == "" {
		return errors.New("target account is empty")
	}
	if strings.TrimSpace(t.Protocol) == "" {
		return errors.New("target protocol is empty")
	}
	return nil
}

// canonicalKey returns the full target key used for local endpoint routing and
// exact binding checks. Fields are length-prefixed so different targets cannot
// collide through delimiter ambiguity.
func (t Target) canonicalKey() string {
	t = t.normalize()
	var b strings.Builder
	writeKeyField := func(name, value string) {
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(value)))
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	writeKeyField("version", "2")
	writeKeyField("server.id", t.Server.ID)
	writeKeyField("server.base_url", t.Server.BaseURL)
	// The alias is part of the identity only when neither stable anchor is
	// available (a legacy config without an id and without a base URL).
	name := ""
	if t.Server.ID == "" && t.Server.BaseURL == "" {
		name = t.Server.Name
	}
	writeKeyField("server.name", name)
	writeKeyField("asset.name", t.AssetName)
	writeKeyField("asset.id", t.AssetID)
	writeKeyField("account", t.Account)
	writeKeyField("protocol", t.Protocol)
	return b.String()
}

// key returns the hex-encoded SHA-256 of the canonical target identity.
func (t Target) key() string {
	sum := sha256.Sum256([]byte(t.canonicalKey()))
	return hex.EncodeToString(sum[:])
}

// matchesServer reports whether a target server satisfies a lookup query.
// When both sides carry a stable ID, the ID (and any queried BaseURL) decides
// the match and the display alias is ignored. Otherwise the non-empty query
// BaseURL and Name must match.
func matchesServer(query, target ServerIdentity) bool {
	if query.ID != "" && target.ID != "" {
		if query.ID != target.ID {
			return false
		}
		if q := normalizeBaseURL(query.BaseURL); q != "" && q != normalizeBaseURL(target.BaseURL) {
			return false
		}
		return true
	}
	if q := normalizeBaseURL(query.BaseURL); q != "" && q != normalizeBaseURL(target.BaseURL) {
		return false
	}
	if query.Name != "" && query.Name != target.Name {
		return false
	}
	return true
}

// validate checks a lookup query.
func (q Query) validate() error {
	if q.Server.ID == "" && q.Server.Name == "" && normalizeBaseURL(q.Server.BaseURL) == "" {
		return errors.New("query server identity is empty")
	}
	if strings.TrimSpace(q.AssetName) == "" {
		return errors.New("query asset name is empty")
	}
	return nil
}

// matches reports whether a live owner satisfies the query.
func (q Query) matches(status Status) bool {
	if !matchesServer(q.Server, status.Target.Server) {
		return false
	}
	if q.AssetName != status.Target.AssetName {
		return false
	}
	if q.Account != "" && q.Account != status.Target.Account {
		return false
	}
	if q.Protocol != "" && q.Protocol != status.Target.Protocol {
		return false
	}
	return true
}

// validate checks daemon startup configuration.
func (c StartupConfig) validate() error {
	if c.ProtocolVersion != ProtocolVersion {
		return fmt.Errorf("%w: startup protocol version %d, expected %d", ErrIncompatible, c.ProtocolVersion, ProtocolVersion)
	}
	if err := c.BuildInfo.Validate(); err != nil {
		return fmt.Errorf("daemon build identity: %w", err)
	}
	target := c.Target.normalize()
	if target.Server.BaseURL == "" {
		target.Server.BaseURL = normalizeBaseURL(c.Session.BaseURL)
	}
	if err := target.validate(); err != nil {
		return err
	}
	if normalizeBaseURL(c.Session.BaseURL) != target.Server.BaseURL {
		return fmt.Errorf("%w: target server URL does not match session URL", ErrIdentityChanged)
	}
	if c.Session.BearerToken == "" || c.Session.SessionID == "" {
		return fmt.Errorf("%w: session state is incomplete", jumpserver.ErrSessionState)
	}
	if err := c.Helper.validate(); err != nil {
		return err
	}
	if c.IdleTimeout < 0 {
		return errors.New("idle timeout must not be negative")
	}
	return nil
}

// validate checks helper configuration before spawning or starting the helper.
func (h HelperConfig) validate() error {
	if strings.TrimSpace(h.Command) == "" {
		return errors.New("helper command is empty")
	}
	if err := h.BuildInfo.Validate(); err != nil {
		return fmt.Errorf("helper build identity: %w", err)
	}
	if h.Protocol <= 0 {
		return fmt.Errorf("helper protocol must be positive, got %d", h.Protocol)
	}
	for _, capName := range h.RequiredCapabilities {
		if strings.TrimSpace(capName) == "" {
			return errors.New("helper required capability is empty")
		}
	}
	return nil
}

// supports reports whether a capability list contains name.
func supports(capabilities []string, name string) bool {
	for _, c := range capabilities {
		if c == name {
			return true
		}
	}
	return false
}

// sortedCapabilities returns a sorted copy for stable status output.
func sortedCapabilities(capabilities []string) []string {
	out := append([]string(nil), capabilities...)
	sort.Strings(out)
	return out
}
