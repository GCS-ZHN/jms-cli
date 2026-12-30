package rpc

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// ProtocolVersion is the tunnel RPC wire protocol implemented by this build.
//
// Version 1 was the historical Python token-first protocol. Version 2 added
// the stdio/sftp operations and stdin half-close. Version 3 adds a helper-side
// TCP operation with directional half-close (STDOUT_EOF) so an asset-side TCP
// connection does not depend on KoKo preserving SSH channel half-close.
// Implementations of different protocol versions do not interoperate.
const ProtocolVersion = 3

// Token bounds. The helper generates a 256-bit random token encoded as hex;
// short tokens are rejected so a caller cannot accidentally use a guessable
// value.
const (
	// MinTokenLength is the shortest accepted RPC token, in characters.
	MinTokenLength = 16
	// MaxTokenLength is the longest accepted RPC token, in characters.
	MaxTokenLength = 512
)

// Operation names carried in the HELLO metadata "op" field.
const (
	OpExec     = "exec"
	OpPTY      = "pty"
	OpStdio    = "stdio"
	OpSFTP     = "sftp"
	OpTCP      = "tcp"
	OpPing     = "ping"
	OpShutdown = "shutdown"
)

// Capability names advertised by the helper startup announcement and RPC ACK.
// They correspond one-to-one with the data operations.
const (
	CapExec  = "exec"
	CapPTY   = "pty"
	CapStdio = "stdio"
	CapSFTP  = "sftp"
	CapTCP   = "tcp"
)

// Stable ERROR frame codes. Messages are human-readable and never carry the
// token, command input or command output.
const (
	ErrorCodeAuth            = "auth_failed"
	ErrorCodeProtocol        = "protocol_mismatch"
	ErrorCodeBadRequest      = "bad_request"
	ErrorCodeUnknownOp       = "unknown_operation"
	ErrorCodeExecFailed      = "exec_failed"
	ErrorCodePTYFailed       = "pty_failed"
	ErrorCodeSFTPUnavailable = "sftp_unavailable"
	ErrorCodeTCPFailed       = "tcp_failed"
	ErrorCodeStdinOverflow   = "stdin_overflow"
	ErrorCodeInternal        = "internal"
)

// Defaults and bounds for pty sessions.
const (
	// DefaultTerm is used when a pty request omits TERM.
	DefaultTerm = "xterm-256color"
	// DefaultCols and DefaultRows are used when a pty request omits a size.
	DefaultCols = 80
	DefaultRows = 24
	// MaxDimension is the largest accepted terminal width or height.
	MaxDimension = 65535
	// MaxTermLength is the largest accepted TERM value.
	MaxTermLength = 64
	// MaxEnvValueLen is the largest accepted value of one allowlisted pty
	// environment variable.
	MaxEnvValueLen   = 1024
	maxPTYEnvEntries = 16
)

var (
	// ErrProtocol reports a malformed or unexpected frame or metadata object.
	ErrProtocol = errors.New("rpc: protocol error")
	// ErrFrameTooLarge reports a frame payload above MaxFramePayload.
	ErrFrameTooLarge = errors.New("rpc: frame payload exceeds limit")
	// ErrAuth reports a rejected RPC token.
	ErrAuth = errors.New("rpc: authentication failed")
	// ErrIncompatibleProtocol reports a protocol version mismatch.
	ErrIncompatibleProtocol = errors.New("rpc: incompatible RPC protocol")
	// ErrBuildMismatch reports that the helper's build identity does not
	// equal the build identity the client requires.
	ErrBuildMismatch = errors.New("rpc: helper build does not match")
	// ErrStreamClosed reports that the stream ended before the operation
	// produced an EXIT or ERROR frame.
	ErrStreamClosed = errors.New("rpc: stream closed before the operation completed")
	// ErrSessionClosed reports use of a session after it ended or was closed,
	// or a Wait that ended because Close released the stream before EXIT
	// arrived.
	ErrSessionClosed = errors.New("rpc: session closed")
	// ErrClientUsed reports a second operation on a single-use Client.
	ErrClientUsed = errors.New("rpc: client already used for an operation")
	// ErrInvalidRequest reports a locally rejected request (for example an
	// empty command or a disallowed pty environment variable).
	ErrInvalidRequest = errors.New("rpc: invalid request")
	// ErrHandshake reports a client handshake that timed out or ended before
	// an ACK or ERROR arrived.
	ErrHandshake = errors.New("rpc: handshake failed")
	// ErrUnsupportedPlatform reports an operation unavailable on this OS.
	ErrUnsupportedPlatform = errors.New("rpc: operation is not supported on this platform")
	// ErrSFTPUnavailable reports that no trusted sftp-server path is usable.
	ErrSFTPUnavailable = errors.New("rpc: no trusted sftp-server available")
	// ErrStdinClosed reports that the remote process closed its stdin while a
	// flow-controlled stdin write was pending.
	ErrStdinClosed = errors.New("rpc: stdin closed by remote process")
)

