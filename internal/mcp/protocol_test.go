package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// toolDescriptions mirrors the Python reference descriptions exactly.
var toolDescriptions = map[string]string{
	"jms_config_list":   "List configured JumpServer servers, marking the default with '*'.",
	"jms_ls":            "List or search authorized assets on a JumpServer.",
	"jms_resolve_asset": "Resolve an asset to its connection info (address, account, protocol).",
	"jms_exec":          "Execute a command on an asset and return its output.",
	"jms_sftp_upload":   "Upload a local file to an asset via SFTP.",
	"jms_sftp_download": "Download a file from an asset to the local machine via SFTP.",
	"jms_sftp_relay":    "Relay a file between two assets (streamed, no local disk).",
}

// expectedTools is the full input contract: property names, required fields
// and the timeout default. The SDK lists tools sorted by name.
var expectedTools = []struct {
	name       string
	properties []string
	required   []string
	timeout    bool
}{
	{
		name:       "jms_config_list",
		properties: []string{"config_path"},
		required:   nil,
	},
	{
		name:       "jms_exec",
		properties: []string{"asset", "command", "server", "config_path", "timeout"},
		required:   []string{"asset", "command"},
		timeout:    true,
	},
	{
		name:       "jms_ls",
		properties: []string{"server", "keyword", "config_path"},
		required:   nil,
	},
	{
		name:       "jms_resolve_asset",
		properties: []string{"asset", "server", "config_path"},
		required:   []string{"asset"},
	},
	{
		name:       "jms_sftp_download",
		properties: []string{"asset", "src", "dst", "server", "config_path"},
		required:   []string{"asset", "src", "dst"},
	},
	{
		name:       "jms_sftp_relay",
		properties: []string{"src_spec", "dst_spec", "config_path"},
		required:   []string{"src_spec", "dst_spec"},
	},
	{
		name:       "jms_sftp_upload",
		properties: []string{"src", "asset", "dst", "server", "config_path"},
		required:   []string{"src", "asset", "dst"},
	},
}

// decodeInputSchema marshals the client-visible InputSchema back to JSON and
// decodes it generically, exactly as an MCP client would consume it.
func decodeInputSchema(t *testing.T, tool *sdk.Tool) map[string]any {
	t.Helper()
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal input schema for %s: %v", tool.Name, err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal input schema for %s: %v (%s)", tool.Name, err, raw)
	}
	return schema
}

// typeNames normalizes a JSON Schema "type" value (string or array) to a set.
func typeNames(value any) []string {
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []any:
		names := make([]string, 0, len(typed))
		for _, item := range typed {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return names
	default:
		return nil
	}
}

