package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// startWithConfig is a small helper for tests that need an explicit config.
func startWithConfig(t *testing.T, env *fakeEnv, configPath string) *sdk.ClientSession {
	t.Helper()
	return startTestServer(t, env, func(opts *Options) {
		opts.ConfigPath = configPath
	})
}

func TestConfigListFormattingAndMetadataOnly(t *testing.T) {
	env := newFakeEnv()
	configPath := writeConfigFile(t, twoServerConfig)
	session := startWithConfig(t, env, configPath)

	text := onlyText(t, callTool(t, session, "jms_config_list", nil))
	if text != twoServerConfigOutput {
		t.Errorf("jms_config_list = %q, want %q", text, twoServerConfigOutput)
	}
	for _, secret := range []string{prodPassword, prodOTP, devPassword} {
		requireNotContains(t, "jms_config_list output", text, secret)
	}

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.logins) != 0 {
		t.Errorf("jms_config_list performed %d logins; it must only read metadata", len(env.logins))
	}
	if len(env.openConfigCalls) != 1 || env.openConfigCalls[0] != configPath {
		t.Errorf("config opens = %v, want [%s]", env.openConfigCalls, configPath)
	}
}

func TestConfigListLongValuesAreNotTruncated(t *testing.T) {
	config := `version: 1.0
default: zeta
servers:
  alpha:
    host: a.example.com
    username: ann
    password: alpha-password
  zeta:
    host: z.example.com
    username: zed
    password: zeta-password
  very-long-alias-name-exceeding:
    host: host-that-is-longer-than-thirty-two-characters.example.com
    username: user-longer-than-sixteen-chars
    password: long-password
`
	env := newFakeEnv()
	session := startWithConfig(t, env, writeConfigFile(t, config))
	want := "alpha            a.example.com                    ann\n" +
		"very-long-alias-name-exceeding host-that-is-longer-than-thirty-two-characters.example.com user-longer-than-sixteen-chars\n" +
		"zeta             z.example.com                    zed              *"
	text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
	if text != want {
		t.Errorf("jms_config_list = %q, want %q", text, want)
	}
}

func TestConfigListEmptyAndErrors(t *testing.T) {
	t.Run("empty config", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, "version: 2.0\nservers: {}\n")
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
		if text != "No servers configured." {
			t.Errorf("jms_config_list = %q, want No servers configured.", text)
		}
		if len(env.logins) != 0 {
			t.Error("empty config list must not log in")
		}
	})

	t.Run("missing config", func(t *testing.T) {
		env := newFakeEnv()
		missing := t.TempDir() + "/absent.yaml"
		session := startWithConfig(t, env, missing)
		text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
		if !strings.HasPrefix(text, "ERROR: ") {
			t.Errorf("jms_config_list = %q, want ERROR prefix", text)
		}
		requireContains(t, "error text", text, "config file not found")
		requireContains(t, "error text", text, missing)
		if len(env.logins) != 0 {
			t.Error("missing config list must not log in")
		}
	})

	t.Run("config store open error", func(t *testing.T) {
		env := newFakeEnv()
		env.openConfig = func(string) (*config.Store, error) {
			return nil, errors.New("store unavailable")
		}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
		if want := "ERROR: open config: store unavailable"; text != want {
			t.Errorf("jms_config_list = %q, want %q", text, want)
		}
		if len(env.logins) != 0 {
			t.Error("config open error must not log in")
		}
	})

	t.Run("explicit config_path overrides default", func(t *testing.T) {
		env := newFakeEnv()
		firstPath := writeConfigFile(t, twoServerConfig)
		second := `version: 1.0
default: other
servers:
  other:
    host: other.example.com
    username: oscar
    password: other-password
`
		secondPath := writeConfigFile(t, second)
		session := startWithConfig(t, env, firstPath)
		text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{
			"config_path": secondPath,
		}))
		requireContains(t, "jms_config_list", text, "other.example.com")
		requireContains(t, "jms_config_list", text, "oscar")
		requireNotContains(t, "jms_config_list", text, "jms.example.com")
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.openConfigCalls) != 1 || env.openConfigCalls[0] != secondPath {
			t.Errorf("config opens = %v, want [%s]", env.openConfigCalls, secondPath)
		}
	})
}

func TestConfigListReadsMetadataOnlyWithoutKeyring(t *testing.T) {
	// A keyring-backed v2 config. Loading metadata must not call the keyring;
	// resolving this server would call Keyring.Get.
	configYAML := `version: 2.0
default: kr
servers:
  kr:
    id: kr-server-id
    host: keyring.example.com
    username: carol
    credential_backend: keyring
`
	configPath := writeConfigFile(t, configYAML)
	keyring := &noKeyring{}
	env := newFakeEnv()
	env.openConfig = func(path string) (*config.Store, error) {
		return config.OpenWithKeyring(path, keyring)
	}
	session := startWithConfig(t, env, configPath)

	want := "kr               keyring.example.com              carol            *"
	text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
	if text != want {
		t.Errorf("jms_config_list = %q, want %q", text, want)
	}
	if calls := keyring.callCount(); calls != 0 {
		t.Errorf("keyring was accessed %d times by jms_config_list: %v", calls, keyring.calls)
	}
	if len(env.logins) != 0 {
		t.Errorf("jms_config_list performed %d logins", len(env.logins))
	}
}