// ServerError is an ERROR frame sent by the helper. Code is one of the
// ErrorCode* constants; Message is a non-secret diagnostic. The helper never
// puts the RPC token, command text, stdin or output into either field.
type ServerError struct {
	Code    string
	Message string
}

// Error implements error.
func (e *ServerError) Error() string {
	if e == nil {
		return "rpc: helper error"
	}
	if e.Message == "" {
		return "rpc: helper error (" + e.Code + ")"
	}
	return "rpc: helper error (" + e.Code + "): " + e.Message
}

// Is lets callers match stable sentinels with errors.Is: auth_failed maps to
// ErrAuth, protocol_mismatch to ErrIncompatibleProtocol, sftp_unavailable to
// ErrSFTPUnavailable and bad_request to ErrInvalidRequest.
func (e *ServerError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case ErrorCodeAuth:
		return target == ErrAuth
	case ErrorCodeProtocol:
		return target == ErrIncompatibleProtocol
	case ErrorCodeSFTPUnavailable:
		return target == ErrSFTPUnavailable
	case ErrorCodeBadRequest:
		return target == ErrInvalidRequest
	}
	return false
}

// CheckProtocol reports whether version is the RPC protocol implemented by
// this build.
func CheckProtocol(version int) error {
	if version != ProtocolVersion {
		return fmt.Errorf("%w: protocol %d is not supported (this build implements %d)",
			ErrIncompatibleProtocol, version, ProtocolVersion)
	}
	return nil
}

// Capabilities returns the data operations this build supports, in stable
// order. The helper advertises this list before it receives its token.
func Capabilities() []string {
	return []string{CapExec, CapPTY, CapStdio, CapSFTP, CapTCP}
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

// ExitStatus describes how a remote process ended. Code is the shell-style
// exit status in 0..255; when the process was terminated by a signal, Code is
// 128+Signal and Signal is the signal number. A normal exit has Signal 0.
type ExitStatus struct {
	Code   int `json:"code"`
	Signal int `json:"signal"`
}

// ExecRequest asks the helper to run one command v1-style: through the user's
// login shell (-lc when LoginShell is true, -c otherwise) with stdin connected
// to /dev/null and separate stdout/stderr streams.
type ExecRequest struct {
	// Command is the shell command text. It must not be blank.
	Command string
	// LoginShell selects shell -lc (true) or shell -c (false). The zero
	// value is non-login; callers that want the historical v1 default must
	// set it to true.
	LoginShell bool
}

// PTYRequest asks the helper to start an interactive login shell on a real
// pseudo-terminal.
type PTYRequest struct {
	// Term is the terminal type exported as TERM. Empty selects
	// DefaultTerm.
	Term string
	// Cols and Rows are the initial terminal size. Zero selects the
	// defaults (80x24); values outside 1..65535 are rejected.
	Cols int
	Rows int
	// Env carries per-session allowlisted terminal environment variables.
	// TERM must be set through Term, not Env. A key that is present with an
	// empty value is exported as KEY= (presence is preserved); an absent key
	// stays unset even if the helper inherited it. See TerminalEnvKeys.
	Env map[string]string
}

// StdioRequest asks the helper to run one command for ssh-pipe: full-duplex
// stdin with half-close, separate stdout/stderr and shell -c semantics.
type StdioRequest struct {
	// Command is the shell command text. It must not be blank.
	Command string
	// LoginShell selects shell -lc (true) or shell -c (false). The zero
	// value is non-login, matching how sshd runs an SSH exec request and what
	// rsync/scp expect on stdout.
	LoginShell bool
}

// TCPRequest asks the helper to connect to a TCP target from the asset and
// bridge arbitrary bytes over the RPC stream. Host is resolved on the asset;
// an empty or malformed target is rejected. This operation does not use a
// shell.
type TCPRequest struct {
	Host string
	Port int
}

func validateTCPRequest(req TCPRequest) error {
	host := req.Host
	if host == "" || len(host) > 253 || strings.TrimSpace(host) != host {
		return fmt.Errorf("%w: target host is invalid", ErrInvalidRequest)
	}
	for _, r := range host {
		if r <= 0x20 || r == 0x7f || r == '[' || r == ']' || r == '/' || r == '\\' {
			return fmt.Errorf("%w: target host is invalid", ErrInvalidRequest)
		}
	}
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return fmt.Errorf("%w: target host is not a valid IPv6 address", ErrInvalidRequest)
	}
	if req.Port < 1 || req.Port > 65535 {
		return fmt.Errorf("%w: target port is out of range", ErrInvalidRequest)
	}
	return nil
}

