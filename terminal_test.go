package jms_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli"
)

const fakeBackendName = "jms-test-terminal"

var errFakeOpen = errors.New("fake backend: open failed")

type backendOpenRecord struct {
	sessionBase string
	asset       jms.Asset
}

type fakeBackendTracker struct {
	mu    sync.Mutex
	opens []backendOpenRecord
	last  *fakeTerminal
}

func (tr *fakeBackendTracker) reset() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.opens = nil
	tr.last = nil
}

func (tr *fakeBackendTracker) terminal() *fakeTerminal {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.last
}

func (tr *fakeBackendTracker) lastOpen() (backendOpenRecord, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.opens) == 0 {
		return backendOpenRecord{}, false
	}
	return tr.opens[len(tr.opens)-1], true
}

var (
	fakeBackendOnce     sync.Once
	fakeBackendErr      error
	fakeBackendTrackerI = &fakeBackendTracker{}
)

// registerFakeBackends registers in-process test backends through the public
// RegisterBackend API exactly once per test process and resets the tracker.
func registerFakeBackends(t *testing.T) *fakeBackendTracker {
	t.Helper()
	fakeBackendOnce.Do(func() {
		fakeBackendErr = jms.RegisterBackend(fakeBackendName,
			func(ctx context.Context, session jms.Session, asset jms.Asset) (jms.Terminal, error) {
				base := &fakeTerminal{
					name:        fakeBackendName,
					sessionBase: session.BaseURL(),
					asset:       asset,
				}
				fakeBackendTrackerI.mu.Lock()
				fakeBackendTrackerI.opens = append(fakeBackendTrackerI.opens, backendOpenRecord{
					sessionBase: session.BaseURL(),
					asset:       asset,
				})
				fakeBackendTrackerI.last = base
				fakeBackendTrackerI.mu.Unlock()
				if asset.Name == "interactive" {
					return &fakeInteractiveTerminal{fakeTerminal: base}, nil
				}
				return base, nil
			},
			jms.CapabilityExec,
			jms.CapabilityInteractive,
		)
		if fakeBackendErr != nil {
			return
		}
		fakeBackendErr = jms.RegisterBackend("jms-test-open-error",
			func(ctx context.Context, session jms.Session, asset jms.Asset) (jms.Terminal, error) {
				return nil, errFakeOpen
			},
			jms.CapabilityExec,
		)
		if fakeBackendErr != nil {
			return
		}
		fakeBackendErr = jms.RegisterBackend("jms-test-nil-terminal",
			func(ctx context.Context, session jms.Session, asset jms.Asset) (jms.Terminal, error) {
				return nil, nil
			},
			jms.CapabilityExec,
		)
	})
	if fakeBackendErr != nil {
		t.Fatalf("register fake backends: %v", fakeBackendErr)
	}
	fakeBackendTrackerI.reset()
	return fakeBackendTrackerI
}

func TestBackendRegistryBuiltIns(t *testing.T) {
	names := jms.ListBackends()
	for _, want := range []string{"ssh", "ws"} {
		found := false
		for _, name := range names {
			if name == want {
				found = true
			}
		}
		if !found {
			t.Errorf("ListBackends() = %v, missing built-in backend %q (blank imports must register both)", names, want)
		}
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("ListBackends() = %v, want sorted order", names)
	}
	for _, backend := range []string{"ssh", "ws"} {
		caps := jms.BackendCapabilities(backend)
		for _, want := range []jms.Capability{jms.CapabilityExec, jms.CapabilityInteractive} {
			found := false
			for _, cap := range caps {
				if cap == want {
					found = true
				}
			}
			if !found {
				t.Errorf("BackendCapabilities(%q) = %v, missing %q", backend, caps, want)
			}
		}
	}
	if caps := jms.BackendCapabilities("no-such-backend"); caps != nil {
		t.Errorf("BackendCapabilities(unknown) = %v, want nil", caps)
	}
}