func TestLSListAndSearch(t *testing.T) {
	t.Run("list and search arguments", func(t *testing.T) {
		env := newFakeEnv()
		env.assets = []jumpserver.Asset{
			{ID: "a1", Name: "web-01", Address: "10.0.0.11", Platform: "Linux"},
			{ID: "a2", Name: "db-01", Address: "10.0.0.12", Platform: "Ubuntu"},
		}
		configPath := writeConfigFile(t, twoServerConfig)
		session := startWithConfig(t, env, configPath)

		want := "web-01  10.0.0.11  Linux\ndb-01  10.0.0.12  Ubuntu"
		if got := onlyText(t, callTool(t, session, "jms_ls", map[string]any{})); got != want {
			t.Errorf("jms_ls list = %q, want %q", got, want)
		}
		if got := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"keyword": "web"})); got != want {
			t.Errorf("jms_ls search = %q, want %q", got, want)
		}
		if got := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"keyword": ""})); got != want {
			t.Errorf("jms_ls empty keyword = %q, want %q", got, want)
		}

		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.listCalls) != 3 {
			t.Fatalf("list calls = %d, want 3", len(env.listCalls))
		}
		wantKeywords := []string{"", "web", ""}
		for i, call := range env.listCalls {
			if call.keyword != wantKeywords[i] {
				t.Errorf("list call %d keyword = %q, want %q", i, call.keyword, wantKeywords[i])
			}
			if call.limit != 50 {
				t.Errorf("list call %d limit = %d, want default 50", i, call.limit)
			}
			if call.server != "prod" {
				t.Errorf("list call %d server = %q, want prod", i, call.server)
			}
			if call.session != env.logins[i].session {
				t.Errorf("list call %d did not use the session from its own login", i)
			}
		}
		if len(env.logins) != 3 {
			t.Errorf("logins = %d, want one fresh login per call", len(env.logins))
		}
		for i, login := range env.logins {
			if login.server.Name != "prod" || login.server.Host != "jms.example.com" ||
				login.server.Username != "alice" || login.server.Password != prodPassword {
				t.Errorf("login %d server = %+v, want resolved default prod", i, login.server)
			}
			if login.opts.MFA != nil {
				t.Errorf("login %d installed an interactive MFA provider", i)
			}
			if login.opts.HTTPClient != nil || login.opts.RequestTimeout != 0 {
				t.Errorf("login %d options = %+v, want zero MFA/HTTP options", i, login.opts)
			}
		}
	})

	t.Run("empty result", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		if got := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"keyword": "nope"})); got != "No assets found." {
			t.Errorf("jms_ls = %q, want No assets found.", got)
		}
	})

	t.Run("search results are not truncated by the default limit", func(t *testing.T) {
		env := newFakeEnv()
		// A keyword search returns all pages. The adapter passes limit 50 but
		// must not impose its own cap on top of the session contract.
		for i := 0; i < 60; i++ {
			env.assets = append(env.assets, jumpserver.Asset{
				ID:       fmt.Sprintf("bulk-%02d", i),
				Name:     fmt.Sprintf("bulk-%02d", i),
				Address:  fmt.Sprintf("10.1.0.%d", i+1),
				Platform: "Linux",
			})
		}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"keyword": "bulk"}))
		lines := strings.Split(text, "\n")
		if len(lines) != 60 {
			t.Fatalf("jms_ls search returned %d lines, want all 60", len(lines))
		}
		if lines[0] != "bulk-00  10.1.0.1  Linux" || lines[59] != "bulk-59  10.1.0.60  Linux" {
			t.Errorf("jms_ls search first/last = %q / %q", lines[0], lines[59])
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.listCalls) != 1 || env.listCalls[0].keyword != "bulk" || env.listCalls[0].limit != 50 {
			t.Errorf("list call = %+v, want keyword bulk with default limit 50", env.listCalls)
		}
	})

	t.Run("explicit and empty server selection", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		onlyText(t, callTool(t, session, "jms_ls", map[string]any{"server": "dev"}))
		onlyText(t, callTool(t, session, "jms_ls", map[string]any{"server": ""}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 {
			t.Fatalf("logins = %d, want 2", len(env.logins))
		}
		dev := env.logins[0].server
		if dev.Name != "dev" || dev.Host != "dev.example.com" || dev.Username != "bob" || dev.Password != devPassword {
			t.Errorf("explicit dev server = %+v, want resolved dev", dev)
		}
		if env.logins[1].server.Name != "prod" {
			t.Errorf("empty server alias selected %q, want default prod", env.logins[1].server.Name)
		}
	})

	t.Run("list error", func(t *testing.T) {
		env := newFakeEnv()
		env.listErr = errors.New("list exploded")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		want := `ERROR: list assets on server "prod": list exploded`
		if text != want {
			t.Errorf("jms_ls error = %q, want %q", text, want)
		}
	})

	t.Run("login error prevents listing", func(t *testing.T) {
		env := newFakeEnv()
		env.loginErr = errors.New("bad credentials")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		want := `ERROR: authenticate to server "prod": bad credentials`
		if text != want {
			t.Errorf("jms_ls login error = %q, want %q", text, want)
		}
		if len(env.listCalls) != 0 {
			t.Error("ListAssets ran after login failed")
		}
	})

	t.Run("unknown server", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"server": "nope"}))
		requireContains(t, "error text", text, `server "nope" not found`)
		requireContains(t, "error text", text, "available: dev, prod")
		if len(env.logins) != 0 {
			t.Error("unknown server triggered login")
		}
	})

	t.Run("no default server", func(t *testing.T) {
		env := newFakeEnv()
		config := `version: 1.0
default: ""
servers:
  lone:
    host: lone.example.com
    username: lena
    password: lone-password
`
		session := startWithConfig(t, env, writeConfigFile(t, config))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		requireContains(t, "error text", text, "no default server is configured")
		requireContains(t, "error text", text, "jms config add")
		if len(env.logins) != 0 {
			t.Error("missing default server triggered login")
		}
	})
}