func TestToolsListMatchesPythonContract(t *testing.T) {
	env := newFakeEnv()
	session := startTestServer(t, env, nil)

	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(result.Tools) != 7 {
		t.Fatalf("tool count = %d, want exactly 7", len(result.Tools))
	}

	// The SDK lists tools sorted by name; verify the exact set and order.
	gotNames := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		gotNames = append(gotNames, tool.Name)
	}
	wantNames := make([]string, 0, len(expectedTools))
	for _, expected := range expectedTools {
		wantNames = append(wantNames, expected.name)
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("tools = %v, want %v", gotNames, wantNames)
	}

	byName := make(map[string]*sdk.Tool, len(result.Tools))
	for _, tool := range result.Tools {
		byName[tool.Name] = tool
	}
	for _, expected := range expectedTools {
		tool := byName[expected.name]
		if tool == nil {
			t.Fatalf("tool %s missing", expected.name)
		}
		if got, want := tool.Description, toolDescriptions[expected.name]; got != want {
			t.Errorf("%s description = %q, want %q", expected.name, got, want)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s advertises an output schema; results are text only", expected.name)
		}

		schema := decodeInputSchema(t, tool)
		if schema["type"] != "object" {
			t.Errorf("%s schema type = %v, want object", expected.name, schema["type"])
		}
		if _, found := schema["additionalProperties"]; found {
			t.Errorf("%s schema restricts additionalProperties; Python ignores unknown args", expected.name)
		}

		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s schema properties missing or not an object: %v", expected.name, schema)
		}
		gotProps := make([]string, 0, len(properties))
		for name := range properties {
			gotProps = append(gotProps, name)
		}
		slices.Sort(gotProps)
		wantProps := slices.Clone(expected.properties)
		slices.Sort(wantProps)
		if !slices.Equal(gotProps, wantProps) {
			t.Errorf("%s properties = %v, want %v", expected.name, gotProps, wantProps)
		}

		var gotRequired []string
		if rawRequired, present := schema["required"]; present {
			list, ok := rawRequired.([]any)
			if !ok {
				t.Fatalf("%s required is not an array: %T", expected.name, rawRequired)
			}
			for _, item := range list {
				name, ok := item.(string)
				if !ok {
					t.Fatalf("%s required contains non-string %T", expected.name, item)
				}
				gotRequired = append(gotRequired, name)
			}
		}
		if !slices.Equal(gotRequired, expected.required) {
			t.Errorf("%s required = %v, want %v", expected.name, gotRequired, expected.required)
		}

		for _, propertyName := range expected.properties {
			property, ok := properties[propertyName].(map[string]any)
			if !ok {
				t.Fatalf("%s property %s is not an object", expected.name, propertyName)
			}
			required := slices.Contains(expected.required, propertyName)
			if propertyName == "timeout" {
				if got := typeNames(property["type"]); !slices.Equal(got, []string{"integer"}) {
					t.Errorf("%s.timeout type = %v, want integer", expected.name, got)
				}
				if got := property["default"]; got != float64(30) {
					t.Errorf("%s.timeout default = %#v, want 30", expected.name, got)
				}
				if required {
					t.Errorf("%s.timeout must be optional", expected.name)
				}
				continue
			}
			if required {
				if got := typeNames(property["type"]); !slices.Equal(got, []string{"string"}) {
					t.Errorf("%s.%s required type = %v, want string", expected.name, propertyName, got)
				}
				if _, hasDefault := property["default"]; hasDefault {
					t.Errorf("%s.%s is required but has a default", expected.name, propertyName)
				}
			} else {
				if got := typeNames(property["type"]); !slices.Equal(got, []string{"null", "string"}) {
					t.Errorf("%s.%s optional type = %v, want nullable string", expected.name, propertyName, got)
				}
				if _, hasDefault := property["default"]; !hasDefault || property["default"] != nil {
					t.Errorf("%s.%s default = %#v, want explicit null", expected.name, propertyName, property["default"])
				}
			}
		}
	}
}

func TestServerIdentityCapabilitiesAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		wantVersion string
	}{
		{name: "default", version: "", wantVersion: "dev"},
		{name: "explicit", version: "1.2.3", wantVersion: "1.2.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFakeEnv()
			session := startTestServer(t, env, func(opts *Options) {
				opts.Version = tc.version
			})
			init := session.InitializeResult()
			if init == nil {
				t.Fatal("no initialize result")
			}
			if init.ServerInfo == nil {
				t.Fatal("no server info")
			}
			if init.ServerInfo.Name != "jms" {
				t.Errorf("server name = %q, want jms", init.ServerInfo.Name)
			}
			if init.ServerInfo.Version != tc.wantVersion {
				t.Errorf("server version = %q, want %q", init.ServerInfo.Version, tc.wantVersion)
			}
			caps := init.Capabilities
			if caps == nil {
				t.Fatal("no capabilities advertised")
			}
			if caps.Tools == nil {
				t.Error("tools capability not advertised")
			}
			if caps.Resources != nil {
				t.Error("resources capability must not be advertised")
			}
			if caps.Prompts != nil {
				t.Error("prompts capability must not be advertised")
			}
			if caps.Logging != nil {
				t.Error("logging capability must not be advertised (tools only)")
			}
			if caps.Completions != nil {
				t.Error("completions capability must not be advertised")
			}
			if init.Instructions != "" {
				t.Errorf("instructions = %q, want empty", init.Instructions)
			}
		})
	}
}

func TestLegacyProtocolVersionServesSameContract(t *testing.T) {
	env := newFakeEnv()
	configPath := writeConfigFile(t, twoServerConfig)
	session := startTestServerVersion(t, env, func(opts *Options) {
		opts.ConfigPath = configPath
	}, "2025-06-18")

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) != 7 {
		t.Fatalf("legacy protocol tool count = %d, want 7", len(tools.Tools))
	}
	text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
	if text != twoServerConfigOutput {
		t.Errorf("jms_config_list = %q, want %q", text, twoServerConfigOutput)
	}
}