// terminalEnvKeys is the fixed pty terminal-environment allowlist, excluding
// TERM which travels in PTYRequest.Term. Only these names can reach a pty
// child; values are limited to MaxEnvValueLen bytes without NUL/CR/LF.
var terminalEnvKeys = [...]string{
	"COLORTERM",
	"TERM_PROGRAM",
	"TERM_PROGRAM_VERSION",
	"COLORFGBG",
	"NO_COLOR",
	"FORCE_COLOR",
	"CLICOLOR",
	"CLICOLOR_FORCE",
}

// TerminalEnvKeys returns the pty environment variable names (always
// uppercase) that a session may set, excluding TERM. The returned slice is a
// copy and may be modified by the caller.
func TerminalEnvKeys() []string {
	keys := make([]string, len(terminalEnvKeys))
	copy(keys, terminalEnvKeys[:])
	return keys
}

// isTerminalEnvKey reports whether key is in the pty terminal-environment
// allowlist.
func isTerminalEnvKey(key string) bool {
	for _, allowed := range terminalEnvKeys {
		if key == allowed {
			return true
		}
	}
	return false
}

// validateEnvValue checks one environment value. An empty value is valid and
// means "present but empty"; absence is represented by not having the key at
// all. Control characters that could split environment entries or terminal
// lines are rejected.
func validateEnvValue(value string) error {
	if len(value) > MaxEnvValueLen {
		return fmt.Errorf("%w: terminal environment value is too long", ErrInvalidRequest)
	}
	if strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("%w: terminal environment value contains a forbidden character", ErrInvalidRequest)
	}
	return nil
}

// CollectTerminalEnv extracts the allowlisted terminal variables from an
// environment slice in os.Environ format. It preserves the distinction between
// an absent variable and one that is present with an empty value. Invalid
// values are omitted rather than returned; callers that need strict validation
// can send the result through PTYRequest and will get an error for anything
// invalid.
func CollectTerminalEnv(environ []string) map[string]string {
	var out map[string]string
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !isTerminalEnvKey(key) {
			continue
		}
		if validateEnvValue(value) != nil {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[key] = value
	}
	return out
}

// validateTerm checks a TERM value: non-empty, visibly printable ASCII and no
// "=" so it cannot smuggle another environment assignment.
func validateTerm(term string) error {
	if term == "" {
		return fmt.Errorf("%w: TERM is empty", ErrInvalidRequest)
	}
	if len(term) > MaxTermLength {
		return fmt.Errorf("%w: TERM is too long", ErrInvalidRequest)
	}
	for i := 0; i < len(term); i++ {
		c := term[i]
		if c < 0x21 || c > 0x7e || c == '=' {
			return fmt.Errorf("%w: TERM contains an invalid character", ErrInvalidRequest)
		}
	}
	return nil
}

