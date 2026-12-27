package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// syncBuffer is a concurrency-safe byte buffer for teeing protocol traffic.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// teeReadCloser tees everything read from the stdio pipe so the test can
// verify that stdout carried only MCP protocol frames.
type teeReadCloser struct {
	io.Reader
	io.Closer
}

// TestServeUsesStdioAndWritesOnlyProtocolToStdout exercises Serve through the
// SDK's real StdioTransport by temporarily pointing os.Stdin/os.Stdout at OS
// pipes. A real SDK client talks to it over those pipes, and a tee records
// every byte the server wrote to stdout to prove only newline-delimited
// JSON-RPC protocol frames were emitted.
//
// The test intentionally avoids t.Log/t.Fatal until os.Stdin/os.Stdout are
// restored, so test output cannot enter the protocol pipe.
func TestServeUsesStdioAndWritesOnlyProtocolToStdout(t *testing.T) {
	env := newFakeEnv()
	env.assets = jumpserverAsset("web-01", "10.0.0.11", "Linux")
	env.execResult = transportResult("stdio-ok\n", "", 0)
	configPath := writeConfigFile(t, twoServerConfig)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("stdout pipe: %v", err)
	}

	originalStdin, originalStdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdinR, stdoutW
	restored := false
	restore := func() {
		if !restored {
			os.Stdin, os.Stdout = originalStdin, originalStdout
			restored = true
		}
	}
	defer restore()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- Serve(ctx, Options{
			ConfigPath: configPath,
			Deps:       env.deps(),
			Logger:     slog.New(slog.DiscardHandler),
		})
	}()

	var raw syncBuffer
	client := sdk.NewClient(&sdk.Implementation{Name: "jms-stdio-test-client", Version: "test"}, nil)
	clientSession, connectErr := client.Connect(ctx, &sdk.IOTransport{
		Reader: &teeReadCloser{Reader: io.TeeReader(stdoutR, &raw), Closer: stdoutR},
		Writer: stdinW,
	}, nil)

	var firstText, lsText, execText string
	var callErr error
	if connectErr == nil {
		call := func(name string, arguments map[string]any) string {
			result, err := clientSession.CallTool(ctx, &sdk.CallToolParams{
				Name: name, Arguments: arguments,
			})
			if err != nil {
				callErr = err
				return ""
			}
			if result.IsError {
				callErr = errors.New(contentText(result))
				return ""
			}
			return contentText(result)
		}
		firstText = call("jms_config_list", map[string]any{})
		lsText = call("jms_ls", map[string]any{})
		execText = call("jms_exec", map[string]any{"asset": "web-01", "command": "echo stdio"})
	}
	if clientSession != nil {
		_ = clientSession.Close()
	}
	// Closing the client side of stdin gives the server's StdioTransport EOF,
	// which ends the session and lets Serve return.
	_ = stdinW.Close()

	var serveErr error
	select {
	case serveErr = <-serveDone:
	case <-time.After(5 * time.Second):
		cancel()
		select {
		case serveErr = <-serveDone:
		case <-time.After(5 * time.Second):
			serveErr = errors.New("Serve did not return after stdin EOF and cancellation")
		}
	}
	restore()
	_ = stdoutR.Close()
	_ = stdinR.Close()
	_ = stdoutW.Close()

	if connectErr != nil {
		t.Fatalf("client connect over stdio: %v", connectErr)
	}
	if callErr != nil {
		t.Fatalf("tool call over stdio: %v", callErr)
	}
	if serveErr != nil && !errors.Is(serveErr, context.Canceled) {
		t.Errorf("Serve returned %v, want nil after stdin EOF", serveErr)
	}

	if firstText != twoServerConfigOutput {
		t.Errorf("jms_config_list over stdio = %q, want %q", firstText, twoServerConfigOutput)
	}
	if lsText != "web-01  10.0.0.11  Linux" {
		t.Errorf("jms_ls over stdio = %q", lsText)
	}
	if execText != "stdio-ok" {
		t.Errorf("jms_exec over stdio = %q, want stdio-ok", execText)
	}

	// Every byte written to stdout must be part of a JSON-RPC protocol frame.
	// Any stray print/log line would make a line fail to parse or lack jsonrpc.
	output := raw.String()
	if strings.TrimSpace(output) == "" {
		t.Fatal("no protocol traffic was captured on stdout")
	}
	frames := 0
	for i, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Errorf("stdout line %d is not a JSON-RPC frame: %q (%v)", i, line, err)
			continue
		}
		if _, ok := frame["jsonrpc"]; !ok {
			t.Errorf("stdout line %d is JSON but not JSON-RPC: %q", i, line)
		}
		frames++
	}
	if frames == 0 {
		t.Fatal("captured stdout contained no JSON-RPC frames")
	}
	requireNotContains(t, "stdout protocol traffic", output, prodPassword)
	requireNotContains(t, "stdout protocol traffic", output, prodOTP)

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.logins) != 2 {
		t.Errorf("logins over stdio = %d, want 2 (jms_ls and jms_exec)", len(env.logins))
	}
}