func TestInputValidationRequiredOptionalAndDefaults(t *testing.T) {
	t.Run("missing required args are rejected before handler", func(t *testing.T) {
		cases := []struct {
			tool string
			args map[string]any
		}{
			{tool: "jms_resolve_asset", args: map[string]any{}},
			{tool: "jms_exec", args: map[string]any{"asset": "web-01"}},
			{tool: "jms_sftp_upload", args: map[string]any{"src": "./a", "asset": "web-01"}},
			{tool: "jms_sftp_download", args: map[string]any{"asset": "web-01", "src": "/a"}},
			{tool: "jms_sftp_relay", args: map[string]any{"src_spec": "a@prod:/a"}},
		}
		for _, tc := range cases {
			t.Run(tc.tool, func(t *testing.T) {
				env := newFakeEnv()
				session := startTestServer(t, env, nil)
				result := callTool(t, session, tc.tool, tc.args)
				if !result.IsError {
					t.Fatalf("missing required arg: IsError = false, result = %q", contentText(result))
				}
				if text := contentText(result); text == "" {
					t.Error("validation error text is empty")
				}
				if len(env.logins) != 0 || len(env.openCalls) != 0 || len(env.directCalls) != 0 || len(env.relayCalls) != 0 {
					t.Errorf("handler side effects ran despite validation failure: logins=%d open=%d direct=%d relay=%d",
						len(env.logins), len(env.openCalls), len(env.directCalls), len(env.relayCalls))
				}
				if len(env.openConfigCalls) != 0 {
					t.Errorf("config opened despite validation failure: %v", env.openConfigCalls)
				}
			})
		}
	})

	t.Run("wrong argument types are rejected", func(t *testing.T) {
		cases := []struct {
			name string
			args map[string]any
		}{
			{name: "timeout string", args: map[string]any{"asset": "web-01", "command": "id", "timeout": "30"}},
			{name: "timeout float", args: map[string]any{"asset": "web-01", "command": "id", "timeout": 3.5}},
			{name: "timeout null", args: map[string]any{"asset": "web-01", "command": "id", "timeout": nil}},
			{name: "server number", args: map[string]any{"asset": "web-01", "command": "id", "server": 7}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				env := newFakeEnv()
				session := startTestServer(t, env, nil)
				result := callTool(t, session, "jms_exec", tc.args)
				if !result.IsError {
					t.Fatalf("invalid type: IsError = false, result = %q", contentText(result))
				}
				if len(env.logins) != 0 || len(env.openCalls) != 0 {
					t.Error("handler ran despite invalid argument type")
				}
			})
		}
	})

	t.Run("all optional args may be omitted or null", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, twoServerConfig)
		session := startTestServer(t, env, func(opts *Options) {
			opts.ConfigPath = configPath
		})
		for _, args := range []map[string]any{
			{},
			{"server": nil, "keyword": nil, "config_path": nil},
			{"server": "", "keyword": ""},
		} {
			result := callTool(t, session, "jms_ls", args)
			if result.IsError {
				t.Fatalf("jms_ls(%v) failed: %s", args, contentText(result))
			}
			if got := onlyText(t, result); got != "No assets found." {
				t.Errorf("jms_ls(%v) = %q, want No assets found.", args, got)
			}
		}
	})

	t.Run("unknown arguments are ignored like Python", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, twoServerConfig)
		session := startTestServer(t, env, func(opts *Options) {
			opts.ConfigPath = configPath
		})
		result := callTool(t, session, "jms_ls", map[string]any{
			"server": nil, "keyword": nil, "config_path": nil, "unexpected": "ignored",
		})
		if result.IsError {
			t.Fatalf("unknown argument rejected: %s", contentText(result))
		}
		if got := onlyText(t, result); got != "No assets found." {
			t.Errorf("jms_ls = %q, want No assets found.", got)
		}
		if len(env.logins) != 1 {
			t.Errorf("login calls = %d, want 1", len(env.logins))
		}
	})
}