// normalizePTYRequest validates req and fills defaults. Both the client and
// the helper apply it, so malformed requests are rejected on both sides and
// the wire always carries an explicit term and size.
func normalizePTYRequest(req PTYRequest) (PTYRequest, error) {
	term := req.Term
	if term == "" {
		term = DefaultTerm
	}
	if err := validateTerm(term); err != nil {
		return PTYRequest{}, err
	}
	cols, rows := req.Cols, req.Rows
	if cols == 0 {
		cols = DefaultCols
	}
	if rows == 0 {
		rows = DefaultRows
	}
	if cols < 1 || cols > MaxDimension || rows < 1 || rows > MaxDimension {
		return PTYRequest{}, fmt.Errorf("%w: terminal size must be between 1 and %d", ErrInvalidRequest, MaxDimension)
	}
	var env map[string]string
	if len(req.Env) > maxPTYEnvEntries {
		return PTYRequest{}, fmt.Errorf("%w: too many terminal environment variables", ErrInvalidRequest)
	}
	for key, value := range req.Env {
		if key == "TERM" {
			return PTYRequest{}, fmt.Errorf("%w: TERM must be set through the term field", ErrInvalidRequest)
		}
		if !isTerminalEnvKey(key) {
			return PTYRequest{}, fmt.Errorf("%w: terminal environment contains a variable outside the pty allowlist", ErrInvalidRequest)
		}
		if err := validateEnvValue(value); err != nil {
			return PTYRequest{}, err
		}
		if env == nil {
			env = make(map[string]string, len(req.Env))
		}
		env[key] = value
	}
	return PTYRequest{Term: term, Cols: cols, Rows: rows, Env: env}, nil
}

// validateCommand checks a command string for exec/stdio. The original text is
// passed to the shell unchanged; only blank commands and NUL bytes are
// rejected.
func validateCommand(command string) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("%w: command is empty", ErrInvalidRequest)
	}
	if strings.IndexByte(command, 0) >= 0 {
		return fmt.Errorf("%w: command contains a NUL byte", ErrInvalidRequest)
	}
	return nil
}

// buildPTYEnv constructs the child environment for a pty session. It removes
// TERM and every allowlisted terminal variable from base so inherited values
// never leak into the session, then applies term and extra. A key in extra
// with an empty value is exported as KEY=; an absent key stays unset.
func buildPTYEnv(base []string, term string, extra map[string]string) []string {
	env := make([]string, 0, len(base)+len(extra)+1)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (key == "TERM" || isTerminalEnvKey(key)) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "TERM="+term)
	if len(extra) == 0 {
		return env
	}
	keys := make([]string, 0, len(extra))
	for key := range extra {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+extra[key])
	}
	return env
}

// resizeMetadata is the JSON payload of a RESIZE frame. Width is columns and
// Height is rows.
type resizeMetadata struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// stdinWindowMetadata is the JSON payload of a STDIN_WINDOW frame. Bytes is
// additional stdin byte credit granted by the helper after it writes bytes to
// the remote process.
type stdinWindowMetadata struct {
	Bytes int `json:"bytes"`
}

// normalizeResize validates a resize request. Zero dimensions select the
// defaults so a partial metadata object is harmless; negative or oversized
// values are rejected.
func normalizeResize(cols, rows int) (int, int, error) {
	if cols == 0 {
		cols = DefaultCols
	}
	if rows == 0 {
		rows = DefaultRows
	}
	if cols < 1 || cols > MaxDimension || rows < 1 || rows > MaxDimension {
		return 0, 0, fmt.Errorf("%w: terminal size must be between 1 and %d", ErrInvalidRequest, MaxDimension)
	}
	return cols, rows, nil
}

// ackMetadata is the JSON payload of an ACK frame. The helper sends it only
// after the operation has been started (or for ping/shutdown, accepted), so an
// ACK is a commitment that the operation is running.
type ackMetadata struct {
	Protocol     int            `json:"protocol"`
	Build        buildinfo.Info `json:"build"`
	Capabilities []string       `json:"capabilities"`
	// StdinWindow is the initial stdin byte credit for a flow-controlled
	// operation. Zero means the client did not opt in, or the helper does not
	// implement flow control, and the legacy no-credit behavior applies.
	StdinWindow int `json:"stdin_window,omitempty"`
}

