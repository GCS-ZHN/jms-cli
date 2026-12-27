package ws

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

func TestNewMarkerUniqueAndShellSafe(t *testing.T) {
	seen := make(map[string]struct{}, 256)
	for i := 0; i < 256; i++ {
		marker := newMarker()
		if !strings.HasPrefix(marker, "__JMSDONE_") || !strings.HasSuffix(marker, "__") {
			t.Fatalf("marker %q does not keep the __JMSDONE_...__ shape", marker)
		}
		body := strings.TrimSuffix(strings.TrimPrefix(marker, "__JMSDONE_"), "__")
		if body == "" {
			t.Fatalf("marker %q has an empty random body", marker)
		}
		for _, r := range body {
			switch {
			case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r == '_':
			default:
				t.Fatalf("marker %q contains shell-unsafe character %q", marker, r)
			}
		}
		if _, dup := seen[marker]; dup {
			t.Fatalf("duplicate marker %q after %d draws", marker, i)
		}
		seen[marker] = struct{}{}
	}
}

func TestStripANSI(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"color CSI", "\x1b[31mred\x1b[0m", "red"},
		{"multi-param CSI", "\x1b[1;32mgreen\x1b[0m", "green"},
		{"OSC title", "\x1b]0;window title\x07text", "text"},
		{"backspace overstrike", "ab\x08c", "ab"},
		{"clear screen", "\x1b[2J\x1b[Hcleared", "cleared"},
		{"plain", "plain text", "plain text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripANSI(tc.in); got != tc.want {
				t.Fatalf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDecodeUTF8ReplaceMatchesPython(t *testing.T) {
	// Expected values were produced with CPython's
	// bytes.decode("utf-8", errors="replace") (maximal-subpart replacement).
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"valid ascii and multibyte", []byte("ok héllo 😀"), "ok héllo 😀"},
		{"lone invalid byte", []byte{0xff}, "\uFFFD"},
		{"truncated three-byte prefix", []byte{0xe4, 0xb8}, "\uFFFD"},
		{"truncated prefix plus ascii", []byte{0xe4, 0xb8, 'A'}, "\uFFFDA"},
		{"surrogate bytes", []byte{0xed, 0xa0, 0x80}, "\uFFFD\uFFFD\uFFFD"},
		{"overlong two-byte", []byte{0xc0, 0xaf}, "\uFFFD\uFFFD"},
		{"overlong three-byte", []byte{0xe0, 0x80, 0xaf}, "\uFFFD\uFFFD\uFFFD"},
		{"truncated four-byte", []byte{0xf0, 0x9f, 0x92}, "\uFFFD"},
		{"out of range four-byte", []byte{0xf4, 0x90, 0x80, 0x80}, "\uFFFD\uFFFD\uFFFD\uFFFD"},
		{"valid replacement char", []byte("\uFFFD"), "\uFFFD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeUTF8Replace(tc.in); got != tc.want {
				t.Fatalf("decodeUTF8Replace(%x) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCleanOutputNormalizesLineEndingsAndANSI(t *testing.T) {
	raw := []byte("\x1b[32mline1\x1b[0m\r\nline2\rline3\x1b]0;t\x07\n")
	want := "line1\nline2\nline3\n"
	if got := cleanOutput(raw); got != want {
		t.Fatalf("cleanOutput = %q, want %q", got, want)
	}
}

func TestParseCompletionAndOutput(t *testing.T) {
	const marker = "__JMSDONE_abcdef0123456789__"
	echo := "whoami; __rc=$?; echo " + marker + "; echo __JMSRC:${__rc}__\r\n"

	t.Run("success extracts between markers and parses rc", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + "gcszhn\r\n" + marker + "\r\n__JMSRC:0__\r\nuser@host:~$ "))
		rc, out, ok, err := parseCompletion(clean, marker)
		if err != nil || !ok || rc != 0 || out != "gcszhn" {
			t.Fatalf("parseCompletion = (%d, %q, %v, %v), want (0, gcszhn, true, nil)", rc, out, ok, err)
		}
	})

	t.Run("empty output", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + marker + "\r\n__JMSRC:3__\r\n"))
		rc, out, ok, err := parseCompletion(clean, marker)
		if err != nil || !ok || rc != 3 || out != "" {
			t.Fatalf("parseCompletion = (%d, %q, %v, %v), want (3, \"\", true, nil)", rc, out, ok, err)
		}
	})

	t.Run("missing rc after second marker keeps waiting", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + "partial\r\n" + marker + "\r\n"))
		_, out, ok, err := parseCompletion(clean, marker)
		if err != nil || ok || out != "partial" {
			t.Fatalf("parseCompletion = (%q, %v, %v), want partial output and incomplete", out, ok, err)
		}
		if got := parseOutput(clean, marker); got != "partial" {
			t.Fatalf("parseOutput = %q, want partial", got)
		}
	})

	t.Run("non-numeric rc is not a completion", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + "partial\r\n" + marker + "\r\n__JMSRC:abc__\r\n"))
		_, out, ok, err := parseCompletion(clean, marker)
		if err != nil || ok || out != "partial" {
			t.Fatalf("parseCompletion = (%q, %v, %v), want incomplete with partial output", out, ok, err)
		}
	})

	t.Run("overflowing rc is a protocol error with partial output", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + "partial\r\n" + marker + "\r\n__JMSRC:99999999999999999999999999__\r\n"))
		_, out, ok, err := parseCompletion(clean, marker)
		if err == nil || ok || out != "partial" {
			t.Fatalf("parseCompletion = (%q, %v, %v), want protocol error and partial output", out, ok, err)
		}
	})

	t.Run("rc before second marker is ignored in favour of the real one", func(t *testing.T) {
		clean := cleanOutput([]byte(echo + "value __JMSRC:7__\r\n" + marker + "\r\n__JMSRC:0__\r\n"))
		rc, out, ok, err := parseCompletion(clean, marker)
		if err != nil || !ok || rc != 0 || out != "value __JMSRC:7__" {
			t.Fatalf("parseCompletion = (%d, %q, %v, %v), want rc 0 and literal text preserved", rc, out, ok, err)
		}
	})

	t.Run("missing first marker falls back to trimmed transcript", func(t *testing.T) {
		clean := cleanOutput([]byte("just some text\r\n"))
		if got := parseOutput(clean, marker); got != "just some text" {
			t.Fatalf("parseOutput = %q, want trimmed transcript", got)
		}
		if _, _, ok, err := parseCompletion(clean, marker); ok || err != nil {
			t.Fatalf("parseCompletion on transcript = ok=%v err=%v, want incomplete", ok, err)
		}
	})

	t.Run("missing newline after first marker yields empty output", func(t *testing.T) {
		clean := marker + marker + "\n__JMSRC:5__"
		rc, out, ok, err := parseCompletion(clean, marker)
		if err != nil || !ok || rc != 5 || out != "" {
			t.Fatalf("parseCompletion = (%d, %q, %v, %v), want (5, \"\", true, nil)", rc, out, ok, err)
		}
	})
}