func TestResolveAssetTextAndArguments(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveFn = func(_ *fakeSession, name, account, protocol string) (jumpserver.Asset, error) {
			return jumpserver.Asset{
				ID: "a1", Name: name, Address: "10.0.0.1",
				Account: "@USER", Protocol: "ssh", Platform: "Linux",
			}, nil
		}
		configPath := writeConfigFile(t, twoServerConfig)
		session := startWithConfig(t, env, configPath)

		text := onlyText(t, callTool(t, session, "jms_resolve_asset", map[string]any{"asset": "web-01"}))
		want := "name: web-01\naddress: 10.0.0.1\naccount: @USER\nprotocol: ssh"
		if text != want {
			t.Errorf("jms_resolve_asset = %q, want %q", text, want)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "prod" {
			t.Fatalf("logins = %+v, want one login to prod", env.logins)
		}
		if len(env.resolveLog) != 1 {
			t.Fatalf("resolve calls = %d, want 1", len(env.resolveLog))
		}
		call := env.resolveLog[0]
		if call.asset != "web-01" || call.account != "" || call.protocol != "" {
			t.Errorf("resolve args = %+v, want asset web-01 with no account/protocol override", call)
		}
		if call.server != "prod" || call.session != env.logins[0].session {
			t.Errorf("resolve did not use the fresh prod session: %+v", call)
		}
	})

	t.Run("explicit server", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		onlyText(t, callTool(t, session, "jms_resolve_asset", map[string]any{
			"asset": "db-01", "server": "dev",
		}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "dev" {
			t.Fatalf("logins = %+v, want one login to dev", env.logins)
		}
		if len(env.resolveLog) != 1 || env.resolveLog[0].server != "dev" || env.resolveLog[0].asset != "db-01" {
			t.Errorf("resolve calls = %+v, want db-01 on dev", env.resolveLog)
		}
	})

	t.Run("asset not found", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveErr = &jumpserver.AssetNotFoundError{Name: "missing"}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_resolve_asset", map[string]any{"asset": "missing"}))
		want := `ERROR: asset "missing" not found on server "prod": No asset found matching 'missing'.`
		if text != want {
			t.Errorf("jms_resolve_asset error = %q, want %q", text, want)
		}
	})

	t.Run("resolve error", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveErr = errors.New("detail request failed")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_resolve_asset", map[string]any{"asset": "web-01"}))
		want := `ERROR: resolve asset "web-01" on server "prod": detail request failed`
		if text != want {
			t.Errorf("jms_resolve_asset error = %q, want %q", text, want)
		}
	})
}

// assertDefaultTransferOptions verifies the adapter passed library-default
// transfer options: no forced chroot, verification on, no overrides.
func assertDefaultTransferOptions(t *testing.T, opts transfer.Options) {
	t.Helper()
	if !reflect.DeepEqual(opts, transfer.Options{}) {
		t.Errorf("transfer options = %+v, want zero Options (library defaults)", opts)
	}
	if opts.NoVerify {
		t.Error("verification must stay enabled by default")
	}
	if opts.Chroot != "" {
		t.Errorf("chroot = %q, want library default (no translation)", opts.Chroot)
	}
}

func TestExecSuccessAndTimeoutDefaults(t *testing.T) {
	env := newFakeEnv()
	env.execResult = transportResult("  hello\nworld\n\n", "warn-on-stderr\n", 0)
	configPath := writeConfigFile(t, twoServerConfig)
	session := startWithConfig(t, env, configPath)

	before := time.Now()
	text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
		"asset": "web-01", "command": "uname -a",
	}))
	after := time.Now()
	if text != "hello\nworld" {
		t.Errorf("jms_exec text = %q, want trimmed stdout without stderr", text)
	}

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.logins) != 1 || env.logins[0].server.Name != "prod" {
		t.Fatalf("logins = %+v, want one fresh login to prod", env.logins)
	}
	if len(env.resolveLog) != 1 {
		t.Fatalf("resolve calls = %d, want 1", len(env.resolveLog))
	}
	if call := env.resolveLog[0]; call.asset != "web-01" || call.account != "" || call.protocol != "" ||
		call.session != env.logins[0].session || call.server != "prod" {
		t.Errorf("resolve call = %+v, want web-01 with no overrides on the fresh prod session", call)
	}
	if len(env.openCalls) != 1 {
		t.Fatalf("open calls = %d, want 1", len(env.openCalls))
	}
	open := env.openCalls[0]
	if open.backend != "auto" {
		t.Errorf("OpenBackend backend = %q, want auto", open.backend)
	}
	if open.session != env.logins[0].session || open.asset.Name != "web-01" {
		t.Errorf("OpenBackend received session=%p asset=%q, want fresh session and resolved web-01", open.session, open.asset.Name)
	}
	if len(env.terminals) != 1 {
		t.Fatalf("terminals = %d, want 1", len(env.terminals))
	}
	terminal := env.terminals[0]
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	if terminal.execCalls != 1 {
		t.Fatalf("Execute calls = %d, want 1", terminal.execCalls)
	}
	if terminal.commands[0] != "uname -a" {
		t.Errorf("remote command = %q, want uname -a", terminal.commands[0])
	}
	const wantTimeout = 30 * time.Second
	if terminal.timeouts[0] != wantTimeout {
		t.Errorf("Execute timeout = %v, want default %v", terminal.timeouts[0], wantTimeout)
	}
	if !terminal.hasDeadline[0] {
		t.Error("Execute context has no deadline; overall timeout was not applied")
	} else if d := terminal.deadlines[0]; d.Before(before.Add(wantTimeout-100*time.Millisecond)) ||
		d.After(after.Add(wantTimeout+100*time.Millisecond)) {
		t.Errorf("Execute deadline = %v, want about %v from now", d, wantTimeout)
	}
	if !terminal.closed || terminal.closeCalls != 1 {
		t.Errorf("terminal closed=%v closeCalls=%d, want exactly one Close", terminal.closed, terminal.closeCalls)
	}
}

