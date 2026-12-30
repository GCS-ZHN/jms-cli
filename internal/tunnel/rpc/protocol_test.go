package rpc

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

func TestCheckProtocol(t *testing.T) {
	if err := CheckProtocol(ProtocolVersion); err != nil {
		t.Fatalf("CheckProtocol(current) = %v", err)
	}
	for _, v := range []int{-1, 0, 1, ProtocolVersion + 1, 99} {
		if err := CheckProtocol(v); !errors.Is(err, ErrIncompatibleProtocol) {
			t.Errorf("CheckProtocol(%d) = %v, want ErrIncompatibleProtocol", v, err)
		}
	}
}

func TestCapabilities(t *testing.T) {
	caps := Capabilities()
	want := []string{CapExec, CapPTY, CapStdio, CapSFTP, CapTCP}
	if len(caps) != len(want) {
		t.Fatalf("Capabilities() = %v, want %v", caps, want)
	}
	for i := range want {
		if caps[i] != want[i] {
			t.Fatalf("Capabilities()[%d] = %q, want %q", i, caps[i], want[i])
		}
	}
	// Returned slice must be a copy.
	caps[0] = "mutated"
	if Capabilities()[0] != CapExec {
		t.Fatal("Capabilities() exposes shared state")
	}
}

func TestCollectTerminalEnvPreservesPresenceAndFilters(t *testing.T) {
	environ := []string{
		"PATH=/usr/bin",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"NO_COLOR=",
		"CLICOLOR_FORCE=1",
		"TERM_PROGRAM=iTerm.app",
		"TERM_PROGRAM_VERSION=3.5",
		"COLORFGBG=15;0",
		"FORCE_COLOR=2",
		"CLICOLOR=0",
		"UNKNOWN=secret",
		"NO_COLOR=1",
		"TERM_PROGRAM=bad\nvalue",
		"malformed",
	}
	got := CollectTerminalEnv(environ)
	want := map[string]string{
		"COLORTERM":            "truecolor",
		"NO_COLOR":             "1", // last valid occurrence wins
		"CLICOLOR_FORCE":       "1",
		"TERM_PROGRAM":         "iTerm.app",
		"TERM_PROGRAM_VERSION": "3.5",
		"COLORFGBG":            "15;0",
		"FORCE_COLOR":          "2",
		"CLICOLOR":             "0",
	}
	if len(got) != len(want) {
		t.Fatalf("CollectTerminalEnv = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("CollectTerminalEnv[%q] = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["TERM"]; ok {
		t.Error("CollectTerminalEnv included TERM, which must travel in the term field")
	}
	// A present-but-empty variable must still be present in the map.
	got = CollectTerminalEnv([]string{"NO_COLOR=", "CLICOLOR="})
	if v, ok := got["NO_COLOR"]; !ok || v != "" {
		t.Fatalf("NO_COLOR presence/empty not preserved: %#v", got)
	}
	if v, ok := got["CLICOLOR"]; !ok || v != "" {
		t.Fatalf("CLICOLOR presence/empty not preserved: %#v", got)
	}
	if got := CollectTerminalEnv([]string{"PATH=/bin"}); got != nil {
		t.Fatalf("CollectTerminalEnv with no allowlisted vars = %#v, want nil", got)
	}
}

func TestNormalizePTYRequest(t *testing.T) {
	got, err := normalizePTYRequest(PTYRequest{})
	if err != nil {
		t.Fatalf("default request: %v", err)
	}
	if got.Term != DefaultTerm || got.Cols != DefaultCols || got.Rows != DefaultRows || got.Env != nil {
		t.Fatalf("defaults = %+v", got)
	}
	got, err = normalizePTYRequest(PTYRequest{
		Term: "screen-256color",
		Cols: 100,
		Rows: 40,
		Env:  map[string]string{"COLORTERM": "truecolor", "NO_COLOR": ""},
	})
	if err != nil {
		t.Fatalf("valid request: %v", err)
	}
	if got.Term != "screen-256color" || got.Cols != 100 || got.Rows != 40 {
		t.Fatalf("normalized = %+v", got)
	}
	if v, ok := got.Env["NO_COLOR"]; !ok || v != "" {
		t.Fatalf("empty NO_COLOR not preserved: %#v", got.Env)
	}
	if got.Env["COLORTERM"] != "truecolor" {
		t.Fatalf("COLORTERM = %q", got.Env["COLORTERM"])
	}

	tooMany := make(map[string]string)
	for _, k := range TerminalEnvKeys() {
		tooMany[k] = "1"
	}
	tooMany["COLORTERM"] = "x"
	tooMany["CLICOLOR"] = "1" // map keys are unique, so force length with extras below
	// Build a map larger than the entry limit using only allowlisted keys is
	// impossible (8 keys < 16), so test the value/length/allowlist rules
	// instead. This assertion documents that all allowlisted keys fit.
	if len(tooMany) > maxPTYEnvEntries {
		t.Fatalf("test setup: %d entries > limit", len(tooMany))
	}

	bad := []struct {
		name string
		req  PTYRequest
	}{
		{name: "term in env", req: PTYRequest{Env: map[string]string{"TERM": "xterm"}}},
		{name: "unknown key", req: PTYRequest{Env: map[string]string{"LD_PRELOAD": "/tmp/x.so"}}},
		{name: "lowercase key", req: PTYRequest{Env: map[string]string{"colorterm": "truecolor"}}},
		{name: "value NUL", req: PTYRequest{Env: map[string]string{"NO_COLOR": "a\x00b"}}},
		{name: "value newline", req: PTYRequest{Env: map[string]string{"NO_COLOR": "a\nb"}}},
		{name: "value CR", req: PTYRequest{Env: map[string]string{"NO_COLOR": "a\rb"}}},
		{name: "value too long", req: PTYRequest{Env: map[string]string{"NO_COLOR": strings.Repeat("x", MaxEnvValueLen+1)}}},
		{name: "term too long", req: PTYRequest{Term: strings.Repeat("x", MaxTermLength+1)}},
		{name: "term with space", req: PTYRequest{Term: "xterm 256"}},
		{name: "term with equals", req: PTYRequest{Term: "xterm=evil"}},
		{name: "term non-ascii", req: PTYRequest{Term: "xterm\xff"}},
		{name: "negative cols", req: PTYRequest{Cols: -1}},
		{name: "negative rows", req: PTYRequest{Rows: -1}},
		{name: "cols too big", req: PTYRequest{Cols: MaxDimension + 1}},
		{name: "rows too big", req: PTYRequest{Rows: MaxDimension + 1}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizePTYRequest(tc.req); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("normalizePTYRequest error = %v, want ErrInvalidRequest", err)
			}
		})
	}
	// Every allowlisted key is accepted with an ordinary value.
	for _, key := range TerminalEnvKeys() {
		req := PTYRequest{Env: map[string]string{key: "value"}}
		if _, err := normalizePTYRequest(req); err != nil {
			t.Errorf("allowlisted key %s rejected: %v", key, err)
		}
	}
}

func TestBuildPTYEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/tester",
		"TERM=inherited-term",
		"COLORTERM=inherited-color",
		"NO_COLOR=1",
		"CLICOLOR=1",
		"FORCE_COLOR=1",
		"TERM_PROGRAM=inherited",
		"LANG=en_US.UTF-8",
	}
	extra := map[string]string{
		"COLORTERM":      "truecolor",
		"NO_COLOR":       "",
		"CLICOLOR_FORCE": "1",
	}
	env := buildPTYEnv(base, "xterm-256color", extra)
	values := make(map[string]string)
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		if _, dup := values[key]; dup {
			t.Errorf("duplicate env key %q", key)
		}
		values[key] = value
	}
	if values["PATH"] != "/usr/bin:/bin" || values["HOME"] != "/home/tester" || values["LANG"] != "en_US.UTF-8" {
		t.Errorf("non-terminal inherited vars were lost: %#v", values)
	}
	if values["TERM"] != "xterm-256color" {
		t.Errorf("TERM = %q, want requested term", values["TERM"])
	}
	if values["COLORTERM"] != "truecolor" {
		t.Errorf("COLORTERM = %q, want truecolor", values["COLORTERM"])
	}
	if v, ok := values["NO_COLOR"]; !ok || v != "" {
		t.Errorf("NO_COLOR presence/empty not preserved: %#v", values)
	}
	if values["CLICOLOR_FORCE"] != "1" {
		t.Errorf("CLICOLOR_FORCE = %q, want 1", values["CLICOLOR_FORCE"])
	}
	// Inherited terminal vars that were not requested must not leak.
	for _, key := range []string{"CLICOLOR", "FORCE_COLOR", "TERM_PROGRAM"} {
		if _, ok := values[key]; ok {
			t.Errorf("inherited %s leaked into the pty environment", key)
		}
	}
}

