//go:build linux || darwin

package helper

import (
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

var (
	testHelperBuild  = buildinfo.Info{Version: "1.2.3", Revision: "abc123def456"}
	otherHelperBuild = buildinfo.Info{Version: "1.2.4", Revision: "abc123def456"}
	testHelperToken  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func testAnnouncement(pid int) Announcement {
	return Announcement{
		Announce:        true,
		StartupProtocol: StartupProtocolVersion,
		RPCProtocol:     rpc.ProtocolVersion,
		Build:           testHelperBuild,
		Capabilities:    rpc.Capabilities(),
		PID:             pid,
	}
}

func TestParseAnnouncementSkipsBanners(t *testing.T) {
	ann := testAnnouncement(4242)
	payload, err := json.Marshal(ann)
	if err != nil {
		t.Fatalf("marshal announcement: %v", err)
	}
	for _, line := range [][]byte{
		payload,
		append([]byte("  "), payload...),
		append(append([]byte(nil), payload...), '\r', '\n'),
	} {
		got, err := ParseAnnouncement(line)
		if err != nil {
			t.Fatalf("ParseAnnouncement(%q): %v", line, err)
		}
		if !reflect.DeepEqual(got, ann) {
			t.Fatalf("parsed announcement = %+v, want %+v", got, ann)
		}
	}
	for _, bad := range []string{
		"",
		"Welcome to the asset\r\n",
		TokenPrompt,
		"{}",
		`{"announce":false}`,
		`{"ready":true}`,
		`[]`,
		`not json`,
		`{"announce":true,`,
	} {
		if _, err := ParseAnnouncement([]byte(bad)); !errors.Is(err, ErrNotStartupLine) {
			t.Errorf("ParseAnnouncement(%q) = %v, want ErrNotStartupLine", bad, err)
		}
	}
}

func TestParseReadySkipsBanners(t *testing.T) {
	ready := Ready{
		Ready:           true,
		StartupProtocol: StartupProtocolVersion,
		RPCProtocol:     rpc.ProtocolVersion,
		Build:           testHelperBuild,
		Capabilities:    rpc.Capabilities(),
		Host:            "127.0.0.1",
		Port:            23456,
		PID:             4242,
	}
	payload, err := json.Marshal(ready)
	if err != nil {
		t.Fatalf("marshal ready: %v", err)
	}
	got, err := ParseReady(append(payload, '\r', '\n'))
	if err != nil {
		t.Fatalf("ParseReady: %v", err)
	}
	if got.Port != ready.Port || got.Host != ready.Host || got.PID != ready.PID || got.Build != ready.Build {
		t.Fatalf("parsed ready = %+v, want %+v", got, ready)
	}
	for _, bad := range []string{"", "banner", TokenPrompt, "{}", `{"ready":false}`, `{"announce":true}`, `[]`, `{"ready":true,`} {
		if _, err := ParseReady([]byte(bad)); !errors.Is(err, ErrNotStartupLine) {
			t.Errorf("ParseReady(%q) = %v, want ErrNotStartupLine", bad, err)
		}
	}
}

func TestIsTokenPrompt(t *testing.T) {
	for _, line := range []string{TokenPrompt, TokenPrompt + "\n", TokenPrompt + "\r\n", "  " + TokenPrompt + "  "} {
		if !IsTokenPrompt([]byte(line)) {
			t.Errorf("IsTokenPrompt(%q) = false, want true", line)
		}
	}
	for _, line := range []string{"", "JMS_SERVE_TOKEN extra", "jms_serve_token", "other"} {
		if IsTokenPrompt([]byte(line)) {
			t.Errorf("IsTokenPrompt(%q) = true, want false", line)
		}
	}
}

func TestCheckAnnouncement(t *testing.T) {
	ann := testAnnouncement(4242)
	if err := CheckAnnouncement(ann, testHelperBuild, rpc.CapExec, rpc.CapPTY, rpc.CapStdio, rpc.CapSFTP); err != nil {
		t.Fatalf("valid announcement rejected: %v", err)
	}
	if err := CheckAnnouncement(ann, testHelperBuild); err != nil {
		t.Fatalf("valid announcement without required caps rejected: %v", err)
	}
	cases := []struct {
		name     string
		mutate   func(*Announcement)
		expected buildinfo.Info
		required []string
		wantErr  error
	}{
		{name: "not announced", mutate: func(a *Announcement) { a.Announce = false }, expected: testHelperBuild, wantErr: ErrNotStartupLine},
		{name: "startup protocol", mutate: func(a *Announcement) { a.StartupProtocol = StartupProtocolVersion + 1 }, expected: testHelperBuild, wantErr: ErrStartupProtocol},
		{name: "rpc protocol", mutate: func(a *Announcement) { a.RPCProtocol = 1 }, expected: testHelperBuild, wantErr: rpc.ErrIncompatibleProtocol},
		{name: "different version", mutate: func(a *Announcement) {}, expected: otherHelperBuild, wantErr: rpc.ErrBuildMismatch},
		{name: "different revision", mutate: func(a *Announcement) {},
			expected: buildinfo.Info{Version: "1.2.3", Revision: "different"}, wantErr: rpc.ErrBuildMismatch},
		{name: "invalid expected build", mutate: func(a *Announcement) {}, expected: buildinfo.Info{Version: "dev"}, wantErr: rpc.ErrBuildMismatch},
		{name: "missing capability", mutate: func(a *Announcement) { a.Capabilities = []string{rpc.CapExec} }, expected: testHelperBuild, required: []string{rpc.CapExec, rpc.CapSFTP}, wantErr: ErrCapability},
		{name: "missing pid", mutate: func(a *Announcement) { a.PID = 0 }, expected: testHelperBuild, wantErr: ErrReady},
		{name: "empty helper build", mutate: func(a *Announcement) { a.Build = buildinfo.Info{} }, expected: testHelperBuild, wantErr: rpc.ErrBuildMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ann
			got.Capabilities = append([]string(nil), ann.Capabilities...)
			tc.mutate(&got)
			err := CheckAnnouncement(got, tc.expected, tc.required...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CheckAnnouncement error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestCheckReady(t *testing.T) {
	ann := testAnnouncement(4242)
	ready := Ready{
		Ready:           true,
		StartupProtocol: StartupProtocolVersion,
		RPCProtocol:     rpc.ProtocolVersion,
		Build:           testHelperBuild,
		Capabilities:    append([]string(nil), ann.Capabilities...),
		Host:            "127.0.0.1",
		Port:            23456,
		PID:             4242,
	}
	if err := CheckReady(ready, ann, testHelperBuild); err != nil {
		t.Fatalf("valid ready rejected: %v", err)
	}
	// Capability order does not matter.
	reordered := ready
	reordered.Capabilities = []string{rpc.CapTCP, rpc.CapSFTP, rpc.CapStdio, rpc.CapPTY, rpc.CapExec}
	if err := CheckReady(reordered, ann, testHelperBuild); err != nil {
		t.Fatalf("reordered capabilities rejected: %v", err)
	}
	cases := []struct {
		name    string
		mutate  func(*Ready)
		wantErr error
	}{
		{name: "not ready", mutate: func(r *Ready) { r.Ready = false }, wantErr: ErrReady},
		{name: "startup protocol", mutate: func(r *Ready) { r.StartupProtocol = 99 }, wantErr: ErrStartupProtocol},
		{name: "rpc protocol", mutate: func(r *Ready) { r.RPCProtocol = 1 }, wantErr: rpc.ErrIncompatibleProtocol},
		{name: "build mismatch", mutate: func(r *Ready) { r.Build = otherHelperBuild }, wantErr: rpc.ErrBuildMismatch},
		{name: "pid mismatch", mutate: func(r *Ready) { r.PID = 9999 }, wantErr: ErrReady},
		{name: "pid zero", mutate: func(r *Ready) { r.PID = 0 }, wantErr: ErrReady},
		{name: "host unspecified", mutate: func(r *Ready) { r.Host = "0.0.0.0" }, wantErr: ErrReady},
		{name: "host public", mutate: func(r *Ready) { r.Host = "192.0.2.1" }, wantErr: ErrReady},
		{name: "host hostname", mutate: func(r *Ready) { r.Host = "localhost" }, wantErr: ErrReady},
		{name: "host garbage", mutate: func(r *Ready) { r.Host = "not-an-ip" }, wantErr: ErrReady},
		{name: "port zero", mutate: func(r *Ready) { r.Port = 0 }, wantErr: ErrReady},
		{name: "port negative", mutate: func(r *Ready) { r.Port = -1 }, wantErr: ErrReady},
		{name: "port too big", mutate: func(r *Ready) { r.Port = 65536 }, wantErr: ErrReady},
		{name: "capabilities differ", mutate: func(r *Ready) { r.Capabilities = []string{rpc.CapExec} }, wantErr: ErrReady},
		{name: "capabilities extra", mutate: func(r *Ready) { r.Capabilities = append(r.Capabilities, "extra") }, wantErr: ErrReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ready
			got.Capabilities = append([]string(nil), ready.Capabilities...)
			tc.mutate(&got)
			if err := CheckReady(got, ann, testHelperBuild); !errors.Is(err, tc.wantErr) {
				t.Fatalf("CheckReady error = %v, want %v", err, tc.wantErr)
			}
		})
	}
	// A bad announcement is rejected before looking at ready.
	badAnn := ann
	badAnn.RPCProtocol = 1
	if err := CheckReady(ready, badAnn, testHelperBuild); !errors.Is(err, rpc.ErrIncompatibleProtocol) {
		t.Fatalf("CheckReady with incompatible announcement = %v, want ErrIncompatibleProtocol", err)
	}
	// IPv6 loopback is accepted.
	v6 := ready
	v6.Host = "::1"
	if err := CheckReady(v6, ann, testHelperBuild); err != nil {
		t.Fatalf("IPv6 loopback ready rejected: %v", err)
	}
}

func TestParseListen(t *testing.T) {
	valid := []struct {
		in   string
		host string
		port int
	}{
		{in: "127.0.0.1:0", host: "127.0.0.1", port: 0},
		{in: "127.0.0.1:8080", host: "127.0.0.1", port: 8080},
		{in: "127.0.0.2:1234", host: "127.0.0.2", port: 1234},
		{in: "localhost:0", host: "localhost", port: 0},
		{in: "LOCALHOST:65535", host: "localhost", port: 65535},
		{in: "[::1]:0", host: "::1", port: 0},
	}
	for _, tc := range valid {
		host, port, err := ParseListen(tc.in)
		if err != nil {
			t.Errorf("ParseListen(%q): %v", tc.in, err)
			continue
		}
		if host != tc.host || port != tc.port {
			t.Errorf("ParseListen(%q) = (%q, %d), want (%q, %d)", tc.in, host, port, tc.host, tc.port)
		}
	}
	invalid := []string{
		"",
		"localhost",
		"127.0.0.1",
		":8080",
		"0.0.0.0:0",
		"0.0.0.0:8080",
		"[::]:0",
		"192.168.1.10:0",
		"192.0.2.1:8080",
		"example.com:0",
		"127.0.0.1:65536",
		"127.0.0.1:-1",
		"127.0.0.1:abc",
		"127.0.0.1:",
		" 127.0.0.1:0",
	}
	for _, in := range invalid {
		if host, port, err := ParseListen(in); !errors.Is(err, ErrListen) {
			t.Errorf("ParseListen(%q) = (%q, %d, %v), want ErrListen", in, host, port, err)
		}
	}
}

func TestGenerateToken(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 16; i++ {
		token, err := GenerateToken()
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		if len(token) != 64 {
			t.Fatalf("token length = %d, want 64 hex characters", len(token))
		}
		for _, c := range token {
			if !strings.ContainsRune("0123456789abcdef", c) {
				t.Fatalf("token contains non-hex character %q", c)
			}
		}
		if !validToken(token) {
			t.Fatalf("generated token rejected by validToken")
		}
		if seen[token] {
			t.Fatal("GenerateToken returned a duplicate token")
		}
		seen[token] = true
	}
}

func TestNewServerValidationAndDefaults(t *testing.T) {
	base := Config{Build: testHelperBuild}
	srv, err := NewServer(base)
	if err != nil {
		t.Fatalf("NewServer defaults: %v", err)
	}
	if srv.cfg.Listen != DefaultListen || srv.cfg.Protocol != rpc.ProtocolVersion ||
		srv.cfg.MaxConnections != DefaultMaxConnections ||
		srv.cfg.TerminateGrace != DefaultTerminateGrace ||
		srv.cfg.HandshakeTimeout != DefaultHandshakeTimeout {
		t.Fatalf("defaults not applied: %+v", srv.cfg)
	}
	if srv.cfg.Stdin == nil || srv.cfg.Stdout == nil || srv.cfg.Stderr == nil {
		t.Fatal("standard streams not defaulted")
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr error
	}{
		{name: "non-loopback listen", mutate: func(c *Config) { c.Listen = "0.0.0.0:0" }, wantErr: ErrListen},
		{name: "missing host", mutate: func(c *Config) { c.Listen = ":0" }, wantErr: ErrListen},
		{name: "missing port", mutate: func(c *Config) { c.Listen = "127.0.0.1" }, wantErr: ErrListen},
		{name: "unsupported protocol", mutate: func(c *Config) { c.Protocol = 1 }, wantErr: rpc.ErrIncompatibleProtocol},
		{name: "invalid build", mutate: func(c *Config) { c.Build = buildinfo.Info{Version: "dev"} }},
		{name: "empty build", mutate: func(c *Config) { c.Build = buildinfo.Info{} }},
		{name: "relative sftp path", mutate: func(c *Config) { c.SFTPPath = "sftp-server" }},
		{name: "negative max connections", mutate: func(c *Config) { c.MaxConnections = -1 }},
		{name: "negative terminate grace", mutate: func(c *Config) { c.TerminateGrace = -1 }},
		{name: "negative handshake timeout", mutate: func(c *Config) { c.HandshakeTimeout = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if got, err := NewServer(cfg); err == nil {
				t.Fatalf("NewServer(%+v) succeeded: %+v", cfg, got)
			} else if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewServer error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestStartupProtocolConstants(t *testing.T) {
	if StartupProtocolVersion != 1 {
		t.Fatalf("StartupProtocolVersion = %d, want 1", StartupProtocolVersion)
	}
	if TokenPrompt != "JMS_SERVE_TOKEN" {
		t.Fatalf("TokenPrompt = %q, want JMS_SERVE_TOKEN", TokenPrompt)
	}
	if rpc.ProtocolVersion != 3 {
		t.Fatalf("rpc.ProtocolVersion = %d, want 3", rpc.ProtocolVersion)
	}
}

func TestListenHostsAreLoopback(t *testing.T) {
	// Documents the explicit allowlist behavior: a loopback host must be an
	// IP literal in 127/8 or ::1, or the name localhost.
	for _, host := range []string{"127.0.0.1", "127.1.2.3", "::1", "localhost"} {
		if _, _, err := ParseListen(net.JoinHostPort(host, "0")); err != nil {
			t.Errorf("ParseListen(%q) rejected loopback host: %v", host, err)
		}
	}
}