func TestExecTimeoutOverride(t *testing.T) {
	env := newFakeEnv()
	env.execResult = transportResult("ok\n", "", 0)
	session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))

	before := time.Now()
	onlyText(t, callTool(t, session, "jms_exec", map[string]any{
		"asset": "web-01", "command": "sleep 6", "timeout": 7,
	}))
	after := time.Now()

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.terminals) != 1 {
		t.Fatalf("terminals = %d, want 1", len(env.terminals))
	}
	terminal := env.terminals[0]
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	const wantTimeout = 7 * time.Second
	if terminal.timeouts[0] != wantTimeout {
		t.Errorf("Execute timeout = %v, want %v", terminal.timeouts[0], wantTimeout)
	}
	if !terminal.hasDeadline[0] {
		t.Fatal("Execute context has no deadline")
	}
	if d := terminal.deadlines[0]; d.Before(before.Add(wantTimeout-100*time.Millisecond)) ||
		d.After(after.Add(wantTimeout+100*time.Millisecond)) {
		t.Errorf("Execute deadline = %v, want about %v from now", d, wantTimeout)
	}
}

func TestExecNonZeroExitAndWSMergedOutput(t *testing.T) {
	t.Run("non-zero exit returns output without ERROR", func(t *testing.T) {
		env := newFakeEnv()
		env.execResult = transportResult("out42\n", "err42\n", 42)
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "exit 42",
		}))
		if text != "out42" {
			t.Errorf("jms_exec nonzero = %q, want captured stdout without ERROR", text)
		}
		requireNotContains(t, "jms_exec nonzero", text, "ERROR")
		requireNotContains(t, "jms_exec nonzero", text, "err42")
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.terminals) != 1 || !env.terminals[0].closed {
			t.Error("terminal was not closed after non-zero exit")
		}
	})

	t.Run("websocket merged output is returned", func(t *testing.T) {
		env := newFakeEnv()
		env.terminalName = "ws"
		env.execResult = transportResult("ws-out\nws-err\n", "", 0)
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "echo hi",
		}))
		if text != "ws-out\nws-err" {
			t.Errorf("jms_exec ws = %q, want merged terminal stream trimmed", text)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.terminals) != 1 || env.terminals[0].backend != "ws" {
			t.Errorf("terminals = %+v, want one ws terminal", env.terminals)
		}
	})

	t.Run("empty output", func(t *testing.T) {
		env := newFakeEnv()
		env.execResult = transportResult(" \n\t\n", "", 0)
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		if got := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "true",
		})); got != "" {
			t.Errorf("jms_exec empty output = %q, want empty string", got)
		}
	})
}

func TestExecErrors(t *testing.T) {
	t.Run("backend open error", func(t *testing.T) {
		env := newFakeEnv()
		env.openErr = errors.New("ssh handshake refused")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "id",
		}))
		want := `ERROR: open auto terminal for asset "web-01" on server "prod": ssh handshake refused`
		if text != want {
			t.Errorf("jms_exec open error = %q, want %q", text, want)
		}
		if len(env.terminals) != 0 {
			t.Error("terminal created despite OpenBackend error")
		}
		if len(env.logins) != 1 || len(env.resolveLog) != 1 {
			t.Errorf("login=%d resolve=%d, want 1 each before backend open", len(env.logins), len(env.resolveLog))
		}
	})

	t.Run("execute error closes terminal and returns ERROR", func(t *testing.T) {
		env := newFakeEnv()
		env.execErr = errors.New("command timed out after 30s")
		env.execResult = transportResult("partial\n", "", 0)
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "sleep 100",
		}))
		want := `ERROR: execute command on "web-01": command timed out after 30s`
		if text != want {
			t.Errorf("jms_exec execute error = %q, want %q", text, want)
		}
		requireNotContains(t, "jms_exec execute error", text, "partial")
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.terminals) != 1 {
			t.Fatalf("terminals = %d, want 1", len(env.terminals))
		}
		terminal := env.terminals[0]
		terminal.mu.Lock()
		defer terminal.mu.Unlock()
		if terminal.execCalls != 1 || !terminal.closed || terminal.closeCalls != 1 {
			t.Errorf("execCalls=%d closed=%v closeCalls=%d, want one execute and one Close",
				terminal.execCalls, terminal.closed, terminal.closeCalls)
		}
	})

	t.Run("invalid timeouts fail before config or network", func(t *testing.T) {
		cases := []struct {
			name    string
			timeout int
			want    string
		}{
			{name: "zero", timeout: 0, want: "ERROR: invalid timeout 0: must be a positive number of seconds"},
			{name: "negative", timeout: -5, want: "ERROR: invalid timeout -5: must be a positive number of seconds"},
		}
		if strconv.IntSize == 64 {
			cases = append(cases, struct {
				name    string
				timeout int
				want    string
			}{name: "too large", timeout: 10_000_000_000, want: "ERROR: invalid timeout 10000000000: too large"})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				env := newFakeEnv()
				session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
				text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
					"asset": "web-01", "command": "id", "timeout": tc.timeout,
				}))
				if text != tc.want {
					t.Errorf("jms_exec invalid timeout = %q, want %q", text, tc.want)
				}
				env.mu.Lock()
				defer env.mu.Unlock()
				if len(env.openConfigCalls) != 0 || len(env.logins) != 0 || len(env.openCalls) != 0 {
					t.Errorf("invalid timeout touched config/login/backend: openConfig=%v logins=%d open=%d",
						env.openConfigCalls, len(env.logins), len(env.openCalls))
				}
			})
		}
	})
}

