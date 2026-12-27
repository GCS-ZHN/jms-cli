package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Sentinel errors. Every error returned by this package wraps at least one of
// them (or a context error) so callers can classify failures without matching
// message text. A single error may wrap several sentinels, for example a
// failed remote md5sum wraps both ErrRemoteCommand and ErrVerify.
var (
	// ErrInvalidSpec reports a transfer spec that cannot be parsed.
	ErrInvalidSpec = errors.New("transfer: invalid transfer spec")
	// ErrInvalidOption reports an invalid or unsupported transfer option.
	ErrInvalidOption = errors.New("transfer: invalid option")
	// ErrUnsupported reports a valid operation that this package does not
	// implement yet (for example remote-to-remote relay).
	ErrUnsupported = errors.New("transfer: unsupported operation")
	// ErrNotFound reports a missing local or remote source/destination path.
	ErrNotFound = errors.New("transfer: path not found")
	// ErrLocalIO reports a local filesystem failure.
	ErrLocalIO = errors.New("transfer: local I/O failed")
	// ErrSFTP reports an SFTP channel, protocol or filesystem failure.
	ErrSFTP = errors.New("transfer: SFTP failed")
	// ErrSSH reports failure to establish the SSH connection to the remote
	// endpoint.
	ErrSSH = errors.New("transfer: SSH connection failed")
	// ErrRemoteCommand reports failure to execute a remote command (md5sum,
	// dd, cat, stat, rm) or a non-zero exit with unusable output.
	ErrRemoteCommand = errors.New("transfer: remote command failed")
	// ErrVerify reports a post-transfer verification or merge failure.
	ErrVerify = errors.New("transfer: verification failed")
)

// LocalIOError describes one failed local filesystem operation.
type LocalIOError struct {
	Op   string
	Path string
	Err  error
}

// Error implements error.
func (e *LocalIOError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("transfer: local %s of %s failed: %v", e.Op, e.Path, e.Err)
	}
	return fmt.Sprintf("transfer: local %s failed: %v", e.Op, e.Err)
}

// Unwrap exposes the underlying filesystem error.
func (e *LocalIOError) Unwrap() error { return e.Err }

// Is classifies the error as ErrLocalIO, and as ErrNotFound when the
// underlying filesystem error is os.ErrNotExist.
func (e *LocalIOError) Is(target error) bool {
	if target == ErrLocalIO {
		return true
	}
	return target == ErrNotFound && errors.Is(e.Err, os.ErrNotExist)
}

// SFTPError describes one failed SFTP operation.
type SFTPError struct {
	Op   string
	Path string
	Err  error
}

// Error implements error.
func (e *SFTPError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("transfer: SFTP %s of %s failed: %v", e.Op, e.Path, e.Err)
	}
	return fmt.Sprintf("transfer: SFTP %s failed: %v", e.Op, e.Err)
}

// Unwrap exposes the underlying SFTP error.
func (e *SFTPError) Unwrap() error { return e.Err }

// Is classifies the error as ErrSFTP, and as ErrNotFound when the underlying
// SFTP error is os.ErrNotExist.
func (e *SFTPError) Is(target error) bool {
	if target == ErrSFTP {
		return true
	}
	return target == ErrNotFound && errors.Is(e.Err, os.ErrNotExist)
}

// NotFoundError reports a missing local or remote path. Remote misses also
// classify as ErrSFTP and local misses as ErrLocalIO.
type NotFoundError struct {
	Path   string
	Remote bool
	Err    error
	// Label optionally overrides the default noun in Error() ("remote path"
	// for remote misses, "local path" for local ones). Relay uses
	// "Source path" to match Python's "Source path not found" message.
	Label string
}

// Error implements error.
func (e *NotFoundError) Error() string {
	label := e.Label
	if label == "" {
		if e.Remote {
			label = "remote path"
		} else {
			label = "local path"
		}
	}
	return fmt.Sprintf("transfer: %s not found: %s", label, e.Path)
}

// Unwrap exposes the underlying error when one is known.
func (e *NotFoundError) Unwrap() error { return e.Err }

// Is classifies the error as ErrNotFound plus ErrSFTP or ErrLocalIO.
func (e *NotFoundError) Is(target error) bool {
	if target == ErrNotFound {
		return true
	}
	if e.Remote {
		return target == ErrSFTP
	}
	return target == ErrLocalIO
}

