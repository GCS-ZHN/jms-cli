package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/console"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

func TestValidateVia(t *testing.T) {
	if err := validateVia("", true); err != nil {
		t.Fatalf("empty --via: %v", err)
	}
	if err := validateVia("tunnel", false); err != nil {
		t.Fatalf("valid --via: %v", err)
	}
	if err := validateVia("other", false); err == nil {
		t.Fatal("unknown --via accepted")
	}
	if err := validateVia("tunnel", true); err == nil {
		t.Fatal("--via tunnel with explicit backend accepted")
	}
}

func TestTunnelCommandRegistersAllSubcommands(t *testing.T) {
	cmd := newTunnelCommand(Deps{}, &rootOptions{})
	got := map[string]bool{}
	for _, sub := range cmd.Commands() {
		got[sub.Name()] = true
	}
	for _, want := range []string{"up", "status", "down"} {
		if !got[want] {
			t.Errorf("tunnel subcommand %q is not registered on this platform", want)
		}
	}
}

func TestRunLoginTunnelPreflightsTerminalBeforeTunnel(t *testing.T) {
	err := runLoginTunnel(context.Background(), Deps{}, "unused-config", Target{Asset: "web"}, &loginOptions{})
	if !errors.Is(err, console.ErrNotTerminal) {
		t.Fatalf("runLoginTunnel error = %v, want console.ErrNotTerminal", err)
	}
}

func TestTunnelLoginInteractiveMFAOnly(t *testing.T) {
	server := config.Server{Name: "fake", Host: "fake.invalid", Username: "alice", Password: "pw"}

	h := newHarness(t)
	h.requireMFA = true
	h.input = strings.NewReader("123456\n")
	if _, err := tunnelLogin(context.Background(), h.deps(), server, true); err != nil {
		t.Fatalf("interactive tunnelLogin: %v", err)
	}
	if h.mfaCalls != 1 || h.mfaCodeSeen != "123456" {
		t.Fatalf("interactive MFA calls=%d code=%q, want 1/123456", h.mfaCalls, h.mfaCodeSeen)
	}

	h2 := newHarness(t)
	h2.requireMFA = true
	input := strings.NewReader("rsync-protocol-bytes")
	h2.input = input
	_, err := tunnelLogin(context.Background(), h2.deps(), server, false)
	if !errors.Is(err, jumpserver.ErrMFARequired) {
		t.Fatalf("non-interactive tunnelLogin error = %v, want ErrMFARequired", err)
	}
	if h2.lastLoginOpts.MFA != nil {
		t.Fatal("non-interactive tunnelLogin injected an MFA provider")
	}
	if input.Len() != len("rsync-protocol-bytes") {
		t.Fatalf("non-interactive tunnelLogin consumed %d stdin bytes", len("rsync-protocol-bytes")-input.Len())
	}
}

func TestRunHiddenDaemonIgnoresNormalInvocations(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"tunnel"},
		{runtime.HiddenDaemonCommand, "extra"},
	} {
		if handled, code := runHiddenDaemon(args, Deps{}); handled || code != ExitOK {
			t.Errorf("runHiddenDaemon(%q) = handled=%v code=%d, want false/%d", args, handled, code, ExitOK)
		}
	}
}