// TestRunWiresProductionStdioAndLogsToStderr exercises Run itself: it uses
// production dependencies (config.Open here, with a missing config path so no
// credentials, keyring or network are involved), serves real StdioTransport
// traffic over OS pipes, and writes SDK logs to os.Stderr rather than stdout.
func TestRunWiresProductionStdioAndLogsToStderr(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("stdout pipe: %v", err)
	}
	stderrFile, err := os.CreateTemp(t.TempDir(), "mcp-run-stderr-*")
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		t.Fatalf("stderr temp file: %v", err)
	}

	originalStdin, originalStdout, originalStderr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = stdinR, stdoutW, stderrFile
	restored := false
	restore := func() {
		if !restored {
			os.Stdin, os.Stdout, os.Stderr = originalStdin, originalStdout, originalStderr
			restored = true
		}
	}
	defer restore()

	missingConfig := t.TempDir() + "/missing.yaml"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, missingConfig)
	}()

	var raw syncBuffer
	client := sdk.NewClient(&sdk.Implementation{Name: "jms-run-test-client", Version: "test"}, nil)
	clientSession, connectErr := client.Connect(ctx, &sdk.IOTransport{
		Reader: &teeReadCloser{Reader: io.TeeReader(stdoutR, &raw), Closer: stdoutR},
		Writer: stdinW,
	}, nil)

	var configText string
	var callErr error
	if connectErr == nil {
		result, err := clientSession.CallTool(ctx, &sdk.CallToolParams{
			Name:      "jms_config_list",
			Arguments: map[string]any{},
		})
		if err != nil {
			callErr = err
		} else if result.IsError {
			callErr = errors.New(contentText(result))
		} else {
			configText = contentText(result)
		}
	}
	if clientSession != nil {
		_ = clientSession.Close()
	}
	_ = stdinW.Close()

	var runErr error
	select {
	case runErr = <-runDone:
	case <-time.After(5 * time.Second):
		cancel()
		select {
		case runErr = <-runDone:
		case <-time.After(5 * time.Second):
			runErr = errors.New("Run did not return after stdin EOF and cancellation")
		}
	}
	restore()
	_ = stdoutR.Close()
	_ = stdinR.Close()
	_ = stdoutW.Close()
	if err := stderrFile.Close(); err != nil {
		t.Fatalf("close stderr temp file: %v", err)
	}
	stderrData, err := os.ReadFile(stderrFile.Name())
	if err != nil {
		t.Fatalf("read stderr temp file: %v", err)
	}

	if connectErr != nil {
		t.Fatalf("client connect over Run stdio: %v", connectErr)
	}
	if callErr != nil {
		t.Fatalf("tool call over Run stdio: %v", callErr)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		t.Errorf("Run returned %v, want nil after stdin EOF", runErr)
	}

	// Production config.Open reported the missing path as an ERROR tool text
	// (no keyring, login or network involved).
	requireContains(t, "jms_config_list over Run", configText, "ERROR: config file not found")
	requireContains(t, "jms_config_list over Run", configText, missingConfig)

	// Stdout carried only newline-delimited JSON-RPC frames.
	output := raw.String()
	if strings.TrimSpace(output) == "" {
		t.Fatal("no protocol traffic was captured on stdout")
	}
	frames := 0
	for i, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Errorf("stdout line %d is not a JSON-RPC frame: %q (%v)", i, line, err)
			continue
		}
		if _, ok := frame["jsonrpc"]; !ok {
			t.Errorf("stdout line %d is JSON but not JSON-RPC: %q", i, line)
		}
		frames++
	}
	if frames == 0 {
		t.Fatal("captured stdout contained no JSON-RPC frames")
	}

	// SDK logs were routed to stderr (never stdout) by default.
	stderrText := string(stderrData)
	if strings.TrimSpace(stderrText) == "" {
		t.Fatal("Run wrote no SDK logs to stderr; default logger is not configured")
	}
	requireContains(t, "Run stderr logs", stderrText, "server")
	requireNotContains(t, "Run stderr logs", stderrText, `"jsonrpc"`)
	requireNotContains(t, "stdout protocol traffic", output, "level=")
}