func TestExecuteSuccessOutputMarkersAndResidualIgnored(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			switch {
			case strings.HasPrefix(data, "whoami;"):
				respondShell(sc, data, "gcszhn", 0)
				// Residual terminal output that arrives after completion (for
				// example a prompt repaint) must never leak into a later call.
				_ = sc.sendBinary([]byte("residual-after-first$ "))
			case strings.HasPrefix(data, "echo second;"):
				respondShell(sc, data, "second-output", 0)
			default:
				t.Errorf("unexpected command data: %q", data)
			}
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	start := time.Now()
	res, err := term.Execute(context.Background(), "whoami", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if firstElapsed := time.Since(start); firstElapsed > time.Second {
		t.Fatalf("first Execute took %s; completion must not wait on a drain", firstElapsed)
	}
	if got := string(res.Stdout); got != "gcszhn" {
		t.Fatalf("Stdout = %q, want gcszhn", got)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if len(res.Stderr) != 0 {
		t.Fatalf("Stderr = %q, want empty (WS merges stdout/stderr)", res.Stderr)
	}

	// Wire shape of the command frame.
	commands := srv.commandSnapshot()
	if len(commands) != 1 {
		t.Fatalf("TERMINAL_DATA count = %d, want 1", len(commands))
	}
	cmd := commands[0]
	if cmd.ID != "ws-session-uuid-1" || cmd.Type != "TERMINAL_DATA" {
		t.Fatalf("command frame = %+v", cmd)
	}
	marker1 := extractTestMarker(cmd.Data)
	if marker1 == "" {
		t.Fatalf("command data has no marker: %q", cmd.Data)
	}
	wantCommand := "whoami; __rc=$?; echo " + marker1 + "; echo __JMSRC:${__rc}__\r"
	if cmd.Data != wantCommand {
		t.Fatalf("command data = %q, want %q", cmd.Data, wantCommand)
	}
	if strings.Count(cmd.Data, marker1) != 1 {
		t.Fatalf("command data contains the marker %d times, want 1", strings.Count(cmd.Data, marker1))
	}
	if strings.Contains(cmd.Data, "__JMSRC:${__rc}__") == false {
		t.Fatalf("command data lost the shell rc-capture chain: %q", cmd.Data)
	}

	// A second command runs immediately and ignores the residual output that
	// was queued after the first completion.
	start = time.Now()
	res, err = term.Execute(context.Background(), "echo second", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if secondElapsed := time.Since(start); secondElapsed > time.Second {
		t.Fatalf("second Execute took %s", secondElapsed)
	}
	if got := string(res.Stdout); got != "second-output" {
		t.Fatalf("second Stdout = %q, want second-output", got)
	}
	commands = srv.commandSnapshot()
	if len(commands) != 2 {
		t.Fatalf("TERMINAL_DATA count = %d, want 2", len(commands))
	}
	marker2 := extractTestMarker(commands[1].Data)
	if marker2 == "" || marker2 == marker1 {
		t.Fatalf("second marker = %q, first = %q; markers must be unique per command", marker2, marker1)
	}
	if !strings.HasPrefix(commands[1].Data, "echo second; __rc=$?; echo "+marker2+"; echo __JMSRC:${__rc}__\r") {
		t.Fatalf("second command data = %q", commands[1].Data)
	}

	// The terminal stays open and healthy after normal completion.
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	if got := srv.acceptedCount(); got != 1 {
		t.Fatalf("accepted connections = %d, want 1", got)
	}
}

func TestExecuteNonZeroExitIsNormalResult(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			if strings.HasPrefix(data, "false;") {
				respondShell(sc, data, "boom", 42)
				return
			}
			respondShell(sc, data, "recovered", 0)
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	res, err := term.Execute(context.Background(), "false", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("non-zero remote exit must not be an error: %v", err)
	}
	if res.ExitCode != 42 {
		t.Fatalf("ExitCode = %d, want 42", res.ExitCode)
	}
	if got := string(res.Stdout); got != "boom" {
		t.Fatalf("Stdout = %q, want boom", got)
	}
	if len(res.Stderr) != 0 {
		t.Fatalf("Stderr = %q, want empty", res.Stderr)
	}

	// A completed non-zero exit is not a desync: the terminal remains usable.
	res, err = term.Execute(context.Background(), "echo recovered", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute after non-zero exit: %v", err)
	}
	if res.ExitCode != 0 || string(res.Stdout) != "recovered" {
		t.Fatalf("result after recovery = %+v, want rc 0 and recovered", res)
	}
}

func TestExecuteANSINormalizationAndChunkedFrames(t *testing.T) {
	output := "\x1b[32mgreen\x1b[0m\r\n\x1b]0;title\x07second\r\nlast"
	const want = "green\nsecond\nlast"
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			marker := extractTestMarker(data)
			if marker == "" {
				return
			}
			echo := strings.TrimSuffix(data, "\r") + "\r\n"
			full := echo + output + "\r\n" + marker + "\r\n" + "__JMSRC:0__\r\n" + "user@host:~$ "
			// Tiny frames split markers, the rc marker and ANSI sequences
			// across frame boundaries.
			for len(full) > 0 {
				n := 7
				if n > len(full) {
					n = len(full)
				}
				_ = sc.sendBinary([]byte(full[:n]))
				full = full[n:]
			}
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	res, err := term.Execute(context.Background(), "echo framed", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != want {
		t.Fatalf("Stdout = %q, want %q", got, want)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
}

func TestExecuteLargeOutputAcrossFrames(t *testing.T) {
	const line = "abcdefghijklmnopqrstuvwxyz0123456789\n"
	output := strings.Repeat(line, 4000)
	want := strings.TrimSpace(output)
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			marker := extractTestMarker(data)
			if marker == "" {
				return
			}
			echo := strings.TrimSuffix(data, "\r") + "\r\n"
			full := echo + output + "\r\n" + marker + "\r\n__JMSRC:0__\r\nuser@host:~$ "
			for len(full) > 0 {
				n := 1024
				if n > len(full) {
					n = len(full)
				}
				_ = sc.sendBinary([]byte(full[:n]))
				full = full[n:]
			}
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())
	opts := transport.ExecOptions{Timeout: 5 * time.Second}
	res, err := term.Execute(context.Background(), "cat large", opts)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != want {
		t.Fatalf("large output mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
}

func TestExecuteTimeoutClosesTerminalAndPreventsPoisoning(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			sendEcho(sc, data)
			_ = sc.sendBinary([]byte("partial-out"))
			// Try to deliver residual output after the caller's timeout. The
			// client has already torn the terminal down by then.
			go func() {
				time.Sleep(120 * time.Millisecond)
				_ = sc.sendBinary([]byte("LATE-OUTPUT\r\n"))
			}()
		},
	})
	sess := newFakeSession(srv.URL())
	opts := fastOptions()
	opts.commandTimeout = 80 * time.Millisecond
	term := openFast(t, srv, sess, opts)

	start := time.Now()
	res, err := term.Execute(context.Background(), "sleep 100", transport.ExecOptions{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Execute succeeded on a hanging command, want timeout")
	}
	if !errors.Is(err, ErrExec) || !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want ErrExec + ErrTimeout + context.DeadlineExceeded", err)
	}
	if errors.Is(err, ErrProtocol) || errors.Is(err, ErrServerClosed) {
		t.Fatalf("timeout misclassified: %v", err)
	}
	if elapsed < 70*time.Millisecond || elapsed > time.Second {
		t.Fatalf("Execute returned after %s, want roughly the 80ms timeout", elapsed)
	}
	if got := string(res.Stdout); got != "partial-out" {
		t.Fatalf("partial Stdout = %q, want partial-out", got)
	}

	// Ambiguous result: the terminal is closed and marked unusable. A later
	// command must not be sent, so residual output can never poison it.
	res2, err2 := term.Execute(context.Background(), "echo poisoned", transport.ExecOptions{})
	if !errors.Is(err2, ErrClosed) {
		t.Fatalf("Execute after timeout error = %v, want ErrClosed", err2)
	}
	if len(res2.Stdout) != 0 || res2.ExitCode != 0 {
		t.Fatalf("Execute after timeout result = %+v, want zero value", res2)
	}
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1 (no retry, no poisoned command)", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1 (never reconnect after send)", got)
	}
	if got := srv.acceptedCount(); got != 1 {
		t.Fatalf("accepted connections = %d, want 1", got)
	}
	eventually(t, "server observes client CLOSE after timeout", func() bool {
		return srv.closeCount() == 1
	})
}

func TestExecuteContextCancelUnblocksPromptlyAndClosesTerminal(t *testing.T) {
	commandSeen := make(chan struct{})
	var once sync.Once
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			sendEcho(sc, data)
			_ = sc.sendBinary([]byte("partial-cancel"))
			once.Do(func() { close(commandSeen) })
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		res transport.ExecResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := term.Execute(ctx, "sleep 100", transport.ExecOptions{Timeout: 10 * time.Second})
		done <- outcome{res: res, err: err}
	}()
	select {
	case <-commandSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("command was not sent to the server")
	}
	// Let the partial output reach the client's output queue.
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	cancel()
	var out outcome
	select {
	case out = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Execute did not return promptly after context cancellation")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Execute took %s after cancellation", elapsed)
	}
	if !errors.Is(out.err, context.Canceled) || !errors.Is(out.err, ErrExec) {
		t.Fatalf("error = %v, want ErrExec + context.Canceled", out.err)
	}
	if errors.Is(out.err, ErrTimeout) {
		t.Fatalf("cancellation misclassified as timeout: %v", out.err)
	}
	if got := string(out.res.Stdout); got != "partial-cancel" {
		t.Fatalf("partial Stdout = %q, want partial-cancel", got)
	}

	if _, err := term.Execute(context.Background(), "echo after", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after cancellation error = %v, want ErrClosed", err)
	}
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	eventually(t, "server observes client CLOSE after cancellation", func() bool {
		return srv.closeCount() == 1
	})
}

