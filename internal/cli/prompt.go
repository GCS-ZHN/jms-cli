package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// prompter reads interactive answers from stdin and writes prompts to stderr,
// keeping stdout reserved for command output. Hidden answers use
// term.ReadPassword on a terminal so they are never echoed; stdin that is not
// a terminal is read directly (nothing echoes it either).
type prompter struct {
	in       io.Reader
	terminal *os.File
	errOut   io.Writer
}

// newPrompter builds a prompter for one invocation.
func newPrompter(deps Deps) *prompter {
	return &prompter{in: deps.Stdin, terminal: deps.StdinFile, errOut: deps.Stderr}
}

// isTerminal reports whether stdin is an interactive terminal.
func (p *prompter) isTerminal() bool {
	return p.terminal != nil && term.IsTerminal(int(p.terminal.Fd()))
}

// readLine reads one line from r without buffering ahead. Reading a byte at a
// time keeps any following input queued in the terminal for a subsequent
// hidden prompt, which reads the file descriptor directly. A trailing "\r" is
// dropped so CRLF input works.
func readLine(r io.Reader) (string, error) {
	var line []byte
	var buf [1]byte
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			switch buf[0] {
			case '\n':
				return string(line), nil
			case '\r':
				// Drop the CR of a CRLF pair.
			default:
				line = append(line, buf[0])
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) > 0 {
					return string(line), nil
				}
				return "", io.EOF
			}
			return "", err
		}
	}
}

// readVisible prints prompt and reads one visible line.
func (p *prompter) readVisible(prompt string) (string, error) {
	if _, err := io.WriteString(p.errOut, prompt); err != nil {
		return "", err
	}
	line, err := readLine(p.in)
	if err != nil {
		return "", err
	}
	if !p.isTerminal() {
		// Nothing echoed the user's newline on a pipe; keep the next prompt
		// on its own line.
		_, _ = io.WriteString(p.errOut, "\n")
	}
	return line, nil
}

// readSecret prints prompt and reads one hidden line. On a terminal the echo
// is disabled by term.ReadPassword; the newline term.ReadPassword swallows is
// written explicitly.
func (p *prompter) readSecret(prompt string) (string, error) {
	if _, err := io.WriteString(p.errOut, prompt); err != nil {
		return "", err
	}
	if p.isTerminal() {
		data, err := term.ReadPassword(int(p.terminal.Fd()))
		// ReadPassword restores the terminal state before returning, so the
		// newline can safely be emitted even on error.
		_, _ = io.WriteString(p.errOut, "\n")
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	line, err := readLine(p.in)
	if err != nil {
		return "", err
	}
	_, _ = io.WriteString(p.errOut, "\n")
	return line, nil
}

// promptFailed turns a read error into a clean message for a prompt field.
func promptFailed(field string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("could not read %s: input ended before all prompts were answered", field)
	}
	return fmt.Errorf("could not read %s: %w", field, err)
}

// mfaProvider returns the callback passed to jumpserver.Login so an
// MFA-protected account without a configured OTP secret can ask for a code.
// The message keeps "MFA"/"OTP"/"code" wording so failures are self-explaining,
// and the entered code is never logged.
func (p *prompter) mfaProvider() jumpserver.MFAProvider {
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line, err := p.readVisible("MFA verification code: ")
		if err != nil {
			return "", fmt.Errorf(
				"MFA verification code required: server requested MFA and no OTP secret is configured; configure an OTP secret or run interactively: %w",
				err)
		}
		code := strings.TrimSpace(line)
		if code == "" {
			return "", errors.New(
				"MFA verification code required: no code was entered; configure an OTP secret or run interactively")
		}
		return code, nil
	}
}
