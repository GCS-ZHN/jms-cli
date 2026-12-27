package mcp

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

func TestDefaultDepsAndWithDefaults(t *testing.T) {
	production := DefaultDeps()
	if production.OpenConfig == nil {
		t.Error("DefaultDeps.OpenConfig is nil")
	}
	if production.Login == nil {
		t.Error("DefaultDeps.Login is nil")
	}
	if production.OpenBackend == nil {
		t.Error("DefaultDeps.OpenBackend is nil")
	}
	if production.Direct == nil {
		t.Error("DefaultDeps.Direct is nil")
	}
	if production.Relay == nil {
		t.Error("DefaultDeps.Relay is nil")
	}

	var zero Deps
	filled := zero.withDefaults()
	if filled.OpenConfig == nil || filled.Login == nil || filled.OpenBackend == nil ||
		filled.Direct == nil || filled.Relay == nil {
		t.Errorf("withDefaults left a dependency nil: %+v", filled)
	}
	// The caller's value must not be mutated.
	if zero.OpenConfig != nil || zero.Login != nil || zero.OpenBackend != nil ||
		zero.Direct != nil || zero.Relay != nil {
		t.Error("withDefaults mutated the caller's Deps")
	}
}

func TestNewServerZeroOptionsIsUsable(t *testing.T) {
	// The zero Options value must build a server without panicking. It uses
	// production dependencies and a stderr logger; no I/O happens until Run.
	server := NewServer(Options{Logger: slog.New(slog.DiscardHandler)})
	if server == nil {
		t.Fatal("NewServer returned nil")
	}
	// Omitting Logger also builds a server; the default logger targets stderr.
	if server := NewServer(Options{}); server == nil {
		t.Fatal("NewServer(Options{}) returned nil")
	}
}

func TestServeIORejectsNilStreams(t *testing.T) {
	discard := slog.New(slog.DiscardHandler)
	if err := ServeIO(context.Background(), Options{Logger: discard}, nil, io.Discard); err == nil {
		t.Error("ServeIO with nil reader succeeded")
	}
	if err := ServeIO(context.Background(), Options{Logger: discard}, strings.NewReader(""), nil); err == nil {
		t.Error("ServeIO with nil writer succeeded")
	}
}

func TestTransportBackendsRegisteredForProductionAuto(t *testing.T) {
	// internal/mcp blank-imports the concrete backends, so production
	// OpenBackend("auto", ...) can resolve SSH and WebSocket without requiring
	// callers to link internal/cli.
	backends := transport.ListBackends()
	for _, want := range []string{"ssh", "ws"} {
		if !slices.Contains(backends, want) {
			t.Errorf("transport backends = %v, want %q registered", backends, want)
		}
	}
}

func TestConfigPathPrecedenceAndPlatformDefault(t *testing.T) {
	platformYAML := `version: 1.0
default: platform
servers:
  platform:
    host: platform.example.com
    username: puser
    password: platform-PASSWORD-marker
`
	explicitYAML := `version: 1.0
default: explicit
servers:
  explicit:
    host: explicit.example.com
    username: euser
    password: explicit-PASSWORD-marker
`
	platformPath := setPlatformConfig(t, platformYAML)
	explicitPath := writeConfigFile(t, explicitYAML)

	env := newFakeEnv()
	session := startTestServer(t, env, func(opts *Options) {
		opts.ConfigPath = explicitPath
	})

	// Omitted config_path uses the server default (the explicit path).
	text := onlyText(t, callTool(t, session, "jms_config_list", map[string]any{}))
	requireContains(t, "default config_path", text, "explicit.example.com")
	requireContains(t, "default config_path", text, "euser")
	requireNotContains(t, "default config_path", text, "platform.example.com")
	requireNotContains(t, "default config_path", text, "platform-PASSWORD-marker")

	// An explicit config_path argument overrides the server default.
	text = onlyText(t, callTool(t, session, "jms_config_list", map[string]any{
		"config_path": platformPath,
	}))
	requireContains(t, "explicit config_path", text, "platform.example.com")
	requireContains(t, "explicit config_path", text, "puser")
	requireNotContains(t, "explicit config_path", text, "explicit.example.com")

	// An explicit empty config_path is an override too: it selects the
	// platform default rather than the server's explicit path, matching the
	// Python _cfg semantics (only an omitted argument falls back).
	text = onlyText(t, callTool(t, session, "jms_config_list", map[string]any{
		"config_path": "",
	}))
	requireContains(t, "empty config_path", text, "platform.example.com")
	requireNotContains(t, "empty config_path", text, "explicit.example.com")

	// The same precedence applies to every tool: jms_ls with config_path
	// resolves the platform server.
	onlyText(t, callTool(t, session, "jms_ls", map[string]any{
		"config_path": platformPath,
	}))
	env.mu.Lock()
	if len(env.logins) != 1 || env.logins[0].server.Name != "platform" ||
		env.logins[0].server.Host != "platform.example.com" {
		t.Errorf("jms_ls with explicit config_path logged in to %+v, want platform", env.logins)
	}
	wantOpens := []string{explicitPath, platformPath, "", platformPath}
	if !slices.Equal(env.openConfigCalls, wantOpens) {
		t.Errorf("config opens = %v, want %v", env.openConfigCalls, wantOpens)
	}
	env.mu.Unlock()

	// A server with no configured default path selects the platform default
	// through config.Open when config_path is omitted (and when it is empty).
	env2 := newFakeEnv()
	session2 := startTestServer(t, env2, nil)
	text = onlyText(t, callTool(t, session2, "jms_config_list", map[string]any{}))
	requireContains(t, "platform default config", text, "platform.example.com")
	text = onlyText(t, callTool(t, session2, "jms_config_list", map[string]any{"config_path": ""}))
	requireContains(t, "platform default config", text, "platform.example.com")

	env2.mu.Lock()
	defer env2.mu.Unlock()
	if !slices.Equal(env2.openConfigCalls, []string{"", ""}) {
		t.Errorf("config opens = %v, want [\"\"] for platform default", env2.openConfigCalls)
	}
}