func TestExecuteCanceledContextBeforeSendLeavesTerminalUsable(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := term.Execute(ctx, "echo never", transport.ExecOptions{})
	if err == nil || !errors.Is(err, context.Canceled) || !errors.Is(err, ErrExec) {
		t.Fatalf("error = %v, want ErrExec + context.Canceled", err)
	}
	if len(res.Stdout) != 0 || res.ExitCode != 0 {
		t.Fatalf("result = %+v, want zero value", res)
	}
	if got := len(srv.commandSnapshot()); got != 0 {
		t.Fatalf("server received %d commands, want 0", got)
	}
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("server received %d CLOSE messages, want 0 (terminal stays open)", got)
	}

	// Nothing was sent, so the terminal is not desynchronized and stays usable.
	res, err = term.Execute(context.Background(), "echo usable", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("Execute on still-usable terminal: %v", err)
	}
	if res.ExitCode != 0 || string(res.Stdout) != "" {
		t.Fatalf("result = %+v", res)
	}
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1", got)
	}
}

func TestExecuteTimeoutOverrides(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			// Echo only: the command never completes.
			sendEcho(sc, data)
		},
	})
	sess := newFakeSession(srv.URL())

	t.Run("ExecOptions.Timeout shorter than the default", func(t *testing.T) {
		opts := fastOptions()
		opts.commandTimeout = 5 * time.Second
		term := openFast(t, srv, sess, opts)
		start := time.Now()
		_, err := term.Execute(context.Background(), "sleep", transport.ExecOptions{Timeout: 80 * time.Millisecond})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrExec) || !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want timeout", err)
		}
		if elapsed > time.Second {
			t.Fatalf("Execute took %s with an 80ms option timeout", elapsed)
		}
	})

	t.Run("context deadline shorter than ExecOptions.Timeout", func(t *testing.T) {
		opts := fastOptions()
		opts.commandTimeout = 5 * time.Second
		term := openFast(t, srv, sess, opts)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := term.Execute(ctx, "sleep", transport.ExecOptions{Timeout: 5 * time.Second})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrExec) || !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want timeout", err)
		}
		if elapsed > time.Second {
			t.Fatalf("Execute took %s despite a 60ms context deadline", elapsed)
		}
	})
}