func TestOpenTerminalCustomBackend(t *testing.T) {
	tracker := registerFakeBackends(t)
	session := &fakeSession{baseURL: "https://jump.example.com", sessionID: "sid-123"}
	ctx := context.Background()

	if caps := jms.BackendCapabilities(fakeBackendName); len(caps) != 2 ||
		caps[0] != jms.CapabilityExec || caps[1] != jms.CapabilityInteractive {
		t.Errorf("BackendCapabilities(%q) = %v, want sorted exec+interactive", fakeBackendName, caps)
	}

	t.Run("exec-only terminal", func(t *testing.T) {
		asset := jms.Asset{ID: "asset-1", Name: "web-01", Account: "@USER", Protocol: "ssh"}
		term, err := jms.OpenTerminal(ctx, fakeBackendName, session, asset)
		if err != nil {
			t.Fatalf("OpenTerminal(%q): %v", fakeBackendName, err)
		}
		if term == nil {
			t.Fatal("OpenTerminal returned a nil terminal")
		}
		if got := term.BackendName(); got != fakeBackendName {
			t.Errorf("BackendName() = %q, want %q", got, fakeBackendName)
		}
		opened := tracker.terminal()
		if opened == nil {
			t.Fatal("registered backend open function was not called")
		}
		lastOpen, ok := tracker.lastOpen()
		if !ok {
			t.Fatal("tracker recorded no open call")
		}
		if lastOpen.sessionBase != session.baseURL {
			t.Errorf("backend open received session BaseURL %q, want %q", lastOpen.sessionBase, session.baseURL)
		}
		if lastOpen.asset != asset {
			t.Errorf("backend open received asset %+v, want %+v", lastOpen.asset, asset)
		}
		if _, ok := term.(jms.InteractiveTerminal); ok {
			t.Error("exec-only terminal unexpectedly implements InteractiveTerminal")
		}

		result, err := term.Execute(ctx, "uname -a", jms.ExecOptions{Timeout: 3 * time.Second})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if string(result.Stdout) != "fake stdout" || string(result.Stderr) != "fake stderr" || result.ExitCode != 7 {
			t.Errorf("Execute result = %+v", result)
		}
		calls := opened.execSnapshot()
		if len(calls) != 1 {
			t.Fatalf("terminal recorded %d exec calls, want 1", len(calls))
		}
		if calls[0].command != "uname -a" || calls[0].opts.Timeout != 3*time.Second {
			t.Errorf("forwarded exec call = %+v, want command and 3s timeout", calls[0])
		}

		// Partial output captured before a failure must survive the facade even
		// though Execute also returns an error.
		execErr := errors.New("fake backend: execution interrupted")
		opened.execFn = func(ctx context.Context, command string, opts jms.ExecOptions) (jms.ExecResult, error) {
			return jms.ExecResult{Stdout: []byte("partial output"), Stderr: []byte("partial stderr"), ExitCode: 1}, execErr
		}
		partial, err := term.Execute(ctx, "sleep 60", jms.ExecOptions{Timeout: time.Second})
		if !errors.Is(err, execErr) {
			t.Errorf("Execute error = %v, want backend error", err)
		}
		if string(partial.Stdout) != "partial output" || string(partial.Stderr) != "partial stderr" || partial.ExitCode != 1 {
			t.Errorf("Execute partial result = %+v, want captured bytes and exit code preserved", partial)
		}

		if err := term.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := opened.closeCount(); got != 1 {
			t.Errorf("forwarded Close count = %d, want 1", got)
		}
	})

	t.Run("interactive terminal", func(t *testing.T) {
		asset := jms.Asset{ID: "asset-2", Name: "interactive", Account: "@USER", Protocol: "ssh"}
		term, err := jms.OpenTerminal(ctx, fakeBackendName, session, asset)
		if err != nil {
			t.Fatalf("OpenTerminal(interactive): %v", err)
		}
		interactive, ok := term.(jms.InteractiveTerminal)
		if !ok {
			t.Fatal("interactive backend does not satisfy InteractiveTerminal")
		}
		if err := interactive.Interactive(ctx); err != nil {
			t.Fatalf("Interactive: %v", err)
		}
		opened := tracker.terminal()
		if got := opened.interactiveCount(); got != 1 {
			t.Errorf("forwarded Interactive count = %d, want 1", got)
		}
		// The interactive terminal still satisfies the plain Terminal contract.
		if _, err := term.Execute(ctx, "true", jms.ExecOptions{}); err != nil {
			t.Fatalf("Execute on interactive terminal: %v", err)
		}
		if err := term.Close(); err != nil {
			t.Fatalf("Close on interactive terminal: %v", err)
		}
	})
}

