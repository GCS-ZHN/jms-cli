// Package helper implements the asset-side jms serve helper core behind the
// tunnel RPC.
//
// A launcher starts the helper process through an SSH no-PTY shell and drives a
// version-first startup protocol over the helper's stdout and stdin:
//
//  1. The helper writes one announcement JSON line to stdout declaring its
//     tool version and revision (build identity), the RPC protocol version and
//     the capabilities it supports, plus its process ID. No token has been
//     requested or read at this point.
//  2. The helper writes the TokenPrompt line to stdout.
//  3. The launcher verifies the announcement (CheckAnnouncement) against its
//     own build and the capabilities it needs, and only then writes one token
//     line to the helper's stdin.
//  4. The helper validates the token, binds a loopback-only listener, and
//     writes one ready JSON line containing the real serve PID, the bound
//     loopback host and port, and the same identity and capabilities.
//
// All other helper diagnostics go to stderr. The helper never writes child
// output, tokens or secrets to its own stdout; child output travels only over
// RPC data frames. Shell banners printed before the helper starts are not part
// of the protocol; callers should skip lines that ParseAnnouncement/ParseReady
// reject with ErrNotStartupLine.
//
// The helper keeps watching stdin after the token: EOF (for example because
// the tunnel shell closed) triggers a graceful shutdown that cancels every
// active session, terminates its process group and closes the listener.
package helper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

const (
	// StartupProtocolVersion is the version of the stdout/stdin startup
	// handshake implemented by this build.
	StartupProtocolVersion = 1
	// TokenPrompt is the exact stdout line the helper prints when it is ready
	// to receive its one-line RPC token on stdin.
	TokenPrompt = "JMS_SERVE_TOKEN"
)

const maxStartupLineLen = 64 * 1024

var (
	// ErrNotStartupLine reports that a line is not a startup protocol line (for
	// example a shell banner or the token prompt). Callers scanning helper
	// output may skip such lines.
	ErrNotStartupLine = errors.New("helper: not a startup protocol line")
	// ErrStartupProtocol reports an incompatible startup protocol version or
	// inconsistent announcement/ready identity.
	ErrStartupProtocol = errors.New("helper: incompatible startup protocol")
	// ErrReady reports malformed or unsafe ready metadata.
	ErrReady = errors.New("helper: invalid ready metadata")
	// ErrCapability reports that the helper does not advertise a capability the
	// caller requires.
	ErrCapability = errors.New("helper: helper lacks required capability")
	// ErrListen reports a listen address that is not an explicit loopback
	// host:port.
	ErrListen = errors.New("helper: listen address must be loopback")
)

// Announcement is the first startup line the helper writes to stdout. It is
// emitted before the token prompt and before any token is read.
type Announcement struct {
	// Announce is always true for an announcement line.
	Announce bool `json:"announce"`
	// StartupProtocol is StartupProtocolVersion for this build.
	StartupProtocol int `json:"startup_protocol"`
	// RPCProtocol is the tunnel RPC protocol version the helper accepts.
	RPCProtocol int `json:"rpc_protocol"`
	// Build is the helper's tool version and source revision.
	Build buildinfo.Info `json:"build"`
	// Capabilities lists the data operations the helper supports.
	Capabilities []string `json:"capabilities"`
	// PID is the helper process ID.
	PID int `json:"pid"`
}

// Ready is the startup line the helper writes to stdout after it has accepted
// the token and bound its loopback listener.
type Ready struct {
	// Ready is always true for a ready line.
	Ready bool `json:"ready"`
	// StartupProtocol is StartupProtocolVersion for this build.
	StartupProtocol int `json:"startup_protocol"`
	// RPCProtocol is the tunnel RPC protocol version the helper accepts.
	RPCProtocol int `json:"rpc_protocol"`
	// Build repeats the announced tool version and source revision.
	Build buildinfo.Info `json:"build"`
	// Capabilities repeats the announced capabilities.
	Capabilities []string `json:"capabilities"`
	// Host is the loopback IP literal the listener is bound to.
	Host string `json:"host"`
	// Port is the actual listener TCP port.
	Port int `json:"port"`
	// PID is the real helper process ID, matching the announcement.
	PID int `json:"pid"`
}

// IsTokenPrompt reports whether line, ignoring surrounding whitespace and line
// endings, is exactly TokenPrompt.
func IsTokenPrompt(line []byte) bool {
	return strings.TrimSpace(string(line)) == TokenPrompt
}

// ParseAnnouncement parses one candidate announcement line. It returns an
// error matching ErrNotStartupLine for shell banners, the token prompt and any
// other non-announcement line, so scanners can skip such lines. Field
// consistency is checked by CheckAnnouncement.
func ParseAnnouncement(line []byte) (Announcement, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || len(trimmed) > maxStartupLineLen || trimmed[0] != '{' {
		return Announcement{}, fmt.Errorf("%w: not an announcement", ErrNotStartupLine)
	}
	var ann Announcement
	if err := json.Unmarshal(trimmed, &ann); err != nil {
		return Announcement{}, fmt.Errorf("%w: invalid announcement JSON", ErrNotStartupLine)
	}
	if !ann.Announce {
		return Announcement{}, fmt.Errorf("%w: JSON object is not an announcement", ErrNotStartupLine)
	}
	return ann, nil
}