func TestExecuteIncompleteOrInvalidResultIsErrorAndDesyncs(t *testing.T) {
	cases := []struct {
		name         string
		body         func(sc *serverConn, data, marker string)
		wantProtocol bool
		wantOutput   string
		fast         bool
	}{
		{
			name: "marker echoed only once",
			body: func(sc *serverConn, data, marker string) {
				sendEcho(sc, data)
				_ = sc.sendBinary([]byte("partial\r\n"))
			},
			wantOutput: "partial",
		},
		{
			name: "two markers without rc after second",
			body: func(sc *serverConn, data, marker string) {
				sendEcho(sc, data)
				_ = sc.sendBinary([]byte("partial\r\n" + marker + "\r\n"))
			},
			wantOutput: "partial",
		},
		{
			name: "marker missing but rc present",
			body: func(sc *serverConn, data, marker string) {
				sendEcho(sc, data)
				_ = sc.sendBinary([]byte("partial\r\n__JMSRC:0__\r\n"))
			},
			// Without the second marker the Python-compatible fallback returns
			// everything after the echoed command line, including the rc line.
			wantOutput: "partial\n__JMSRC:0__",
		},
		{
			name: "non-numeric rc marker",
			body: func(sc *serverConn, data, marker string) {
				sendEcho(sc, data)
				_ = sc.sendBinary([]byte("partial\r\n" + marker + "\r\n__JMSRC:abc__\r\n"))
			},
			wantOutput: "partial",
		},
		{
			name: "overflowing rc marker is a protocol error",
			body: func(sc *serverConn, data, marker string) {
				sendEcho(sc, data)
				_ = sc.sendBinary([]byte("partial\r\n" + marker + "\r\n__JMSRC:99999999999999999999999999__\r\n"))
			},
			wantProtocol: true,
			wantOutput:   "partial",
			fast:         true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newKokoServer(t, kokoConfig{
				onData: func(sc *serverConn, data string) {
					marker := extractTestMarker(data)
					if marker == "" {
						return
					}
					tc.body(sc, data, marker)
				},
			})
			sess := newFakeSession(srv.URL())
			opts := fastOptions()
			opts.commandTimeout = 80 * time.Millisecond
			term := openFast(t, srv, sess, opts)

			start := time.Now()
			res, err := term.Execute(context.Background(), "echo incomplete", transport.ExecOptions{})
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("Execute succeeded on an incomplete result")
			}
			if !errors.Is(err, ErrExec) {
				t.Fatalf("error = %v, want ErrExec", err)
			}
			if tc.wantProtocol {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
				if errors.Is(err, ErrTimeout) {
					t.Fatalf("invalid rc misclassified as timeout: %v", err)
				}
				if elapsed > time.Second {
					t.Fatalf("invalid rc took %s; it should fail immediately", elapsed)
				}
			} else {
				if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want timeout for an incomplete result", err)
				}
				if errors.Is(err, ErrProtocol) {
					t.Fatalf("timeout misclassified as protocol error: %v", err)
				}
			}
			if got := string(res.Stdout); got != tc.wantOutput {
				t.Fatalf("partial Stdout = %q, want %q", got, tc.wantOutput)
			}

			// Every ambiguous outcome closes the terminal.
			if _, err := term.Execute(context.Background(), "echo poisoned", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
				t.Fatalf("Execute after ambiguous result error = %v, want ErrClosed", err)
			}
			if got := len(srv.commandSnapshot()); got != 1 {
				t.Fatalf("server received %d commands, want 1", got)
			}
			if got := sess.tokenCallCount(); got != 1 {
				t.Fatalf("token calls = %d, want 1", got)
			}
			if got := srv.acceptedCount(); got != 1 {
				t.Fatalf("accepted connections = %d, want 1", got)
			}
		})
	}
}