func TestOpenTerminalBuiltInRouting(t *testing.T) {
	t.Run("ssh routes to the registered built-in backend", func(t *testing.T) {
		session := &fakeSession{baseURL: "https://jump.example.com"}
		term, err := jms.OpenTerminal(context.Background(), "ssh", session, jms.Asset{ID: "asset-1", Account: "@USER"})
		if err == nil {
			if term != nil {
				_ = term.Close()
			}
			t.Fatal("OpenTerminal(ssh) with a failing token returned no error, want setup failure")
		}
		if term != nil {
			t.Errorf("OpenTerminal(ssh) returned a terminal alongside error %v", err)
		}
		if errors.Is(err, jms.ErrUnknownBackend) {
			t.Fatalf("built-in ssh backend is not registered: %v", err)
		}
		calls := session.tokenCallsSnapshot()
		if len(calls) == 0 {
			t.Fatal("built-in ssh backend never called session.CreateConnectionToken")
		}
		for _, call := range calls {
			if call.protocol != "ssh" || call.connectMethod != "web_cli" {
				t.Errorf("ssh token call = %+v, want protocol ssh and connect_method web_cli", call)
			}
			if call.asset.ID != "asset-1" || call.asset.Account != "@USER" {
				t.Errorf("ssh token call asset = %+v, want public asset forwarded", call.asset)
			}
		}
	})

	t.Run("ws and websocket alias route to the ws backend", func(t *testing.T) {
		for _, backend := range []string{"ws", "websocket", " WS "} {
			session := &fakeSession{baseURL: "https://jump.example.com"}
			term, err := jms.OpenTerminal(context.Background(), backend, session, jms.Asset{ID: "asset-1", Account: "@USER"})
			if err == nil {
				if term != nil {
					_ = term.Close()
				}
				t.Fatalf("OpenTerminal(%q) with a failing token returned no error", backend)
			}
			if errors.Is(err, jms.ErrUnknownBackend) {
				t.Fatalf("OpenTerminal(%q): ws backend is not registered: %v", backend, err)
			}
			calls := session.tokenCallsSnapshot()
			if len(calls) == 0 {
				t.Fatalf("OpenTerminal(%q): built-in ws backend never called session.CreateConnectionToken", backend)
			}
			for _, call := range calls {
				if call.protocol != "ssh" || call.connectMethod != "web_cli" {
					t.Errorf("OpenTerminal(%q) token call = %+v, want ssh/web_cli", backend, call)
				}
			}
		}
	})

	t.Run("auto tries ssh then ws and joins failures", func(t *testing.T) {
		session := &fakeSession{baseURL: "https://jump.example.com"}
		term, err := jms.OpenTerminal(context.Background(), "", session, jms.Asset{ID: "asset-1", Account: "@USER"})
		if err == nil {
			if term != nil {
				_ = term.Close()
			}
			t.Fatal("OpenTerminal(auto) with a failing token returned no error")
		}
		if term != nil {
			t.Errorf("OpenTerminal(auto) returned a terminal alongside error %v", err)
		}
		if errors.Is(err, jms.ErrUnknownBackend) || errors.Is(err, jms.ErrNoBackends) {
			t.Fatalf("auto did not use the built-in backends: %v", err)
		}
		text := err.Error()
		if !strings.Contains(text, "ssh") || !strings.Contains(text, "ws") {
			t.Errorf("auto error %q does not mention both ssh and ws", text)
		}
		if got := len(session.tokenCallsSnapshot()); got < 2 {
			t.Errorf("auto made %d token calls, want at least 2 (ssh and ws)", got)
		}
	})

	t.Run("unknown explicit backend fails without trying others", func(t *testing.T) {
		session := &fakeSession{baseURL: "https://jump.example.com"}
		term, err := jms.OpenTerminal(context.Background(), "no-such-backend", session, jms.Asset{})
		if err == nil {
			t.Fatal("OpenTerminal(unknown) succeeded, want ErrUnknownBackend")
		}
		if term != nil {
			t.Errorf("OpenTerminal(unknown) returned a terminal alongside error %v", err)
		}
		if !errors.Is(err, jms.ErrUnknownBackend) {
			t.Errorf("error %v does not match ErrUnknownBackend", err)
		}
		if !strings.Contains(err.Error(), "no-such-backend") {
			t.Errorf("error %q does not name the unknown backend", err.Error())
		}
		if calls := session.tokenCallsSnapshot(); len(calls) != 0 {
			t.Errorf("unknown backend still used the session: %v", calls)
		}
	})

	t.Run("nil session is rejected", func(t *testing.T) {
		term, err := jms.OpenTerminal(context.Background(), "auto", nil, jms.Asset{})
		if err == nil || term != nil {
			t.Fatalf("OpenTerminal(nil session) = (%v, %v), want error", term, err)
		}
		if !strings.Contains(err.Error(), "session must not be nil") {
			t.Errorf("error = %q, want nil-session explanation", err.Error())
		}
	})
}