func TestSFTPUploadRouting(t *testing.T) {
	t.Run("default server and spec mapping", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveFn = func(_ *fakeSession, name, account, protocol string) (jumpserver.Asset, error) {
			return jumpserver.Asset{
				ID: "a1", Name: name, Address: "10.0.0.1",
				Account: "@USER", Protocol: "ssh",
			}, nil
		}
		configPath := writeConfigFile(t, twoServerConfig)
		session := startWithConfig(t, env, configPath)

		text := onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./local.txt", "asset": "web-01", "dst": "/tmp/remote.txt",
		}))
		if want := "OK: uploaded ./local.txt -> web-01:/tmp/remote.txt"; text != want {
			t.Errorf("jms_sftp_upload = %q, want %q", text, want)
		}

		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "prod" {
			t.Fatalf("logins = %+v, want one fresh login to default prod", env.logins)
		}
		if len(env.resolveLog) != 1 {
			t.Fatalf("resolve calls = %d, want 1", len(env.resolveLog))
		}
		if call := env.resolveLog[0]; call.asset != "web-01" || call.account != "" || call.protocol != "" ||
			call.server != "prod" || call.session != env.logins[0].session {
			t.Errorf("resolve call = %+v, want web-01 on fresh prod session with no overrides", call)
		}
		if len(env.directCalls) != 1 {
			t.Fatalf("Direct calls = %d, want 1", len(env.directCalls))
		}
		direct := env.directCalls[0]
		wantSpec := transfer.TransferSpec{
			Asset: "web-01", Server: "", RemotePath: "/tmp/remote.txt",
			LocalPath: "./local.txt", IsUpload: true,
		}
		if direct.spec != wantSpec {
			t.Errorf("Direct spec = %+v, want %+v", direct.spec, wantSpec)
		}
		assertDefaultTransferOptions(t, direct.opts)
		if direct.session != env.logins[0].session {
			t.Error("Direct did not receive the fresh authenticated session")
		}
		if direct.asset.Name != "web-01" || direct.asset.Address != "10.0.0.1" ||
			direct.asset.Account != "@USER" || direct.asset.Protocol != "ssh" {
			t.Errorf("Direct asset = %+v, want resolved asset", direct.asset)
		}
		if len(env.openCalls) != 0 || len(env.relayCalls) != 0 {
			t.Error("upload used backend or relay; it must use transfer.Direct only")
		}
	})

	t.Run("explicit server", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, twoServerConfig)
		session := startWithConfig(t, env, configPath)
		onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./a.bin", "asset": "web-01", "dst": "/data/a.bin", "server": "dev",
		}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "dev" {
			t.Fatalf("logins = %+v, want one login to dev", env.logins)
		}
		if len(env.directCalls) != 1 {
			t.Fatalf("Direct calls = %d, want 1", len(env.directCalls))
		}
		if got := env.directCalls[0].spec.Server; got != "dev" {
			t.Errorf("spec.Server = %q, want dev", got)
		}
		if env.directCalls[0].session != env.logins[0].session {
			t.Error("Direct did not receive the dev session")
		}
	})

	t.Run("transfer error", func(t *testing.T) {
		env := newFakeEnv()
		env.directErr = errors.New("remote disk full")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./local.txt", "asset": "web-01", "dst": "/tmp/remote.txt",
		}))
		want := "ERROR: sftp upload: remote disk full"
		if text != want {
			t.Errorf("jms_sftp_upload error = %q, want %q", text, want)
		}
		requireNotContains(t, "error text", text, "OK:")
	})

	t.Run("resolve error prevents transfer", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveErr = &jumpserver.AssetNotFoundError{Name: "web-01"}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./local.txt", "asset": "web-01", "dst": "/tmp/remote.txt",
		}))
		requireContains(t, "error text", text, `asset "web-01" not found on server "prod"`)
		if len(env.directCalls) != 0 {
			t.Error("Direct ran despite asset resolution failure")
		}
	})

	t.Run("login error prevents transfer", func(t *testing.T) {
		env := newFakeEnv()
		env.loginErr = errors.New("login refused")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./local.txt", "asset": "web-01", "dst": "/tmp/remote.txt",
		}))
		requireContains(t, "error text", text, "login refused")
		if len(env.resolveLog) != 0 || len(env.directCalls) != 0 {
			t.Error("resolve or Direct ran after login failure")
		}
	})
}

func TestSFTPDownloadRouting(t *testing.T) {
	t.Run("default server and spec mapping", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_download", map[string]any{
			"asset": "web-01", "src": "/tmp/data.csv", "dst": "./data.csv",
		}))
		if want := "OK: downloaded web-01:/tmp/data.csv -> ./data.csv"; text != want {
			t.Errorf("jms_sftp_download = %q, want %q", text, want)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.directCalls) != 1 {
			t.Fatalf("Direct calls = %d, want 1", len(env.directCalls))
		}
		direct := env.directCalls[0]
		wantSpec := transfer.TransferSpec{
			Asset: "web-01", Server: "", RemotePath: "/tmp/data.csv",
			LocalPath: "./data.csv", IsUpload: false,
		}
		if direct.spec != wantSpec {
			t.Errorf("Direct spec = %+v, want %+v", direct.spec, wantSpec)
		}
		assertDefaultTransferOptions(t, direct.opts)
		if len(env.logins) != 1 || direct.session != env.logins[0].session {
			t.Error("download did not use one fresh session")
		}
		if env.logins[0].server.Name != "prod" {
			t.Errorf("download server = %q, want default prod", env.logins[0].server.Name)
		}
	})

	t.Run("explicit server", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		onlyText(t, callTool(t, session, "jms_sftp_download", map[string]any{
			"asset": "web-01", "src": "/tmp/data.csv", "dst": "./data.csv", "server": "dev",
		}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "dev" {
			t.Fatalf("logins = %+v, want one login to dev", env.logins)
		}
		if len(env.directCalls) != 1 || env.directCalls[0].spec.Server != "dev" {
			t.Errorf("direct calls = %+v, want one with spec.Server dev", env.directCalls)
		}
	})

	t.Run("transfer error", func(t *testing.T) {
		env := newFakeEnv()
		env.directErr = errors.New("remote file vanished")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_download", map[string]any{
			"asset": "web-01", "src": "/tmp/data.csv", "dst": "./data.csv",
		}))
		want := "ERROR: sftp download: remote file vanished"
		if text != want {
			t.Errorf("jms_sftp_download error = %q, want %q", text, want)
		}
	})

	t.Run("resolve error prevents transfer", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveErr = errors.New("resolve failed")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_download", map[string]any{
			"asset": "web-01", "src": "/tmp/data.csv", "dst": "./data.csv",
		}))
		requireContains(t, "error text", text, "resolve failed")
		if len(env.directCalls) != 0 {
			t.Error("Direct ran despite resolve failure")
		}
	})
}