func TestExecuteConnectionLossIsErrorAndNeverRetries(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			sendEcho(sc, data)
			_ = sc.sendBinary([]byte("partial-loss"))
			time.Sleep(10 * time.Millisecond)
			sc.shutdown()
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	res, err := term.Execute(context.Background(), "cat stream", transport.ExecOptions{Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("Execute succeeded after connection loss")
	}
	if !errors.Is(err, ErrExec) || !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("error = %v, want ErrExec + ErrConnectionLost", err)
	}
	if errors.Is(err, ErrServerClosed) {
		t.Fatalf("abrupt disconnect misclassified as a server CLOSE: %v", err)
	}
	if errors.Is(err, ErrTimeout) {
		t.Fatalf("connection loss misclassified as timeout: %v", err)
	}
	if got := string(res.Stdout); got != "partial-loss" {
		t.Fatalf("partial Stdout = %q, want partial-loss", got)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1 (never reconnect after send)", got)
	}
	if got := srv.acceptedCount(); got != 1 {
		t.Fatalf("accepted connections = %d, want 1", got)
	}
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1", got)
	}
	if _, err := term.Execute(context.Background(), "echo again", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after connection loss error = %v, want ErrClosed", err)
	}
	assertNoSecrets(t, "connection-loss error", err.Error(), testSessionID, "tok-id-1", "tok-value-1")
}