func TestOpenTerminalBackendErrors(t *testing.T) {
	registerFakeBackends(t)
	session := &fakeSession{baseURL: "https://jump.example.com"}

	t.Run("open error is forwarded", func(t *testing.T) {
		term, err := jms.OpenTerminal(context.Background(), "jms-test-open-error", session, jms.Asset{})
		if err == nil || term != nil {
			t.Fatalf("OpenTerminal(open-error) = (%v, %v), want error", term, err)
		}
		if !errors.Is(err, errFakeOpen) {
			t.Errorf("error %v does not wrap the backend open error", err)
		}
	})

	t.Run("nil terminal from backend is rejected", func(t *testing.T) {
		term, err := jms.OpenTerminal(context.Background(), "jms-test-nil-terminal", session, jms.Asset{})
		if err == nil || term != nil {
			t.Fatalf("OpenTerminal(nil-terminal) = (%v, %v), want error", term, err)
		}
		if !strings.Contains(err.Error(), "nil terminal") {
			t.Errorf("error = %q, want nil-terminal explanation", err.Error())
		}
	})
}

func TestRegisterBackendValidation(t *testing.T) {
	registerFakeBackends(t)

	if err := jms.RegisterBackend("jms-test-empty-name", nil); err == nil {
		t.Error("RegisterBackend accepted a nil open function")
	}
	noop := func(ctx context.Context, session jms.Session, asset jms.Asset) (jms.Terminal, error) {
		return nil, errors.New("not used")
	}
	if err := jms.RegisterBackend("", noop); err == nil {
		t.Error("RegisterBackend accepted an empty backend name")
	}
	if err := jms.RegisterBackend("ssh", noop); err == nil {
		t.Error("RegisterBackend accepted a duplicate built-in backend name")
	}
	if err := jms.RegisterBackend(fakeBackendName, noop); err == nil {
		t.Error("RegisterBackend accepted a duplicate custom backend name")
	}
	if caps := jms.BackendCapabilities("jms-test-empty-name"); caps != nil {
		t.Errorf("rejected registration left capabilities behind: %v", caps)
	}
	if _, err := jms.OpenTerminal(context.Background(), "jms-test-empty-name", &fakeSession{}, jms.Asset{}); !errors.Is(err, jms.ErrUnknownBackend) {
		t.Errorf("rejected registration is usable: %v", err)
	}
}