func TestSFTPRelayRouting(t *testing.T) {
	t.Run("explicit different servers", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, twoServerConfig)
		session := startWithConfig(t, env, configPath)
		srcSpec := "host-a@prod:/tmp/a.txt"
		dstSpec := "host-b@dev:/tmp/b.txt"
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": srcSpec, "dst_spec": dstSpec,
		}))
		if want := "OK: relayed " + srcSpec + " -> " + dstSpec; text != want {
			t.Errorf("jms_sftp_relay = %q, want %q", text, want)
		}

		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 {
			t.Fatalf("logins = %d, want 2 (one fresh session per endpoint)", len(env.logins))
		}
		if env.logins[0].server.Name != "prod" || env.logins[0].server.Host != "jms.example.com" ||
			env.logins[0].server.Password != prodPassword {
			t.Errorf("source login server = %+v, want resolved prod", env.logins[0].server)
		}
		if env.logins[1].server.Name != "dev" || env.logins[1].server.Host != "dev.example.com" ||
			env.logins[1].server.Password != devPassword {
			t.Errorf("destination login server = %+v, want resolved dev", env.logins[1].server)
		}
		if env.logins[0].session == env.logins[1].session {
			t.Error("relay endpoints must authenticate independently (separate sessions)")
		}
		if len(env.resolveLog) != 2 {
			t.Fatalf("resolve calls = %d, want 2", len(env.resolveLog))
		}
		if call := env.resolveLog[0]; call.asset != "host-a" || call.server != "prod" ||
			call.account != "" || call.protocol != "" || call.session != env.logins[0].session {
			t.Errorf("source resolve = %+v, want host-a on prod with source session", call)
		}
		if call := env.resolveLog[1]; call.asset != "host-b" || call.server != "dev" ||
			call.account != "" || call.protocol != "" || call.session != env.logins[1].session {
			t.Errorf("destination resolve = %+v, want host-b on dev with destination session", call)
		}
		if len(env.relayCalls) != 1 {
			t.Fatalf("Relay calls = %d, want 1", len(env.relayCalls))
		}
		relay := env.relayCalls[0]
		if relay.srcSession != env.logins[0].session || relay.dstSession != env.logins[1].session {
			t.Error("Relay did not receive the source and destination sessions in order")
		}
		if relay.srcAsset.Name != "host-a" || relay.dstAsset.Name != "host-b" {
			t.Errorf("Relay assets = (%q, %q), want (host-a, host-b)", relay.srcAsset.Name, relay.dstAsset.Name)
		}
		wantSpec := transfer.RelaySpec{
			SrcAsset: "host-a", SrcServer: "prod", SrcPath: "/tmp/a.txt",
			DstAsset: "host-b", DstServer: "dev", DstPath: "/tmp/b.txt",
		}
		if relay.spec != wantSpec {
			t.Errorf("Relay spec = %+v, want %+v", relay.spec, wantSpec)
		}
		assertDefaultTransferOptions(t, relay.opts)
		if len(env.directCalls) != 0 || len(env.openCalls) != 0 {
			t.Error("relay used Direct or a terminal backend; it must use transfer.Relay only")
		}
	})

	t.Run("empty server aliases use default but stay independent", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		srcSpec := "host-a:/src"
		dstSpec := "host-b:/dst"
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": srcSpec, "dst_spec": dstSpec,
		}))
		if want := "OK: relayed " + srcSpec + " -> " + dstSpec; text != want {
			t.Errorf("jms_sftp_relay = %q, want %q", text, want)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 {
			t.Fatalf("logins = %d, want 2", len(env.logins))
		}
		for i, login := range env.logins {
			if login.server.Name != "prod" {
				t.Errorf("login %d server = %q, want default prod", i, login.server.Name)
			}
		}
		if env.logins[0].session == env.logins[1].session {
			t.Error("same default server must still be authenticated independently per endpoint")
		}
		if len(env.relayCalls) != 1 {
			t.Fatalf("Relay calls = %d, want 1", len(env.relayCalls))
		}
		relay := env.relayCalls[0]
		if relay.srcSession != env.logins[0].session || relay.dstSession != env.logins[1].session {
			t.Error("Relay sessions do not match the independent source/destination logins")
		}
		if relay.spec.SrcServer != "" || relay.spec.DstServer != "" ||
			relay.spec.SrcAsset != "host-a" || relay.spec.DstAsset != "host-b" ||
			relay.spec.SrcPath != "/src" || relay.spec.DstPath != "/dst" {
			t.Errorf("Relay spec = %+v, want empty server aliases and parsed paths", relay.spec)
		}
	})

	t.Run("mixed explicit and default servers", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a@dev:/src", "dst_spec": "host-b:/dst",
		}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 || env.logins[0].server.Name != "dev" || env.logins[1].server.Name != "prod" {
			t.Fatalf("logins = %+v, want source dev then destination default prod", env.logins)
		}
		if len(env.relayCalls) != 1 || env.relayCalls[0].spec.SrcServer != "dev" || env.relayCalls[0].spec.DstServer != "" {
			t.Errorf("relay calls = %+v, want src server dev and empty destination server", env.relayCalls)
		}
	})

	t.Run("config_path overrides default config for both endpoints", func(t *testing.T) {
		baseYAML := `version: 1.0
default: prod
servers:
  prod:
    host: base-prod.example.com
    username: base-alice
    password: base-prod-password
  dev:
    host: base-dev.example.com
    username: base-bob
    password: base-dev-password
`
		overrideYAML := `version: 1.0
default: prod
servers:
  prod:
    host: override-prod.example.com
    username: override-alice
    password: override-prod-password
  dev:
    host: override-dev.example.com
    username: override-bob
    password: override-dev-password
`
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, baseYAML))
		overridePath := writeConfigFile(t, overrideYAML)
		onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a@prod:/a", "dst_spec": "host-b@dev:/b",
			"config_path": overridePath,
		}))
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 {
			t.Fatalf("logins = %d, want 2", len(env.logins))
		}
		if got := env.logins[0].server.Host; got != "override-prod.example.com" {
			t.Errorf("source host = %q, want override config host", got)
		}
		if got := env.logins[1].server.Host; got != "override-dev.example.com" {
			t.Errorf("destination host = %q, want override config host", got)
		}
		if len(env.openConfigCalls) != 1 || env.openConfigCalls[0] != overridePath {
			t.Errorf("config opens = %v, want [%s]", env.openConfigCalls, overridePath)
		}
	})

	t.Run("source failure stops before destination and relay", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveFn = func(_ *fakeSession, name, _, _ string) (jumpserver.Asset, error) {
			if name == "host-a" {
				return jumpserver.Asset{}, &jumpserver.AssetNotFoundError{Name: name}
			}
			return jumpserver.Asset{ID: "id-" + name, Name: name}, nil
		}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a@prod:/a", "dst_spec": "host-b@dev:/b",
		}))
		if !strings.HasPrefix(text, "ERROR: relay source: ") {
			t.Errorf("relay source error = %q, want relay source prefix", text)
		}
		requireContains(t, "relay source error", text, `asset "host-a" not found on server "prod"`)
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 1 || env.logins[0].server.Name != "prod" {
			t.Errorf("logins = %+v, want only the source login", env.logins)
		}
		if len(env.relayCalls) != 0 {
			t.Error("Relay ran despite source resolution failure")
		}
	})

	t.Run("destination failure stops before relay", func(t *testing.T) {
		env := newFakeEnv()
		env.resolveFn = func(_ *fakeSession, name, _, _ string) (jumpserver.Asset, error) {
			if name == "host-b" {
				return jumpserver.Asset{}, &jumpserver.AssetNotFoundError{Name: name}
			}
			return jumpserver.Asset{ID: "id-" + name, Name: name}, nil
		}
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a@prod:/a", "dst_spec": "host-b@dev:/b",
		}))
		if !strings.HasPrefix(text, "ERROR: relay destination: ") {
			t.Errorf("relay destination error = %q, want relay destination prefix", text)
		}
		requireContains(t, "relay destination error", text, `asset "host-b" not found on server "dev"`)
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.logins) != 2 {
			t.Errorf("logins = %d, want 2 (both endpoints authenticated)", len(env.logins))
		}
		if len(env.relayCalls) != 0 {
			t.Error("Relay ran despite destination resolution failure")
		}
	})

	t.Run("relay error", func(t *testing.T) {
		env := newFakeEnv()
		env.relayErr = errors.New("stream broken")
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a@prod:/a", "dst_spec": "host-b@dev:/b",
		}))
		want := "ERROR: sftp relay: stream broken"
		if text != want {
			t.Errorf("jms_sftp_relay error = %q, want %q", text, want)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.relayCalls) != 1 {
			t.Errorf("Relay calls = %d, want 1", len(env.relayCalls))
		}
	})

	t.Run("malformed remote spec keeps parser error", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "host-a:", "dst_spec": "host-b@prod:/b",
		}))
		if !strings.HasPrefix(text, "ERROR: ") {
			t.Fatalf("malformed relay error = %q, want ERROR prefix", text)
		}
		requireContains(t, "malformed relay error", text, "Invalid remote spec 'host-a:'")
		requireContains(t, "malformed relay error", text, "remote path is empty")
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.openConfigCalls) != 0 || len(env.logins) != 0 || len(env.relayCalls) != 0 {
			t.Error("malformed relay spec touched config, login or relay")
		}
	})
}