// helloMetadata is the JSON payload of a HELLO frame.
type helloMetadata struct {
	Protocol   int               `json:"protocol"`
	Token      string            `json:"token"`
	Op         string            `json:"op"`
	Command    string            `json:"command,omitempty"`
	LoginShell *bool             `json:"login_shell,omitempty"`
	Term       string            `json:"term,omitempty"`
	Width      int               `json:"width,omitempty"`
	Height     int               `json:"height,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TargetHost string            `json:"target_host,omitempty"`
	TargetPort int               `json:"target_port,omitempty"`
	// StdinFlowControl requests byte-credit flow control for an operation
	// with stdin. Helpers that support it include stdin_window in ACK and
	// send STDIN_WINDOW frames; old helpers ignore the field.
	StdinFlowControl bool `json:"stdin_flow_control,omitempty"`
}

// errorMetadata is the JSON payload of an ERROR frame.
type errorMetadata struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// exitMetadata is the JSON payload of an EXIT frame. Pointers distinguish a
// missing field from a zero value; the helper always sends both.
type exitMetadata struct {
	Code   *int `json:"code"`
	Signal *int `json:"signal"`
}

const maxErrorMessageLen = 4096

// encodeMetadata marshals v as compact JSON metadata.
func encodeMetadata(v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: encode metadata: %v", ErrProtocol, err)
	}
	if len(payload) > MaxFramePayload {
		return nil, fmt.Errorf("%w: metadata is too large", ErrFrameTooLarge)
	}
	return payload, nil
}

// decodeJSONObject requires payload to be a JSON object and unmarshals it into
// out. Arrays, scalars, null, trailing data and malformed JSON are rejected
// with ErrProtocol; the error never echoes payload bytes.
func decodeJSONObject(payload []byte, out any) error {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: metadata must be a JSON object", ErrProtocol)
	}
	if err := json.Unmarshal(trimmed, out); err != nil {
		return fmt.Errorf("%w: invalid metadata", ErrProtocol)
	}
	return nil
}

// encodeExit validates and encodes an exit status.
func encodeExit(status ExitStatus) ([]byte, error) {
	if status.Code < 0 || status.Code > 255 || status.Signal < 0 || status.Signal > 127 {
		return nil, fmt.Errorf("%w: invalid exit status", ErrProtocol)
	}
	code, signal := status.Code, status.Signal
	return encodeMetadata(exitMetadata{Code: &code, Signal: &signal})
}

// decodeExit decodes an EXIT frame payload and enforces the invariant that a
// signalled process reports Code = 128+Signal.
func decodeExit(payload []byte) (ExitStatus, error) {
	var meta exitMetadata
	if err := decodeJSONObject(payload, &meta); err != nil {
		return ExitStatus{}, err
	}
	if meta.Code == nil {
		return ExitStatus{}, fmt.Errorf("%w: exit metadata has no code", ErrProtocol)
	}
	code := *meta.Code
	signal := 0
	if meta.Signal != nil {
		signal = *meta.Signal
	}
	if code < 0 || code > 255 || signal < 0 || signal > 127 {
		return ExitStatus{}, fmt.Errorf("%w: exit metadata is out of range", ErrProtocol)
	}
	if signal != 0 && code != 128+signal {
		return ExitStatus{}, fmt.Errorf("%w: exit metadata has inconsistent code and signal", ErrProtocol)
	}
	return ExitStatus{Code: code, Signal: signal}, nil
}

// serverErrorFromPayload decodes an ERROR frame. Error messages are capped so a
// misbehaving peer cannot force unbounded diagnostic memory.
func serverErrorFromPayload(payload []byte) error {
	var meta errorMetadata
	if err := decodeJSONObject(payload, &meta); err != nil {
		return err
	}
	if meta.Code == "" || len(meta.Code) > 64 {
		return fmt.Errorf("%w: error metadata has an invalid code", ErrProtocol)
	}
	for i := 0; i < len(meta.Code); i++ {
		c := meta.Code[i]
		if c < 0x21 || c > 0x7e {
			return fmt.Errorf("%w: error metadata has an invalid code", ErrProtocol)
		}
	}
	message := meta.Message
	if len(message) > maxErrorMessageLen {
		message = message[:maxErrorMessageLen]
	}
	return &ServerError{Code: meta.Code, Message: message}
}

// encodeServerError encodes an ERROR frame payload.
func encodeServerError(code, message string) ([]byte, error) {
	if len(message) > maxErrorMessageLen {
		message = message[:maxErrorMessageLen]
	}
	return encodeMetadata(errorMetadata{Code: code, Message: message})
}

// tokenMatches compares the supplied token with the expected one in constant
// time. Empty tokens never match.
func tokenMatches(supplied, expected string) bool {
	if supplied == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(supplied), []byte(expected)) == 1
}

// validTokenLength reports whether s has an acceptable token length and no
// whitespace or control characters.
func validTokenLength(s string) bool {
	if len(s) < MinTokenLength || len(s) > MaxTokenLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}