func TestConcurrentCallsUseFreshSessions(t *testing.T) {
	env := newFakeEnv()
	env.assets = jumpserverAsset("web-01", "10.0.0.11", "Linux")
	env.execResult = transportExecResult("concurrent-ok\n")
	configPath := writeConfigFile(t, twoServerConfig)
	session := startTestServer(t, env, func(opts *Options) {
		opts.ConfigPath = configPath
	})

	const calls = 16
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var (
				result *sdk.CallToolResult
				err    error
			)
			if i%2 == 0 {
				result, err = session.CallTool(context.Background(), &sdk.CallToolParams{
					Name:      "jms_ls",
					Arguments: map[string]any{},
				})
			} else {
				result, err = session.CallTool(context.Background(), &sdk.CallToolParams{
					Name:      "jms_exec",
					Arguments: map[string]any{"asset": "web-01", "command": fmt.Sprintf("echo %d", i)},
				})
			}
			if err != nil {
				errs <- fmt.Errorf("call %d: %w", i, err)
				return
			}
			if result.IsError {
				errs <- fmt.Errorf("call %d: tool error: %s", i, contentText(result))
				return
			}
			want := "web-01  10.0.0.11  Linux"
			if i%2 == 1 {
				want = "concurrent-ok"
			}
			if got := contentText(result); got != want {
				errs <- fmt.Errorf("call %d: text = %q, want %q", i, got, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.logins) != calls {
		t.Fatalf("login calls = %d, want %d (one fresh session per call)", len(env.logins), calls)
	}
	seenSessions := make(map[*fakeSession]bool, calls)
	for _, login := range env.logins {
		if login.session == nil {
			t.Fatal("login record missing session")
		}
		if seenSessions[login.session] {
			t.Fatalf("session %p reused across calls", login.session)
		}
		seenSessions[login.session] = true
		if login.opts.MFA != nil {
			t.Error("MCP login must not install an interactive MFA provider")
		}
	}
	if len(env.listCalls) != calls/2 {
		t.Errorf("list calls = %d, want %d", len(env.listCalls), calls/2)
	}
	if len(env.resolveLog) != calls/2 {
		t.Errorf("resolve calls = %d, want %d", len(env.resolveLog), calls/2)
	}
	if len(env.openCalls) != calls/2 {
		t.Errorf("open calls = %d, want %d", len(env.openCalls), calls/2)
	}
	for i, open := range env.openCalls {
		if open.backend != "auto" {
			t.Errorf("open call %d backend = %q, want auto", i, open.backend)
		}
	}
	if len(env.terminals) != calls/2 {
		t.Fatalf("terminals = %d, want %d", len(env.terminals), calls/2)
	}
	for i, terminal := range env.terminals {
		terminal.mu.Lock()
		closed, calls := terminal.closed, terminal.closeCalls
		terminal.mu.Unlock()
		if !closed || calls != 1 {
			t.Errorf("terminal %d closed=%v closeCalls=%d, want one Close", i, closed, calls)
		}
	}
}

func TestLogsGoToStderrAndStdoutStaysProtocolOnly(t *testing.T) {
	env := newFakeEnv()
	configPath := writeConfigFile(t, twoServerConfig)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var session *sdk.ClientSession
	stdout := captureStdout(t, func() {
		session = startTestServer(t, env, func(opts *Options) {
			opts.ConfigPath = configPath
			opts.Logger = logger
		})
		onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
		onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		onlyText(t, callTool(t, session, "jms_exec", map[string]any{"asset": "web-01", "command": "echo hi"}))
	})
	if stdout != "" {
		t.Errorf("non-protocol output written to stdout during MCP calls: %q", stdout)
	}
	logs := logBuf.String()
	if logs == "" {
		t.Fatal("SDK logs were not written to the configured logger")
	}
	requireNotContains(t, "SDK logs", logs, `"jsonrpc"`)
	requireNotContains(t, "SDK logs", logs, prodPassword)
	requireNotContains(t, "SDK logs", logs, prodOTP)
	requireNotContains(t, "SDK logs", logs, devPassword)
}

func TestDefaultLoggerWritesToStderr(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	original := os.Stderr
	os.Stderr = writer
	logger := newStderrLogger()
	logger.Info("stderr-probe-marker")
	if err := writer.Close(); err != nil {
		t.Fatalf("close stderr pipe: %v", err)
	}
	os.Stderr = original
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}
	_ = reader.Close()
	output := string(data)
	requireContains(t, "default logger output", output, "stderr-probe-marker")
	requireNotContains(t, "default logger output", output, `"jsonrpc"`)
}