func TestExecuteServerAppCloseIsErrorAndClosesTerminal(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			sendEcho(sc, data)
			_ = sc.sendBinary([]byte("partial-close"))
			_ = sc.sendAppClose("ws-session-uuid-1")
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	res, err := term.Execute(context.Background(), "sleep", transport.ExecOptions{Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("Execute succeeded after a server CLOSE")
	}
	if !errors.Is(err, ErrExec) || !errors.Is(err, ErrServerClosed) || !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("error = %v, want ErrExec + ErrServerClosed + ErrConnectionLost", err)
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, ErrProtocol) {
		t.Fatalf("server CLOSE misclassified: %v", err)
	}
	if got := string(res.Stdout); got != "partial-close" {
		t.Fatalf("partial Stdout = %q, want partial-close", got)
	}
	if _, err := term.Execute(context.Background(), "echo again", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after server CLOSE error = %v, want ErrClosed", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	if got := srv.acceptedCount(); got != 1 {
		t.Fatalf("accepted connections = %d, want 1", got)
	}
	if got := len(srv.commandSnapshot()); got != 1 {
		t.Fatalf("server received %d commands, want 1", got)
	}
	// The server initiated the close; the client must not send an app CLOSE.
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("client sent %d CLOSE messages in response to a server CLOSE, want 0", got)
	}
}