func TestExitMetadata(t *testing.T) {
	cases := []ExitStatus{
		{Code: 0, Signal: 0},
		{Code: 7, Signal: 0},
		{Code: 255, Signal: 0},
		{Code: 128 + 15, Signal: 15},
		{Code: 128 + 9, Signal: 9},
	}
	for _, want := range cases {
		payload, err := encodeExit(want)
		if err != nil {
			t.Fatalf("encodeExit(%+v): %v", want, err)
		}
		got, err := decodeExit(payload)
		if err != nil {
			t.Fatalf("decodeExit(%+v): %v", want, err)
		}
		if got != want {
			t.Fatalf("exit round trip = %+v, want %+v", got, want)
		}
	}
	if _, err := encodeExit(ExitStatus{Code: -1}); !errors.Is(err, ErrProtocol) {
		t.Errorf("encodeExit negative code error = %v, want ErrProtocol", err)
	}
	if _, err := encodeExit(ExitStatus{Code: 256}); !errors.Is(err, ErrProtocol) {
		t.Errorf("encodeExit code 256 error = %v, want ErrProtocol", err)
	}
	badPayloads := []string{
		`[]`,
		`null`,
		`{}`,
		`{"signal":0}`,
		`{"code":256}`,
		`{"code":-1}`,
		`{"code":0,"signal":9}`,
		`{"code":143,"signal":15,"extra":true}`,
		`not-json`,
		`{"code":"0"}`,
	}
	for _, payload := range badPayloads {
		_, err := decodeExit([]byte(payload))
		if payload == `{"code":143,"signal":15,"extra":true}` {
			// Unknown fields are ignored; this one is valid.
			if err != nil {
				t.Errorf("decodeExit(%s) = %v, want nil", payload, err)
			}
			continue
		}
		if !errors.Is(err, ErrProtocol) {
			t.Errorf("decodeExit(%s) = %v, want ErrProtocol", payload, err)
		}
	}
}

func TestServerErrorMetadata(t *testing.T) {
	payload, err := encodeServerError(ErrorCodeAuth, "authentication failed")
	if err != nil {
		t.Fatalf("encodeServerError: %v", err)
	}
	decoded := serverErrorFromPayload(payload)
	var se *ServerError
	if !errors.As(decoded, &se) {
		t.Fatalf("serverErrorFromPayload = %T, want *ServerError", decoded)
	}
	if se.Code != ErrorCodeAuth || se.Message != "authentication failed" {
		t.Fatalf("decoded = %+v", se)
	}
	if !errors.Is(decoded, ErrAuth) {
		t.Error("auth ServerError does not match ErrAuth")
	}
	if !strings.Contains(decoded.Error(), ErrorCodeAuth) {
		t.Errorf("ServerError.Error() = %q, missing code", decoded.Error())
	}
	// Mapping table.
	for code, target := range map[string]error{
		ErrorCodeAuth:            ErrAuth,
		ErrorCodeProtocol:        ErrIncompatibleProtocol,
		ErrorCodeSFTPUnavailable: ErrSFTPUnavailable,
		ErrorCodeBadRequest:      ErrInvalidRequest,
	} {
		err := &ServerError{Code: code, Message: "x"}
		if !errors.Is(err, target) {
			t.Errorf("ServerError{%s} does not match %v", code, target)
		}
	}
	// Oversized messages are truncated, not rejected.
	long := strings.Repeat("x", maxErrorMessageLen*2)
	payload, err = encodeServerError(ErrorCodeInternal, long)
	if err != nil {
		t.Fatalf("encodeServerError long: %v", err)
	}
	decoded = serverErrorFromPayload(payload)
	se = nil
	if !errors.As(decoded, &se) || len(se.Message) != maxErrorMessageLen {
		t.Fatalf("long message not truncated: %T len=%d", decoded, len(se.Message))
	}
	// Invalid codes and non-object metadata are protocol errors.
	for _, bad := range []string{`{}`, `{"code":""}`, `{"code":"bad code"}`, `{"code":"` + strings.Repeat("x", 80) + `"}`, `[]`, `null`} {
		if err := serverErrorFromPayload([]byte(bad)); !errors.Is(err, ErrProtocol) {
			t.Errorf("serverErrorFromPayload(%s) = %v, want ErrProtocol", bad, err)
		}
	}
}