func TestServerDefaultLoggerRoutesSDKLogsToStderr(t *testing.T) {
	// A server built without an explicit logger must send SDK logs to stderr,
	// never stdout (which carries the stdio MCP protocol).
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	configPath := writeConfigFile(t, twoServerConfig)
	original := os.Stderr
	os.Stderr = writer
	defer func() { os.Stderr = original }()

	env := newFakeEnv()
	session := startTestServer(t, env, func(opts *Options) {
		opts.ConfigPath = configPath
		opts.Logger = nil
	})
	onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
	if err := writer.Close(); err != nil {
		t.Fatalf("close stderr pipe: %v", err)
	}
	os.Stderr = original
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}
	_ = reader.Close()

	logs := string(data)
	requireContains(t, "default stderr logs", logs, "server session")
	requireNotContains(t, "default stderr logs", logs, `"jsonrpc"`)
	requireNotContains(t, "default stderr logs", logs, prodPassword)
	requireNotContains(t, "default stderr logs", logs, prodOTP)
}

func TestRelayNonRemoteErrorDoesNotOpenConfig(t *testing.T) {
	env := newFakeEnv()
	session := startTestServer(t, env, func(opts *Options) {
		opts.ConfigPath = writeConfigFile(t, twoServerConfig)
	})
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "one local one remote", args: map[string]any{"src_spec": "./a.txt", "dst_spec": "host-b@prod:/tmp/b.txt"}},
		{name: "both local", args: map[string]any{"src_spec": "./a.txt", "dst_spec": "./b.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := callTool(t, session, "jms_sftp_relay", tc.args)
			want := "ERROR: both src_spec and dst_spec must be remote <asset>[@server]:<path>"
			if got := onlyText(t, result); got != want {
				t.Errorf("jms_sftp_relay = %q, want %q", got, want)
			}
		})
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.openConfigCalls) != 0 || len(env.logins) != 0 || len(env.relayCalls) != 0 {
		t.Errorf("non-remote relay touched config/login/relay: open=%v logins=%d relay=%d",
			env.openConfigCalls, len(env.logins), len(env.relayCalls))
	}
}

func TestServeIOStreamsMCPAndReturnsOnCancel(t *testing.T) {
	// ServeIO is the stream-injectable form of Serve. Connect a real SDK
	// client over two byte streams and verify tools work without any writes to
	// process stdout.
	env := newFakeEnv()
	configPath := writeConfigFile(t, twoServerConfig)
	serverToClientR, serverToClientW := io.Pipe()
	clientToServerR, clientToServerW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- ServeIO(ctx, Options{
			ConfigPath: configPath,
			Deps:       env.deps(),
			Logger:     slog.New(slog.DiscardHandler),
		}, clientToServerR, serverToClientW)
	}()

	client := sdk.NewClient(&sdk.Implementation{Name: "jms-test-client", Version: "test"}, nil)
	clientSession, err := client.Connect(ctx, &sdk.IOTransport{
		Reader: io.NopCloser(serverToClientR),
		Writer: nopWriteCloser{Writer: clientToServerW},
	}, nil)
	if err != nil {
		t.Fatalf("client connect over ServeIO streams: %v", err)
	}

	var text string
	stdout := captureStdout(t, func() {
		text = onlyText(t, callTool(t, clientSession, "jms_config_list", map[string]any{}))
		onlyText(t, callTool(t, clientSession, "jms_ls", map[string]any{}))
		onlyText(t, callTool(t, clientSession, "jms_exec", map[string]any{
			"asset": "web-01", "command": "echo hi",
		}))
	})
	if stdout != "" {
		t.Errorf("ServeIO wrote non-protocol data to process stdout: %q", stdout)
	}
	if text != twoServerConfigOutput {
		t.Errorf("jms_config_list over ServeIO = %q, want %q", text, twoServerConfigOutput)
	}
	env.mu.Lock()
	loginCount := len(env.logins)
	env.mu.Unlock()
	if loginCount != 2 {
		t.Errorf("logins over ServeIO = %d, want 2 (ls and exec)", loginCount)
	}

	cancel()
	_ = serverToClientR.Close()
	_ = clientToServerW.Close()
	_ = serverToClientW.Close()
	_ = clientToServerR.Close()
	select {
	case err := <-serveDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("ServeIO returned %v, want nil or context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeIO did not return after context cancellation")
	}
}

// The small adapters below keep the concurrency test readable without
// importing the concrete types at every call site.
func jumpserverAsset(name, address, platform string) []jumpserver.Asset {
	return []jumpserver.Asset{{ID: "id-" + name, Name: name, Address: address, Platform: platform}}
}

func transportExecResult(stdout string) transport.ExecResult {
	return transport.ExecResult{Stdout: []byte(stdout)}
}