// RemoteCommandError describes a failed remote command execution. Stdout and
// Stderr are bounded snapshots captured for diagnostics; they contain remote
// command output, never credentials.
type RemoteCommandError struct {
	Op       string
	Command  string
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	Err      error
}

// Error implements error. Command strings are omitted to keep messages short;
// output snippets are bounded.
func (e *RemoteCommandError) Error() string {
	var b strings.Builder
	b.WriteString("transfer: remote command")
	if e.Op != "" {
		b.WriteString(" (")
		b.WriteString(e.Op)
		b.WriteString(")")
	}
	b.WriteString(" failed")
	if e.ExitCode != 0 {
		fmt.Fprintf(&b, " with exit status %d", e.ExitCode)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	if detail := commandDetail(e.Stdout, e.Stderr); detail != "" {
		b.WriteString(": ")
		b.WriteString(detail)
	}
	return b.String()
}

// Unwrap exposes the underlying cause (often a context error).
func (e *RemoteCommandError) Unwrap() error { return e.Err }

// Is classifies the error as ErrRemoteCommand.
func (e *RemoteCommandError) Is(target error) bool { return target == ErrRemoteCommand }

// MergeError describes a failed part-file merge. It classifies as both
// ErrRemoteCommand (the merge is a remote shell command) and ErrVerify (the
// assembled destination could not be validated).
type MergeError struct {
	Target string
	Detail string
	Err    error
}

// Error implements error.
func (e *MergeError) Error() string {
	if strings.HasPrefix(e.Detail, "transfer:") {
		return e.Detail
	}
	return "transfer: " + e.Detail
}

// Unwrap exposes the underlying command/context error.
func (e *MergeError) Unwrap() error { return e.Err }

// Is classifies the error as ErrRemoteCommand and ErrVerify.
func (e *MergeError) Is(target error) bool {
	return target == ErrRemoteCommand || target == ErrVerify
}

// VerificationError describes a post-transfer verification failure: an md5
// mismatch that could not be attributed to a chunk, retries that were
// exhausted, or a hasher failure. It classifies as ErrVerify and unwraps to
// the underlying cause (for example a *RemoteCommandError, *LocalIOError or
// context error) so callers can classify both levels.
type VerificationError struct {
	Reason string
	Err    error
}

// Error implements error.
func (e *VerificationError) Error() string {
	if e.Err != nil {
		if e.Reason != "" {
			return "transfer: verification failed: " + e.Reason + ": " + e.Err.Error()
		}
		return "transfer: verification failed: " + e.Err.Error()
	}
	return "transfer: verification failed: " + e.Reason
}

// Unwrap exposes the underlying cause.
func (e *VerificationError) Unwrap() error { return e.Err }

// Is classifies the error as ErrVerify.
func (e *VerificationError) Is(target error) bool { return target == ErrVerify }

func commandDetail(stdout, stderr []byte) string {
	text := strings.TrimSpace(string(stderr))
	if text == "" {
		text = strings.TrimSpace(string(stdout))
	}
	if text == "" {
		return ""
	}
	return truncateString(text, 300)
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}

func orQuestion(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func specErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSpec, fmt.Sprintf(format, args...))
}

func optionErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidOption, fmt.Sprintf(format, args...))
}

func verifyErrorf(format string, args ...any) error {
	return &VerificationError{Reason: fmt.Sprintf(format, args...)}
}

func verificationError(reason string, err error) error {
	return &VerificationError{Reason: reason, Err: err}
}

func wrapLocalError(op, path string, err error) error {
	if err == nil {
		return nil
	}
	var existing *LocalIOError
	if errors.As(err, &existing) {
		return err
	}
	return &LocalIOError{Op: op, Path: path, Err: err}
}

func wrapSFTPError(op, path string, err error) error {
	if err == nil {
		return nil
	}
	var existing *SFTPError
	if errors.As(err, &existing) {
		return err
	}
	return &SFTPError{Op: op, Path: path, Err: err}
}

func wrapSSHError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrSSH) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrSSH, err)
}

// wrapWithContext attaches the transfer context's cancellation cause to an
// error observed after that context ended, so callers can rely on
// errors.Is(err, context.Canceled|context.DeadlineExceeded).
func wrapWithContext(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%w: %w", ctxErr, err)
	}
	return err
}