func TestDecodeJSONObject(t *testing.T) {
	var got struct {
		A int    `json:"a"`
		B string `json:"b"`
	}
	if err := decodeJSONObject([]byte(` {"a":1,"b":"x","unknown":true} `), &got); err != nil {
		t.Fatalf("valid object: %v", err)
	}
	if got.A != 1 || got.B != "x" {
		t.Fatalf("decoded = %+v", got)
	}
	for _, bad := range []string{``, `null`, `[]`, `"x"`, `1`, `{`, `{"a":}`, `{"a":1} trailing`, `{"a":"not-an-int"}`} {
		if err := decodeJSONObject([]byte(bad), &got); !errors.Is(err, ErrProtocol) {
			t.Errorf("decodeJSONObject(%q) = %v, want ErrProtocol", bad, err)
		}
	}
}

func TestValidateCommand(t *testing.T) {
	if err := validateCommand("echo hi"); err != nil {
		t.Fatalf("valid command rejected: %v", err)
	}
	for _, bad := range []string{"", "   ", "\t\n", "echo\x00hi"} {
		if err := validateCommand(bad); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("validateCommand(%q) = %v, want ErrInvalidRequest", bad, err)
		}
	}
}

func TestResolveSFTPPath(t *testing.T) {
	candidates := DefaultSFTPCandidates()
	if len(candidates) == 0 {
		t.Fatal("DefaultSFTPCandidates is empty")
	}
	seen := make(map[string]bool)
	for _, c := range candidates {
		if !filepath.IsAbs(c) {
			t.Errorf("candidate %q is not absolute", c)
		}
		if seen[c] {
			t.Errorf("duplicate candidate %q", c)
		}
		seen[c] = true
	}
	candidates[0] = "/mutated"
	if DefaultSFTPCandidates()[0] == "/mutated" {
		t.Fatal("DefaultSFTPCandidates exposes shared state")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "fake-sftp")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatalf("write fake sftp: %v", err)
	}
	got, err := ResolveSFTPPath(script)
	if err != nil {
		t.Fatalf("ResolveSFTPPath(script) = %v", err)
	}
	if got != script {
		t.Fatalf("ResolveSFTPPath(script) = %q, want %q", got, script)
	}

	// Explicit override is the only path tried and must be usable.
	notExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write non-exec: %v", err)
	}
	for _, override := range []string{"relative/sftp-server", notExec, filepath.Join(dir, "missing"), dir} {
		if _, err := ResolveSFTPPath(override); !errors.Is(err, ErrSFTPUnavailable) {
			t.Errorf("ResolveSFTPPath(%q) = %v, want ErrSFTPUnavailable", override, err)
		}
	}
	// Empty override probes fixed candidates; whichever result it produces
	// must be absolute (or the error must be ErrSFTPUnavailable).
	if path, err := ResolveSFTPPath(""); err != nil {
		if !errors.Is(err, ErrSFTPUnavailable) {
			t.Errorf("ResolveSFTPPath(\"\") = %v, want ErrSFTPUnavailable", err)
		}
	} else if !filepath.IsAbs(path) {
		t.Errorf("resolved default sftp path %q is not absolute", path)
	}
}

func TestValidTokenLength(t *testing.T) {
	if !validTokenLength(testToken) {
		t.Fatal("testToken rejected")
	}
	for _, bad := range []string{
		"",
		strings.Repeat("a", MinTokenLength-1),
		strings.Repeat("a", MaxTokenLength+1),
		strings.Repeat("a", MinTokenLength-1) + " ",
		"abcdefghijklmnop\n",
		"abcdefghijklmnop\x7f",
	} {
		if validTokenLength(bad) {
			t.Errorf("validTokenLength(%q) = true, want false", bad)
		}
	}
	if !validTokenLength(strings.Repeat("a", MinTokenLength)) || !validTokenLength(strings.Repeat("a", MaxTokenLength)) {
		t.Error("token length boundaries rejected")
	}
}

func TestBuildInfoCheckForHandler(t *testing.T) {
	// Build identity is separate from the RPC protocol version.
	if testBuild.Version == "" || testBuild.Revision == "" {
		t.Fatal("testBuild is not verifiable")
	}
	dev := buildinfo.Info{Version: "dev"}
	if dev.Validate() == nil {
		t.Fatal("bare dev build unexpectedly verifies")
	}
}

// ensure bytes package is used even if test edits remove a use.
var _ = bytes.Equal