// ParseReady parses one candidate ready line. It returns an error matching
// ErrNotStartupLine for shell banners and other non-ready lines; field
// consistency is checked by CheckReady.
func ParseReady(line []byte) (Ready, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || len(trimmed) > maxStartupLineLen || trimmed[0] != '{' {
		return Ready{}, fmt.Errorf("%w: not a ready line", ErrNotStartupLine)
	}
	var ready Ready
	if err := json.Unmarshal(trimmed, &ready); err != nil {
		return Ready{}, fmt.Errorf("%w: invalid ready JSON", ErrNotStartupLine)
	}
	if !ready.Ready {
		return Ready{}, fmt.Errorf("%w: JSON object is not a ready line", ErrNotStartupLine)
	}
	return ready, nil
}

// hasCapability reports whether caps contains name.
func hasCapability(caps []string, name string) bool {
	for _, c := range caps {
		if c == name {
			return true
		}
	}
	return false
}

// CheckAnnouncement validates the helper announcement against the client's own
// build and required capabilities. It MUST be called and must succeed before
// the client sends its RPC token.
//
// It requires the supported startup protocol, the exact RPC protocol version,
// an equal build identity (version and revision; expected must itself be
// verifiable via buildinfo.Info.Validate) and every capability named in
// required. Errors wrap ErrStartupProtocol, rpc.ErrIncompatibleProtocol,
// rpc.ErrBuildMismatch, ErrCapability or ErrReady as appropriate; none includes
// a token.
func CheckAnnouncement(ann Announcement, expected buildinfo.Info, required ...string) error {
	if !ann.Announce {
		return fmt.Errorf("%w: announcement flag is not set", ErrNotStartupLine)
	}
	if ann.StartupProtocol != StartupProtocolVersion {
		return fmt.Errorf("%w: helper startup protocol %d, client supports %d",
			ErrStartupProtocol, ann.StartupProtocol, StartupProtocolVersion)
	}
	if err := rpc.CheckProtocol(ann.RPCProtocol); err != nil {
		return err
	}
	if err := expected.Validate(); err != nil {
		return fmt.Errorf("%w: client build identity is not verifiable: %v", rpc.ErrBuildMismatch, err)
	}
	if !ann.Build.Equal(expected) {
		return fmt.Errorf("%w: helper build %q does not match client build %q",
			rpc.ErrBuildMismatch, ann.Build.String(), expected.String())
	}
	if ann.PID <= 0 {
		return fmt.Errorf("%w: announcement has no process ID", ErrReady)
	}
	for _, name := range required {
		if name == "" {
			continue
		}
		if !hasCapability(ann.Capabilities, name) {
			return fmt.Errorf("%w: %s", ErrCapability, name)
		}
	}
	return nil
}

// CheckReady validates the helper ready line against the announcement that was
// accepted before the token was sent and the client's own build. Call it
// before opening any RPC channel to ready.Host:ready.Port.
//
// It requires the same startup protocol, RPC protocol, build identity, PID and
// capability set as the announcement, plus a loopback IP literal host, a valid
// TCP port and the ready flag. Errors wrap ErrReady, ErrStartupProtocol,
// rpc.ErrIncompatibleProtocol or rpc.ErrBuildMismatch as appropriate.
func CheckReady(ready Ready, ann Announcement, expected buildinfo.Info) error {
	if err := CheckAnnouncement(ann, expected); err != nil {
		return err
	}
	if !ready.Ready {
		return fmt.Errorf("%w: ready flag is not set", ErrReady)
	}
	if ready.StartupProtocol != StartupProtocolVersion {
		return fmt.Errorf("%w: helper startup protocol %d, client supports %d",
			ErrStartupProtocol, ready.StartupProtocol, StartupProtocolVersion)
	}
	if err := rpc.CheckProtocol(ready.RPCProtocol); err != nil {
		return err
	}
	if ready.RPCProtocol != ann.RPCProtocol {
		return fmt.Errorf("%w: ready RPC protocol %d differs from announcement %d",
			ErrReady, ready.RPCProtocol, ann.RPCProtocol)
	}
	if !ready.Build.Equal(expected) {
		return fmt.Errorf("%w: ready build %q does not match client build %q",
			rpc.ErrBuildMismatch, ready.Build.String(), expected.String())
	}
	if ready.PID <= 0 || ready.PID != ann.PID {
		return fmt.Errorf("%w: ready process ID %d does not match announcement %d",
			ErrReady, ready.PID, ann.PID)
	}
	ip := net.ParseIP(ready.Host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%w: ready host is not a loopback IP literal", ErrReady)
	}
	if ready.Port < 1 || ready.Port > 65535 {
		return fmt.Errorf("%w: ready port is out of range", ErrReady)
	}
	if len(ready.Capabilities) != len(ann.Capabilities) {
		return fmt.Errorf("%w: ready capabilities differ from the announcement", ErrReady)
	}
	for _, name := range ann.Capabilities {
		if !hasCapability(ready.Capabilities, name) {
			return fmt.Errorf("%w: ready capabilities differ from the announcement", ErrReady)
		}
	}
	return nil
}