func TestExecuteServerWebSocketCloseFrameIsError(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			sendEcho(sc, data)
			_ = sc.sendBinary([]byte("partial-wsclose"))
			_ = sc.sendCloseFrame(websocket.CloseNormalClosure)
		},
	})
	sess := newFakeSession(srv.URL())
	term := openFast(t, srv, sess, fastOptions())

	res, err := term.Execute(context.Background(), "sleep", transport.ExecOptions{Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("Execute succeeded after a WebSocket close frame")
	}
	if !errors.Is(err, ErrExec) || !errors.Is(err, ErrServerClosed) || !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("error = %v, want ErrExec + ErrServerClosed + ErrConnectionLost", err)
	}
	if got := string(res.Stdout); got != "partial-wsclose" {
		t.Fatalf("partial Stdout = %q, want partial-wsclose", got)
	}
	if _, err := term.Execute(context.Background(), "echo again", transport.ExecOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Execute after WS close error = %v, want ErrClosed", err)
	}
	if got := sess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
}

func TestExecuteInterleavedControlFramesAndBinaryFraming(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			marker := extractTestMarker(data)
			if marker == "" {
				return
			}
			sendEcho(sc, data)
			// A server application PING must be answered with PONG; unknown,
			// malformed and unsolicited control frames must be ignored; a WS
			// protocol ping must be answered automatically and never disrupt
			// the command.
			_ = sc.sendAppPing("server-app-ping-id")
			_ = sc.sendText(`{"id":"ws-session-uuid-1","type":"NOTICE","data":"ignored"}`)
			_ = sc.sendText("not valid json")
			_ = sc.sendText(`{"id":"ws-session-uuid-1","type":"PONG"}`)
			_ = sc.sendProtocolPing("server-protocol-ping")
			sendShellBody(sc, marker, "framed-output", 0)
		},
	})
	srvSess := newFakeSession(srv.URL())
	term := openFast(t, srv, srvSess, fastOptions())

	res, err := term.Execute(context.Background(), "echo framed", transport.ExecOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(res.Stdout); got != "framed-output" {
		t.Fatalf("Stdout = %q, want framed-output", got)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}

	eventually(t, "PONG answering the server PING", func() bool {
		pongs := srv.appPongSnapshot()
		return len(pongs) == 1 && pongs[0] == "ws-session-uuid-1"
	})
	eventually(t, "protocol PONG answering the server protocol ping", func() bool {
		return srv.protocolPongCount() >= 1
	})
	if got := srv.protocolPingCount(); got != 0 {
		t.Fatalf("client sent %d WebSocket protocol pings, want 0", got)
	}
	if got := srv.clientBinaryCount(); got != 0 {
		t.Fatalf("client sent %d binary frames, want 0", got)
	}
	// The command completed normally; the terminal remains open.
	if got := srvSess.tokenCallCount(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	if got := srv.closeCount(); got != 0 {
		t.Fatalf("server received %d CLOSE messages, want 0", got)
	}
}

func TestExecuteSerializesConcurrentCalls(t *testing.T) {
	var firstResponded atomic.Bool
	var secondAfterFirstResponse atomic.Bool
	var mu sync.Mutex
	var commands []string
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			mu.Lock()
			commands = append(commands, data)
			mu.Unlock()
			marker := extractTestMarker(data)
			switch {
			case strings.HasPrefix(data, "cmd-one;"):
				sendEcho(sc, data)
				go func() {
					time.Sleep(80 * time.Millisecond)
					firstResponded.Store(true)
					sendShellBody(sc, marker, "first-output", 0)
				}()
			case strings.HasPrefix(data, "cmd-two;"):
				secondAfterFirstResponse.Store(firstResponded.Load())
				respondShell(sc, data, "second-output", 0)
			default:
				t.Errorf("unexpected command data: %q", data)
			}
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	type outcome struct {
		res transport.ExecResult
		err error
	}
	firstCh := make(chan outcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "cmd-one", transport.ExecOptions{Timeout: 2 * time.Second})
		firstCh <- outcome{res: res, err: err}
	}()
	eventually(t, "first command received", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(commands) == 1
	})

	secondCh := make(chan outcome, 1)
	go func() {
		res, err := term.Execute(context.Background(), "cmd-two", transport.ExecOptions{Timeout: 2 * time.Second})
		secondCh <- outcome{res: res, err: err}
	}()
	// The second command must not reach the server while the first is pending.
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	pending := len(commands)
	mu.Unlock()
	if pending != 1 {
		t.Fatalf("server received %d commands while the first was still running, want 1 (serialized)", pending)
	}

	var first, second outcome
	select {
	case first = <-firstCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first Execute did not return")
	}
	select {
	case second = <-secondCh:
	case <-time.After(3 * time.Second):
		t.Fatal("second Execute did not return")
	}
	if first.err != nil {
		t.Fatalf("first Execute: %v", first.err)
	}
	if got := string(first.res.Stdout); got != "first-output" {
		t.Fatalf("first output = %q, want first-output", got)
	}
	if second.err != nil {
		t.Fatalf("second Execute: %v", second.err)
	}
	if got := string(second.res.Stdout); got != "second-output" {
		t.Fatalf("second output = %q, want second-output", got)
	}
	if !secondAfterFirstResponse.Load() {
		t.Fatal("second command was sent before the first command completed")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 2 {
		t.Fatalf("server received %d commands, want 2", len(commands))
	}
	if !strings.HasPrefix(commands[0], "cmd-one;") || !strings.HasPrefix(commands[1], "cmd-two;") {
		t.Fatalf("command order = %q, %q", commands[0], commands[1])
	}
}

