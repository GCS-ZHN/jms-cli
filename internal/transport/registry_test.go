package transport

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

type registryTestTerminal struct {
	name string
}

func (t *registryTestTerminal) Execute(context.Context, string, ExecOptions) (ExecResult, error) {
	return ExecResult{}, errors.New("not called")
}
func (t *registryTestTerminal) Close() error        { return nil }
func (t *registryTestTerminal) BackendName() string { return t.name }

func TestRegistryExplicitAndAutoOrder(t *testing.T) {
	reg := NewRegistry()
	var calls []string
	register := func(name string, err error) {
		t.Helper()
		if err := reg.Register(name, func(context.Context, jumpserver.Session, jumpserver.Asset) (Terminal, error) {
			calls = append(calls, name)
			if err != nil {
				return nil, err
			}
			return &registryTestTerminal{name: name}, nil
		}, CapabilityExec, CapabilityInteractive); err != nil {
			t.Fatal(err)
		}
	}
	register("ws", nil)
	register("ssh", errors.New("ssh unavailable"))

	term, err := reg.Open(context.Background(), "auto", nil, jumpserver.Asset{})
	if err != nil {
		t.Fatal(err)
	}
	if term.BackendName() != "ws" {
		t.Fatalf("AUTO selected %q", term.BackendName())
	}
	if !reflect.DeepEqual(calls, []string{"ssh", "ws"}) {
		t.Fatalf("AUTO call order = %v", calls)
	}
	if got := reg.Capabilities("ws"); !reflect.DeepEqual(got, []Capability{CapabilityExec, CapabilityInteractive}) {
		t.Fatalf("capabilities = %v", got)
	}
	if got := reg.List(); !reflect.DeepEqual(got, []string{"ssh", "ws"}) {
		t.Fatalf("list = %v", got)
	}
}

func TestRegistryDoesNotHideUnknownOrDuplicate(t *testing.T) {
	reg := NewRegistry()
	open := func(context.Context, jumpserver.Session, jumpserver.Asset) (Terminal, error) {
		return &registryTestTerminal{name: "ssh"}, nil
	}
	if _, err := reg.Open(context.Background(), "nope", nil, jumpserver.Asset{}); !errors.Is(err, ErrUnknownBackend) {
		t.Fatalf("unknown backend error = %v", err)
	}
	if err := reg.Register("ssh", open); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("ssh", open); err == nil {
		t.Fatal("duplicate registration must fail")
	}
	if err := reg.Register("", open); err == nil {
		t.Fatal("empty registration must fail")
	}
	if err := reg.Register("nil", nil); err == nil {
		t.Fatal("nil open must fail")
	}
	if _, err := reg.Open(context.Background(), "auto", nil, jumpserver.Asset{}); err != nil {
		t.Fatalf("AUTO without ws should still use ssh: %v", err)
	}
}

func TestRegistryAutoReportsAllFailuresAndHonorsCancellation(t *testing.T) {
	reg := NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	for _, name := range []string{"ssh", "ws"} {
		name := name
		if err := reg.Register(name, func(context.Context, jumpserver.Session, jumpserver.Asset) (Terminal, error) {
			calls++
			cancel()
			return nil, errors.New("setup failed")
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := reg.Open(ctx, "auto", nil, jumpserver.Asset{})
	if err == nil || !strings.Contains(err.Error(), "setup failed") {
		t.Fatalf("expected setup failure, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("AUTO kept trying after cancellation: %d calls", calls)
	}

	if _, err := NewRegistry().Open(context.Background(), "auto", nil, jumpserver.Asset{}); !errors.Is(err, ErrNoBackends) {
		t.Fatalf("empty AUTO error = %v", err)
	}
}