func TestTerminalEnvAllowlistAndDumbFallback(t *testing.T) {
	spec := terminalEnv([]string{
		"TERM=screen-256color", "COLORTERM=truecolor", "NO_COLOR=",
		"TERM_PROGRAM=Apple_Terminal", "PATH=/secret/path", "SSH_AUTH_SOCK=/secret",
		"LC_ALL=C", "COLORFGBG=15;0",
	}, 120, 40)
	if spec.Kind != runtime.OpPTY || spec.Term != "screen-256color" || spec.Cols != 120 || spec.Rows != 40 {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if spec.Env["COLORTERM"] != "truecolor" || spec.Env["TERM_PROGRAM"] != "Apple_Terminal" || spec.Env["COLORFGBG"] != "15;0" {
		t.Fatalf("terminal env missing: %#v", spec.Env)
	}
	if value, ok := spec.Env["NO_COLOR"]; !ok || value != "" {
		t.Fatalf("NO_COLOR presence not preserved: %#v", spec.Env)
	}
	for _, forbidden := range []string{"TERM", "PATH", "SSH_AUTH_SOCK", "LC_ALL"} {
		if _, ok := spec.Env[forbidden]; ok {
			t.Fatalf("forbidden env %s forwarded: %#v", forbidden, spec.Env)
		}
	}

	dumb := terminalEnv([]string{
		"TERM=dumb", "COLORTERM=truecolor", "FORCE_COLOR=1", "CLICOLOR_FORCE=1", "NO_COLOR=1",
	}, 80, 24)
	if dumb.Term != "xterm-256color" {
		t.Fatalf("dumb fallback term = %q", dumb.Term)
	}
	for _, key := range []string{"COLORTERM", "FORCE_COLOR", "CLICOLOR_FORCE"} {
		if _, ok := dumb.Env[key]; ok {
			t.Fatalf("dumb terminal advertised %s: %#v", key, dumb.Env)
		}
	}
	if dumb.Env["NO_COLOR"] != "1" {
		t.Fatalf("NO_COLOR preference lost: %#v", dumb.Env)
	}
}

func TestTunnelStatusViewReportsRequiredFields(t *testing.T) {
	status := runtime.Status{
		ProtocolVersion: runtime.ProtocolVersion,
		Daemon:          buildinfo.Info{Version: "1.1.0", Revision: "abc"},
		Compatible:      true,
		Target: runtime.Target{
			Server: runtime.ServerIdentity{Name: "prod"}, AssetName: "web",
			Account: "@USER", Protocol: "ssh",
		},
		PID: 1234, Uptime: 2*time.Hour + 3*time.Minute + 4*time.Second,
		State: runtime.StateReady, Link: runtime.LinkUp, Auth: runtime.AuthExpired,
		Helper: runtime.HelperStatus{
			BuildInfo: buildinfo.Info{Version: "1.1.0", Revision: "abc"},
			Protocol:  2, ServePID: 5678, ServePort: 40139,
		},
		ActiveOps: 2, IdleTimeout: 30 * time.Minute, IdleFor: 90 * time.Second,
		Capabilities:     []string{"exec", "pty"},
		OperationsByKind: map[string]uint64{"pty": 3, "exec": 5, "sftp": 2, "stdio": 1},
		ForwardListeners: 2, ForwardCount: 4,
	}
	view := tunnelStatusFor(status)
	if view.DaemonVersion != "1.1.0" || view.HelperVersion != "1.1.0" {
		t.Fatalf("versions = %q/%q", view.DaemonVersion, view.HelperVersion)
	}
	if view.PID != 1234 || view.ServePID != 5678 || view.Port != 40139 {
		t.Fatalf("pid/port fields = %+v", view)
	}
	if view.HelperProtocol != 2 || view.ProtocolVersion != runtime.ProtocolVersion {
		t.Fatalf("protocol fields = daemon %d helper %d", view.ProtocolVersion, view.HelperProtocol)
	}
	if view.Uptime != "2h 3m 4s" || view.UptimeSeconds != 7384 {
		t.Fatalf("uptime = %q (%d)", view.Uptime, view.UptimeSeconds)
	}
	if view.IdleTimeout != "30m" {
		t.Fatalf("idle timeout = %q", view.IdleTimeout)
	}
	if view.PTYCount != 3 || view.ExecCount != 5 || view.SFTPCount != 2 || view.StdioCount != 1 {
		t.Fatalf("usage fields = %+v", view)
	}
	if view.ForwardListeners != 2 || view.ForwardCount != 4 {
		t.Fatalf("forward fields = listeners %d / count %d", view.ForwardListeners, view.ForwardCount)
	}
	var human strings.Builder
	if err := printTunnelStatus(&human, status, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "operations: pty(logins)=3 exec=5 sftp=2 stdio=1") {
		t.Fatalf("human status missing usage line:\n%s", human.String())
	}
	if !strings.Contains(human.String(), "forwarding: listeners=2 total=4") {
		t.Fatalf("human status missing forwarding line:\n%s", human.String())
	}
	if strings.Contains(human.String(), "auth=") || strings.Contains(human.String(), "auth_expired") {
		t.Fatalf("tunnel status human output exposed authentication state:\n%s", human.String())
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["auth"]; exists {
		t.Fatalf("tunnel status JSON exposed auth field: %s", encoded)
	}
	legacy := status
	legacy.State = runtime.StateAuthExpired
	if got := tunnelStatusFor(legacy).State; got != string(runtime.StateDegraded) {
		t.Fatalf("legacy auth_expired state projected as %q, want degraded", got)
	}
}

func TestTunnelStatusNeverIdle(t *testing.T) {
	status := runtime.Status{Target: runtime.Target{AssetName: "web"}, IdleDisabled: true}
	view := tunnelStatusFor(status)
	if !view.IdleDisabled || view.IdleTimeout != "never" {
		t.Fatalf("idle disabled view = %+v", view)
	}
}

func TestTunnelStatusPrintsRecentTelemetryAndSeparatesMissingData(t *testing.T) {
	age := 2.5
	status := runtime.Status{
		Target: runtime.Target{
			Server: runtime.ServerIdentity{Name: "prod"}, AssetName: "web",
		},
		ActiveOps: 2, ActiveByKind: map[string]int{"forward": 1, "pty": 1},
		Telemetry: &runtime.Telemetry{
			Load: runtime.LoadStats{
				PeakActive: 4, PeakByKind: map[string]int{"forward": 3, "pty": 1},
			},
			Latency: &runtime.LatencyStats{
				Open:      &runtime.LatencySummary{LastMS: 9.5, P50MS: 8.25, P95MS: 12, MaxMS: 20, Samples: 4},
				LinkSetup: &runtime.LatencySummary{LastMS: 500, P50MS: 500, P95MS: 500, MaxMS: 500, Samples: 1},
			},
			Traffic: runtime.TrafficStats{
				OutBytesPerSecond: 2048, InBytesPerSecond: 512,
				OutBytesTotal: 1024, InBytesTotal: 256,
				RateWindowSeconds: 5, SampleAgeSeconds: 0.25,
			},
			Probe: &runtime.ProbeStats{
				Recent:                &runtime.LatencySummary{LastMS: 3, P50MS: 3, P95MS: 3, MaxMS: 3, Samples: 1},
				LastSuccessAgeSeconds: &age, LastAttemptAgeSeconds: 0.5,
			},
		},
	}
	view := tunnelStatusFor(status)
	if view.Telemetry == nil || view.Telemetry.Load.ActiveByKind["forward"] != 1 ||
		view.Telemetry.Load.PeakActive != 4 {
		t.Fatalf("telemetry projection = %+v", view.Telemetry)
	}
	var human strings.Builder
	if err := printTunnelStatus(&human, status, false); err != nil {
		t.Fatal(err)
	}
	out := human.String()
	for _, want := range []string{
		"load: active_by_kind=forward=1,pty=1 peak=4 peak_by_kind=forward=3,pty=1",
		"traffic: out(local->asset)=2.0KiB/s in(asset->local)=512B/s (window=5s age=0.25s)",
		"latency: open p50=8.25ms p95=12.00ms max=20.00ms last=9.50ms n=4",
		"probe: helper_roundtrip last=3.00ms",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("human telemetry missing %q:\n%s", want, out)
		}
	}

	legacy := runtime.Status{Target: runtime.Target{AssetName: "web"}}
	human.Reset()
	if err := printTunnelStatus(&human, legacy, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "telemetry: unavailable (owner does not report load/latency)") {
		t.Fatalf("old owner was not marked unavailable:\n%s", human.String())
	}
	encoded, err := json.Marshal(tunnelStatusFor(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"telemetry"`) {
		t.Fatalf("old owner JSON contained telemetry: %s", encoded)
	}

	empty := runtime.Status{
		Target: runtime.Target{AssetName: "web"},
		Telemetry: &runtime.Telemetry{
			Traffic: runtime.TrafficStats{SampleAgeSeconds: 0.5},
		},
	}
	human.Reset()
	if err := printTunnelStatus(&human, empty, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "open=n/a (no recent samples)") ||
		!strings.Contains(human.String(), "probe: not attempted") {
		t.Fatalf("empty samples were not distinguished from zero latency:\n%s", human.String())
	}
}

func TestSSHPipeParserAcceptsViaBeforeTarget(t *testing.T) {
	req, err := parseSSHPipeArgs([]string{"--via", "tunnel", "host@prod", "rsync", "--server"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if req.Via != "tunnel" || req.Asset != "host" || req.Server != "prod" || !strings.Contains(req.RemoteCommand, "--server") {
		t.Fatalf("parsed request = %+v", req)
	}
	if _, err := parseSSHPipeArgs([]string{"--via"}, ""); err == nil {
		t.Fatal("missing --via value accepted")
	}
}

func TestHelperConfigPassesStdinWindow(t *testing.T) {
	cfg := helperConfig("jms", "", []string{"stdio"}, 4<<20)
	want := []string{"serve", "--stdin-window", "4194304"}
	joined := strings.Join(cfg.Args, " ")
	for _, token := range want {
		if !strings.Contains(joined, token) {
			t.Errorf("helper args %q missing %q", joined, token)
		}
	}
	if idx := strings.Index(joined, "--stdin-window 4194304"); idx < 0 {
		t.Fatalf("helper args %q missing --stdin-window 4194304", joined)
	}
	def := helperConfig("jms", "", []string{"stdio"}, 0)
	if !strings.Contains(strings.Join(def.Args, " "), "--stdin-window 1048576") {
		t.Fatalf("default helper args %q missing default --stdin-window", strings.Join(def.Args, " "))
	}
}
