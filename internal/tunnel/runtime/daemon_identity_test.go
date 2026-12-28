//go:build linux || darwin

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestDaemonRejectsStartupForAnotherBuild(t *testing.T) {
	js := newFakeJS(t)
	req := startRequest(js, "")
	cfg := StartupConfig{
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       testBuildA,
		Target:          req.Target,
		Session:         req.SessionState,
		Helper:          req.Helper,
		IdleTimeout:     req.IdleTimeout,
		RuntimeDir:      shortRuntimeDir(t),
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ready bytes.Buffer
	own := testBuildB
	err = runDaemon(context.Background(), daemonOptions{
		newOpener: newFakeOpener,
		stdin:     bytes.NewReader(data),
		readiness: &ready,
		ownBuild:  &own,
	})
	if !errors.Is(err, ErrIncompatible) {
		t.Fatalf("runDaemon error = %v, want ErrIncompatible", err)
	}
	var result Readiness
	if err := json.Unmarshal(bytes.TrimSpace(ready.Bytes()), &result); err != nil {
		t.Fatalf("readiness JSON: %v (%q)", err, ready.String())
	}
	if result.OK || result.Code != codeIncompatible {
		t.Fatalf("readiness = %+v, want incompatible failure", result)
	}
	// No JumpServer API or socket was touched: the build check runs before
	// session restoration or owner setup.
	if reqs, _, _ := js.counts(); reqs != 0 {
		t.Fatalf("asset requests = %d, want 0", reqs)
	}
}