func TestExecuteWaitingCallerCancelDoesNotAffectRunningCommand(t *testing.T) {
	var firstOnce sync.Once
	firstDone := make(chan struct{})
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			switch {
			case strings.HasPrefix(data, "cmd-one;"):
				sendEcho(sc, data)
				marker := extractTestMarker(data)
				go func() {
					time.Sleep(120 * time.Millisecond)
					sendShellBody(sc, marker, "first-output", 0)
					firstOnce.Do(func() { close(firstDone) })
				}()
			case strings.HasPrefix(data, "cmd-two;"):
				// Must never be sent: the waiting caller's context expired first.
				t.Errorf("canceled waiting caller still sent its command: %q", data)
			default:
				respondShell(sc, data, "third-output", 0)
			}
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	firstErr := make(chan error, 1)
	go func() {
		_, err := term.Execute(context.Background(), "cmd-one", transport.ExecOptions{Timeout: 2 * time.Second})
		firstErr <- err
	}()
	eventually(t, "first command received", func() bool {
		return len(srv.commandSnapshot()) == 1
	})

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := term.Execute(waitCtx, "cmd-two", transport.ExecOptions{Timeout: 5 * time.Second})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Execute with an expiring wait context succeeded")
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrTimeout) || !errors.Is(err, ErrExec) {
		t.Fatalf("error = %v, want ErrExec + ErrTimeout + context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("waiting Execute took %s after its 30ms context deadline", elapsed)
	}

	// The running command and the terminal are unaffected by the waiter's
	// cancellation: nothing was sent for the canceled caller.
	select {
	case err := <-firstErr:
		if err != nil {
			t.Fatalf("first Execute: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first Execute did not complete")
	}
	<-firstDone
	res, err := term.Execute(context.Background(), "cmd-three", transport.ExecOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("third Execute: %v", err)
	}
	if got := string(res.Stdout); got != "third-output" {
		t.Fatalf("third output = %q, want third-output", got)
	}
	if got := len(srv.commandSnapshot()); got != 2 {
		t.Fatalf("server received %d commands, want 2 (cmd-one and cmd-three; cmd-two never sent)", got)
	}
}

func TestExecuteIgnoresPreMarkerResidualBetweenCommands(t *testing.T) {
	srv := newKokoServer(t, kokoConfig{
		onData: func(sc *serverConn, data string) {
			switch {
			case strings.HasPrefix(data, "cmd-one;"):
				respondShell(sc, data, "first", 0)
				_ = sc.sendBinary([]byte("stale-prompt-from-one$ "))
			case strings.HasPrefix(data, "cmd-two;"):
				respondShell(sc, data, "second", 0)
				_ = sc.sendBinary([]byte("stale-prompt-from-two$ "))
			}
		},
	})
	term := openFast(t, srv, newFakeSession(srv.URL()), fastOptions())

	res, err := term.Execute(context.Background(), "cmd-one", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	if got := string(res.Stdout); got != "first" {
		t.Fatalf("first output = %q, want first", got)
	}
	// Let the residual prompt reach the client queue before the next command.
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	res, err = term.Execute(context.Background(), "cmd-two", transport.ExecOptions{})
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("second Execute took %s; no drain delay is expected", elapsed)
	}
	if got := string(res.Stdout); got != "second" {
		t.Fatalf("second output = %q, want exactly second (residual pre-marker data ignored)", got)
	}
}
