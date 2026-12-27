package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// P2 live stdio MCP acceptance: the REAL CLI process
//
//	jms mcp --config <temp v1 config from JMS_TEST_*>
//
// is started over stdio and driven with the official MCP Go SDK client. Every
// tool call reaches the authorized real JumpServer. No fake MCP server or fake
// tool result is used; in-memory protocol tests in internal/mcp are regression
// only and are not acceptance evidence.
//
// Isolation:
//   - Gated by JMS_E2E=1 plus JMS_TEST_HOST/USERNAME/PASSWORD/OTP/ASSET; skips
//     before starting the process/network when any prerequisite is missing.
//   - Temp HOME/XDG + temp --config (v1 plaintext from env); no installed CLI
//     config, no keyring, no JMS_* env forwarded to the child. The child's
//     stdout is MCP protocol only; stderr is captured and scanned for secrets.
//   - Remote artifacts use the same unique `jms-p1-xfer-*` names as the P1
//     transfer tests and are removed ONLY by exact CLI-exec `rm -f` cleanup in
//     t.Cleanup (validated names, no wildcards).
//   - The MCP child is closed via the SDK transport with a bounded timeout and
//     killed on failure so tests can never hang.

// lockedBuffer is a goroutine-safe buffer for the MCP child's stderr.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mcpResultText extracts client-visible text content from a tool result.
func mcpResultText(t *testing.T, res *sdk.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("MCP tool returned a nil CallToolResult")
	}
	parts := make([]string, 0, len(res.Content))
	for _, content := range res.Content {
		if tc, ok := content.(*sdk.TextContent); ok {
			parts = append(parts, tc.Text)
			continue
		}
		data, err := json.Marshal(content)
		if err != nil {
			t.Fatalf("MCP tool returned non-text content that cannot be marshaled: %v", err)
		}
		parts = append(parts, string(data))
	}
	return strings.Join(parts, "\n")
}

// expectedMCPTools lists the exact seven tool names and their required
// arguments as exposed by the server contract.
var expectedMCPTools = map[string][]string{
	"jms_config_list":   {},
	"jms_ls":            {},
	"jms_resolve_asset": {"asset"},
	"jms_exec":          {"asset", "command"},
	"jms_sftp_upload":   {"src", "asset", "dst"},
	"jms_sftp_download": {"asset", "src", "dst"},
	"jms_sftp_relay":    {"src_spec", "dst_spec"},
}

// expectedMCPOptional lists optional argument names expected in each schema.
var expectedMCPOptional = map[string][]string{
	"jms_config_list":   {"config_path"},
	"jms_ls":            {"server", "keyword", "config_path"},
	"jms_resolve_asset": {"server", "config_path"},
	"jms_exec":          {"server", "config_path", "timeout"},
	"jms_sftp_upload":   {"server", "config_path"},
	"jms_sftp_download": {"server", "config_path"},
	"jms_sftp_relay":    {"config_path"},
}

func schemaStringSet(v any) map[string]bool {
	out := make(map[string]bool)
	switch list := v.(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok {
				out[s] = true
			}
		}
	case []string:
		for _, s := range list {
			out[s] = true
		}
	}
	return out
}