func TestErrorTextScrubsCredentials(t *testing.T) {
	// Distinctive secrets with characters that show up URL- and JSON-escaped
	// in realistic failures.
	const (
		password = `pw with space & "quote"`
		otp      = `otp/secret+value=xyz`
	)
	config := "version: 1.0\n" +
		"default: prod\n" +
		"servers:\n" +
		"  prod:\n" +
		"    host: jms.example.com\n" +
		"    username: alice\n" +
		"    password: " + strconv.Quote(password) + "\n" +
		"    otp_secret: " + strconv.Quote(otp) + "\n"
	configPath := writeConfigFile(t, config)

	t.Run("login error leaking password and otp", func(t *testing.T) {
		env := newFakeEnv()
		env.loginErr = fmt.Errorf("leaky login: raw=%s otp=%s url=%s", password, otp, url.QueryEscape(password))
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		if !strings.HasPrefix(text, "ERROR: ") {
			t.Fatalf("error text = %q, want ERROR prefix", text)
		}
		requireNotContains(t, "error text", text, password)
		requireNotContains(t, "error text", text, otp)
		requireNotContains(t, "error text", text, url.QueryEscape(password))
		requireContains(t, "error text", text, "[REDACTED]")
	})

	t.Run("resolve error leaking session id", func(t *testing.T) {
		env := newFakeEnv()
		env.sessionID = "SESSIONID-marker"
		env.resolveFn = func(s *fakeSession, _, _, _ string) (jumpserver.Asset, error) {
			return jumpserver.Asset{}, fmt.Errorf("resolve failed for session %s", s.SessionID())
		}
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_resolve_asset", map[string]any{"asset": "web-01"}))
		requireNotContains(t, "error text", text, "SESSIONID-marker")
		requireContains(t, "error text", text, "[REDACTED]")
	})

	t.Run("transfer error leaking credentials", func(t *testing.T) {
		env := newFakeEnv()
		env.directErr = fmt.Errorf("transfer failed for %s / %s", password, otp)
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_sftp_upload", map[string]any{
			"src": "./a", "asset": "web-01", "dst": "/a",
		}))
		requireNotContains(t, "error text", text, password)
		requireNotContains(t, "error text", text, otp)
		requireContains(t, "error text", text, "[REDACTED]")
	})

	t.Run("exec error leaking credentials and session id", func(t *testing.T) {
		env := newFakeEnv()
		env.sessionID = "EXECSESSION-marker"
		env.execErr = fmt.Errorf("exec failed %s", password)
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "id",
		}))
		requireNotContains(t, "error text", text, password)
		requireContains(t, "error text", text, "[REDACTED]")
	})

	t.Run("relay error leaking both endpoints' secrets", func(t *testing.T) {
		config := "version: 1.0\n" +
			"default: prod\n" +
			"servers:\n" +
			"  prod:\n" +
			"    host: jms.example.com\n" +
			"    username: alice\n" +
			"    password: " + strconv.Quote(password) + "\n" +
			"  dev:\n" +
			"    host: dev.example.com\n" +
			"    username: bob\n" +
			"    password: " + strconv.Quote(devPassword) + "\n"
		env := newFakeEnv()
		env.relayErr = fmt.Errorf("relay failed %s and %s", password, devPassword)
		session := startWithConfig(t, env, writeConfigFile(t, config))
		text := onlyText(t, callTool(t, session, "jms_sftp_relay", map[string]any{
			"src_spec": "a@prod:/a", "dst_spec": "b@dev:/b",
		}))
		requireNotContains(t, "error text", text, password)
		requireNotContains(t, "error text", text, devPassword)
		requireContains(t, "error text", text, "[REDACTED]")
	})

	t.Run("SDK logs never contain credentials", func(t *testing.T) {
		env := newFakeEnv()
		env.loginErr = fmt.Errorf("leaky login: %s %s", password, otp)
		var logs bytes.Buffer
		session := startTestServer(t, env, func(opts *Options) {
			opts.ConfigPath = configPath
			opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		})
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		requireContains(t, "error text", text, "[REDACTED]")
		for _, secret := range []string{password, otp} {
			requireNotContains(t, "SDK logs", logs.String(), secret)
		}
	})
}

