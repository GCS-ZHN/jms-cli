package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/update"
)

func TestUpdateCommandCheckUsesExplicitSourcesWithoutLogin(t *testing.T) {
	h := newHarness(t)
	deps := h.deps()
	var got update.Options
	var calls int
	deps.Update = func(_ context.Context, opts update.Options) (update.Result, error) {
		calls++
		got = opts
		return update.Result{Current: "1.2.3", Latest: "1.3.0", Available: true}, nil
	}
	code := Run(context.Background(), []string{"update", "--check", "--source", "https://mirror.example/jms", "--source", "github"}, deps)
	h.requireExit(code, 0)
	if calls != 1 || !got.Check || len(got.Sources) != 2 || got.Sources[0] != "https://mirror.example/jms" {
		t.Fatalf("update options = %#v, calls = %d", got, calls)
	}
	requireContains(t, "check output", h.out(), "jms 1.3.0 is available (current 1.2.3)")
	if h.loginCalls != 0 || h.openCalls != 0 {
		t.Fatal("update --check touched JumpServer")
	}
}

func TestUpdateCommandReportsInstalledVersionAndErrors(t *testing.T) {
	h := newHarness(t)
	deps := h.deps()
	deps.Update = func(context.Context, update.Options) (update.Result, error) {
		return update.Result{Current: "1.2.3", Latest: "1.3.0", Available: true, Updated: true, Source: "https://mirror.example/jms"}, nil
	}
	code := Run(context.Background(), []string{"update"}, deps)
	h.requireExit(code, 0)
	requireContains(t, "update output", h.out(), "Release source: https://mirror.example/jms")
	requireContains(t, "update output", h.out(), "remote helpers were not updated")

	h = newHarness(t)
	deps = h.deps()
	deps.Update = func(context.Context, update.Options) (update.Result, error) {
		return update.Result{}, errors.New("signature is invalid")
	}
	code = Run(context.Background(), []string{"update"}, deps)
	h.requireExit(code, 1)
	requireContains(t, "update error", h.errOut(), "signature is invalid")
}
