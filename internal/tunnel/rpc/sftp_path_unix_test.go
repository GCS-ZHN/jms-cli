//go:build linux || darwin

package rpc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