func TestSecretScrubberEncodings(t *testing.T) {
	secret := `pa"ss\ word&more`
	scrub := newSecretScrubber()
	scrub.add("", secret, secret)
	marshaled, err := json.Marshal(secret)
	if err != nil {
		t.Fatalf("marshal secret: %v", err)
	}
	jsonInner := string(marshaled[1 : len(marshaled)-1])
	encoded := url.QueryEscape(secret)
	input := strings.Join([]string{secret, encoded, jsonInner, "plain"}, " | ")
	got := scrub.clean(input)
	for _, leaked := range []string{secret, encoded, jsonInner} {
		if strings.Contains(got, leaked) {
			t.Errorf("clean(%q) = %q, still contains %q", input, got, leaked)
		}
	}
	if want := "[REDACTED] | [REDACTED] | [REDACTED] | plain"; got != want {
		t.Errorf("clean = %q, want %q", got, want)
	}
}

func TestDefensiveDependencyResults(t *testing.T) {
	t.Run("nil login session", func(t *testing.T) {
		env := newFakeEnv()
		env.nilSession = true
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		want := `ERROR: authenticate to server "prod": login returned no session`
		if text != want {
			t.Errorf("jms_ls = %q, want %q", text, want)
		}
		if len(env.listCalls) != 0 {
			t.Error("ListAssets ran without a session")
		}
	})

	t.Run("nil terminal from backend", func(t *testing.T) {
		env := newFakeEnv()
		env.nilTerminal = true
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_exec", map[string]any{
			"asset": "web-01", "command": "id",
		}))
		want := `ERROR: open auto terminal for asset "web-01" on server "prod": no terminal returned`
		if text != want {
			t.Errorf("jms_exec = %q, want %q", text, want)
		}
		if len(env.terminals) != 0 {
			t.Error("terminal recorded despite nil result")
		}
	})

	t.Run("nil config store", func(t *testing.T) {
		env := newFakeEnv()
		env.openConfig = func(string) (*config.Store, error) { return nil, nil }
		session := startWithConfig(t, env, writeConfigFile(t, twoServerConfig))
		text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
		if want := "ERROR: open config: no store available"; text != want {
			t.Errorf("jms_config_list = %q, want %q", text, want)
		}
	})

	t.Run("malformed config for default server lookup", func(t *testing.T) {
		env := newFakeEnv()
		session := startWithConfig(t, env, writeConfigFile(t, "version: 9.9\nservers: {}\n"))
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{}))
		requireContains(t, "error text", text, "ERROR: ")
		requireContains(t, "error text", text, "unsupported schema version")
		if len(env.logins) != 0 {
			t.Error("malformed config triggered login")
		}
	})

	t.Run("unknown server with no configured servers", func(t *testing.T) {
		env := newFakeEnv()
		configPath := writeConfigFile(t, "version: 2.0\nservers: {}\n")
		session := startWithConfig(t, env, configPath)
		text := onlyText(t, callTool(t, session, "jms_ls", map[string]any{"server": "nope"}))
		requireContains(t, "error text", text, `server "nope" not found`)
		requireContains(t, "error text", text, "jms config add nope")
		requireNotContains(t, "error text", text, "available:")
		if len(env.logins) != 0 {
			t.Error("unknown server triggered login")
		}
	})
}

// transportResult builds an ExecResult for a fake terminal.
func transportResult(stdout, stderr string, exitCode int) transport.ExecResult {
	return transport.ExecResult{Stdout: []byte(stdout), Stderr: []byte(stderr), ExitCode: exitCode}
}