// TestLiveMCP is the real stdio MCP acceptance test. It starts one real
// `jms mcp --config <temp>` child, initializes the protocol, asserts exactly
// seven tools and their schemas, and exercises all seven tools against the
// real JumpServer: config list, ls (with and without keyword), resolve asset,
// exec with a unique marker, SFTP upload/download roundtrip, and same-asset
// SFTP relay. All remote paths are unique generated names cleaned up exactly.
func TestLiveMCP(t *testing.T) {
	lv := requireLiveP1(t, true)
	e := newTestEnv(t)
	lv.writeTempConfig(t, e)
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	requireBuilt(t)
	// Ensure the CLI actually exposes the mcp command before starting the
	// server; if it is missing this is a real blocker/mismatch, not a skip for
	// a live-enabled run. Keep the error redacted and explicit.
	help := e.run("mcp", "--help")
	if help.exitCode != 0 || strings.Contains(strings.ToLower(help.combined()), "unknown command") {
		t.Fatalf("jms mcp is not available in the current CLI (exit=%d); P2 live MCP cannot run. Help output (redacted):\n%s",
			help.exitCode, redact(help.combined(), e.secrets))
	}

	stderr := &lockedBuffer{}
	cmd := exec.Command(jmsBin, "mcp", "--config", e.configPath)
	cmd.Dir = e.dir
	cmd.Env = e.env
	cmd.Stderr = stderr

	client := sdk.NewClient(&sdk.Implementation{Name: "jms-p2-e2e", Version: "1.0"}, nil)
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 30*time.Second)
	session, err := client.Connect(connectCtx, &sdk.CommandTransport{
		Command:           cmd,
		TerminateDuration: 5 * time.Second,
	}, nil)
	connectCancel()
	if err != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		t.Fatalf("connect to real `jms mcp` over stdio failed: %v; stderr (redacted):\n%s", err, redact(stderr.String(), e.secrets))
	}

	var closeOnce sync.Once
	var closeErr error
	closeMCP := func() {
		closeOnce.Do(func() {
			done := make(chan error, 1)
			go func() { done <- session.Close() }()
			select {
			case closeErr = <-done:
			case <-time.After(15 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			}
			// Belt and braces: never leave the child alive after cleanup.
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	}
	var outputs []string
	var outputsMu sync.Mutex
	recordOutput := func(text string) {
		outputsMu.Lock()
		outputs = append(outputs, text)
		outputsMu.Unlock()
	}

	// Registered first so remote exact-path cleanups (registered later) run
	// before final stderr scanning, then the MCP child is closed/scanned.
	t.Cleanup(func() {
		closeMCP()
		stderrText := stderr.String()
		e.assertNoSecrets("live mcp stderr", stderrText)
		assertNoCredentialPatterns(t, "live mcp stderr", stderrText)
		outputsMu.Lock()
		for _, out := range outputs {
			e.assertNoSecrets("live mcp tool output", out)
			assertNoCredentialPatterns(t, "live mcp tool output", out)
		}
		outputsMu.Unlock()
		if closeErr != nil && !t.Failed() {
			t.Errorf("MCP session close returned an error: %v; stderr (redacted):\n%s", closeErr, redact(stderrText, e.secrets))
		}
	})

	callTool := func(t *testing.T, name string, args map[string]any, timeout time.Duration) (string, *sdk.CallToolResult) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("MCP CallTool %s protocol/transport error: %v; stderr (redacted):\n%s", name, err, redact(stderr.String(), e.secrets))
		}
		text := mcpResultText(t, res)
		recordOutput(text)
		return text, res
	}

	// 1) Initialize + tools/list: exactly the seven tools, correct schemas.
	t.Run("initialize_and_tools", func(t *testing.T) {
		initRes := session.InitializeResult()
		if initRes == nil || initRes.ServerInfo == nil {
			t.Fatalf("missing initialize result/serverInfo")
		}
		if initRes.ServerInfo.Name != "jms" {
			t.Errorf("serverInfo.name = %q, want jms", initRes.ServerInfo.Name)
		}
		if strings.TrimSpace(initRes.ServerInfo.Version) == "" {
			t.Errorf("serverInfo.version is empty")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		listed, err := session.ListTools(ctx, &sdk.ListToolsParams{})
		if err != nil {
			t.Fatalf("tools/list protocol error: %v", err)
		}
		got := make([]string, 0, len(listed.Tools))
		byName := make(map[string]*sdk.Tool, len(listed.Tools))
		for _, tool := range listed.Tools {
			got = append(got, tool.Name)
			byName[tool.Name] = tool
		}
		sort.Strings(got)
		want := make([]string, 0, len(expectedMCPTools))
		for name := range expectedMCPTools {
			want = append(want, name)
		}
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("tools/list returned %v, want exactly %v", got, want)
		}

		for name, wantRequired := range expectedMCPTools {
			tool := byName[name]
			if tool == nil {
				t.Errorf("tool %q missing", name)
				continue
			}
			if strings.TrimSpace(tool.Description) == "" {
				t.Errorf("tool %q has an empty description", name)
			}
			schema, ok := tool.InputSchema.(map[string]any)
			if !ok {
				t.Errorf("tool %q input schema is %T, want object map", name, tool.InputSchema)
				continue
			}
			props, _ := schema["properties"].(map[string]any)
			required := schemaStringSet(schema["required"])
			wantReq := make(map[string]bool, len(wantRequired))
			for _, r := range wantRequired {
				wantReq[r] = true
				if !required[r] {
					t.Errorf("tool %q schema: %q must be required", name, r)
				}
			}
			for r := range required {
				if !wantReq[r] {
					t.Errorf("tool %q schema: unexpected required property %q", name, r)
				}
			}
			for _, opt := range expectedMCPOptional[name] {
				if _, present := props[opt]; !present {
					t.Errorf("tool %q schema missing optional property %q", name, opt)
				}
				if required[opt] {
					t.Errorf("tool %q schema: optional property %q is required", name, opt)
				}
			}
			for prop := range props {
				if !wantReq[prop] {
					found := false
					for _, opt := range expectedMCPOptional[name] {
						if prop == opt {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("tool %q schema has unexpected property %q", name, prop)
					}
				}
			}
		}

		// No extra resources or prompts are exposed. A server without those
		// capabilities returns an error or an empty list; either is fine, any
		// actual item is not.
		if res, err := session.ListResources(ctx, &sdk.ListResourcesParams{}); err == nil && res != nil && len(res.Resources) > 0 {
			t.Errorf("unexpected resources exposed: %d", len(res.Resources))
		}
		if res, err := session.ListPrompts(ctx, &sdk.ListPromptsParams{}); err == nil && res != nil && len(res.Prompts) > 0 {
			t.Errorf("unexpected prompts exposed: %d", len(res.Prompts))
		}
	})

	// 2) jms_config_list: metadata only, default star, no keyring.
	t.Run("jms_config_list", func(t *testing.T) {
		text, res := callTool(t, "jms_config_list", map[string]any{}, 30*time.Second)
		if strings.HasPrefix(text, "ERROR:") {
			t.Fatalf("jms_config_list returned ERROR: %s", text)
		}
		if res.IsError {
			t.Errorf("jms_config_list set isError unexpectedly")
		}
		for _, want := range []string{"live", lv.host, lv.username} {
			if !strings.Contains(text, want) {
				t.Errorf("jms_config_list output missing %q:\n%s", want, text)
			}
		}
		var liveLine string
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "live") {
				liveLine = line
				break
			}
		}
		if !strings.Contains(liveLine, "*") {
			t.Errorf("jms_config_list default marker '*' not on live line: %q", liveLine)
		}
	})

	// 3) jms_ls: no-keyword list is non-empty; keyword search lists the
	// configured asset.
	t.Run("jms_ls", func(t *testing.T) {
		text, res := callTool(t, "jms_ls", map[string]any{}, 45*time.Second)
		if strings.HasPrefix(text, "ERROR:") {
			t.Fatalf("jms_ls returned ERROR: %s", text)
		}
		if res.IsError {
			t.Errorf("jms_ls set isError unexpectedly")
		}
		if strings.TrimSpace(text) == "" {
			t.Errorf("jms_ls returned empty output for the configured JumpServer")
		}
		// Keyword search (optional schema arg) must include the configured asset.
		kwText, _ := callTool(t, "jms_ls", map[string]any{"keyword": lv.asset}, 45*time.Second)
		if strings.HasPrefix(kwText, "ERROR:") {
			t.Fatalf("jms_ls keyword=%q returned ERROR: %s", lv.asset, kwText)
		}
		if !strings.Contains(kwText, lv.asset) {
			t.Errorf("jms_ls keyword=%q output missing the configured asset:\n%s", lv.asset, kwText)
		}
	})

	// 4) jms_resolve_asset: name/address/account/protocol for the configured asset.
	t.Run("jms_resolve_asset", func(t *testing.T) {
		text, _ := callTool(t, "jms_resolve_asset", map[string]any{"asset": lv.asset}, 45*time.Second)
		if strings.HasPrefix(text, "ERROR:") {
			t.Fatalf("jms_resolve_asset returned ERROR: %s", text)
		}
		fields := map[string]string{}
		for _, line := range strings.Split(text, "\n") {
			key, value, ok := strings.Cut(line, ": ")
			if ok {
				fields[key] = value
			}
		}
		for _, key := range []string{"name", "address", "account", "protocol"} {
			if strings.TrimSpace(fields[key]) == "" {
				t.Errorf("jms_resolve_asset output missing/empty %q field:\n%s", key, text)
			}
		}
		if fields["name"] != lv.asset {
			t.Errorf("jms_resolve_asset name = %q, want %q", fields["name"], lv.asset)
		}
	})

	// 5) jms_exec: harmless POSIX printf marker, real server command.
	t.Run("jms_exec", func(t *testing.T) {
		tail := randomHex(6)
		marker := "JMS-MCP-EXEC-" + tail
		// Split marker construction; small sleep lets KoKo flush (P0-L1).
		command := "printf '\\nJMS-MCP-EXEC-%s\\n' " + tail + "; sleep 0.3"
		text, res := callTool(t, "jms_exec", map[string]any{
			"asset":   lv.asset,
			"command": command,
			"timeout": 25,
		}, 60*time.Second)
		if strings.HasPrefix(text, "ERROR:") {
			t.Fatalf("jms_exec returned ERROR: %s", text)
		}
		if res.IsError {
			t.Errorf("jms_exec set isError unexpectedly")
		}
		if !strings.Contains(text, marker) {
			t.Errorf("jms_exec output missing marker %q:\n%s", marker, text)
		}
	})

	// 6) jms_exec clean error case: timeout <= 0 returns ERROR text without
	// crashing the MCP process; a following config_list still works.
	t.Run("jms_exec_invalid_timeout_error_text", func(t *testing.T) {
		text, _ := callTool(t, "jms_exec", map[string]any{
			"asset":   lv.asset,
			"command": "true",
			"timeout": 0,
		}, 30*time.Second)
		if !strings.HasPrefix(text, "ERROR:") {
			t.Errorf("jms_exec timeout=0 should return ERROR text, got: %q", text)
		}
		// Server must remain healthy after a tool-level error.
		alive, _ := callTool(t, "jms_config_list", map[string]any{}, 30*time.Second)
		if strings.HasPrefix(alive, "ERROR:") || !strings.Contains(alive, "live") {
			t.Errorf("MCP server unhealthy after tool error; config list returned: %q", alive)
		}
	})

	// 7) jms_sftp_upload + jms_sftp_download: unique remote file, random
	// bytes, default md5 verification; cleanup exact remote file.
	t.Run("jms_sftp_upload_download_roundtrip", func(t *testing.T) {
		remoteFile := uniqueTransferRemoteName("mcp-file")
		registerGeneratedRemoteCleanup(t, e, lv, remoteFile, false)
		localSrc := filepath.Join(t.TempDir(), "mcp-upload-"+randomHex(4)+".bin")
		payload := randomTestBytes(t, 8192)
		writeLocalTestFile(t, localSrc, payload)

		upText, _ := callTool(t, "jms_sftp_upload", map[string]any{
			"src":   localSrc,
			"asset": lv.asset,
			"dst":   remoteFile,
		}, 120*time.Second)
		if strings.HasPrefix(upText, "ERROR:") {
			t.Fatalf("jms_sftp_upload returned ERROR: %s", upText)
		}
		wantUp := fmt.Sprintf("OK: uploaded %s -> %s:%s", localSrc, lv.asset, remoteFile)
		if upText != wantUp {
			t.Errorf("jms_sftp_upload text = %q, want %q", upText, wantUp)
		}

		localDst := filepath.Join(t.TempDir(), "mcp-download-"+randomHex(4)+".bin")
		downText, _ := callTool(t, "jms_sftp_download", map[string]any{
			"asset": lv.asset,
			"src":   remoteFile,
			"dst":   localDst,
		}, 120*time.Second)
		if strings.HasPrefix(downText, "ERROR:") {
			t.Fatalf("jms_sftp_download returned ERROR: %s", downText)
		}
		wantDown := fmt.Sprintf("OK: downloaded %s:%s -> %s", lv.asset, remoteFile, localDst)
		if downText != wantDown {
			t.Errorf("jms_sftp_download text = %q, want %q", downText, wantDown)
		}
		got := readLocalTestFile(t, localDst)
		if !bytes.Equal(got, payload) {
			t.Errorf("MCP SFTP roundtrip mismatch: downloaded %d bytes, want %d", len(got), len(payload))
		}
	})

	// 8) jms_sftp_relay: same-asset unique src/dst; upload via MCP, relay via
	// MCP, download via MCP, compare bytes; cleanup both exact files.
	t.Run("jms_sftp_relay", func(t *testing.T) {
		remoteSrc := uniqueTransferRemoteName("mcp-relay-src")
		remoteDst := uniqueTransferRemoteName("mcp-relay-dst")
		registerGeneratedRemoteCleanup(t, e, lv, remoteSrc, false)
		registerGeneratedRemoteCleanup(t, e, lv, remoteDst, false)

		localSrc := filepath.Join(t.TempDir(), "mcp-relay-src-"+randomHex(4)+".bin")
		payload := randomTestBytes(t, 4096)
		writeLocalTestFile(t, localSrc, payload)

		upText, _ := callTool(t, "jms_sftp_upload", map[string]any{
			"src":   localSrc,
			"asset": lv.asset,
			"dst":   remoteSrc,
		}, 120*time.Second)
		if strings.HasPrefix(upText, "ERROR:") {
			t.Fatalf("jms_sftp_upload (relay source) returned ERROR: %s", upText)
		}

		srcSpec := lv.asset + "@live:" + remoteSrc
		dstSpec := lv.asset + "@live:" + remoteDst
		relayText, _ := callTool(t, "jms_sftp_relay", map[string]any{
			"src_spec": srcSpec,
			"dst_spec": dstSpec,
		}, 150*time.Second)
		if strings.HasPrefix(relayText, "ERROR:") {
			t.Fatalf("jms_sftp_relay returned ERROR: %s", relayText)
		}
		wantRelay := fmt.Sprintf("OK: relayed %s -> %s", srcSpec, dstSpec)
		if relayText != wantRelay {
			t.Errorf("jms_sftp_relay text = %q, want %q", relayText, wantRelay)
		}

		localDst := filepath.Join(t.TempDir(), "mcp-relay-dst-"+randomHex(4)+".bin")
		downText, _ := callTool(t, "jms_sftp_download", map[string]any{
			"asset": lv.asset,
			"src":   remoteDst,
			"dst":   localDst,
		}, 120*time.Second)
		if strings.HasPrefix(downText, "ERROR:") {
			t.Fatalf("jms_sftp_download (relay destination) returned ERROR: %s", downText)
		}
		got := readLocalTestFile(t, localDst)
		if !bytes.Equal(got, payload) {
			t.Errorf("MCP SFTP relay mismatch: downloaded %d bytes, want %d", len(got), len(payload))
		}
	})

	// Explicit shutdown so Close errors are reported and stderr is final before
	// scanning; t.Cleanup remains the fallback if a subtest failed early.
	closeMCP()
	if closeErr != nil {
		t.Errorf("MCP session close returned an error: %v; stderr (redacted):\n%s", closeErr, redact(stderr.String(), e.secrets))
	}
	stderrText := stderr.String()
	e.assertNoSecrets("live mcp stderr", stderrText)
	assertNoCredentialPatterns(t, "live mcp stderr", stderrText)

	// The MCP server must not mutate the temp config; 0600 preserved.
	assertTempConfigUnchanged(t, e, before, beforeMode)
}
