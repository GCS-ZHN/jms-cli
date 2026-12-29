package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

func TestReadReadinessDrainsLineAfterExit(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readEnd.Close() }()
	line, err := json.Marshal(Readiness{OK: false, Code: codeOwnerExists, Error: "another tunnel owner already exists"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeEnd.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := writeEnd.Close(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	close(exited)
	ready, err := readReadiness(context.Background(), readEnd, time.Second, exited)
	if err != nil {
		t.Fatalf("readReadiness: %v", err)
	}
	if ready.OK || ready.Code != codeOwnerExists {
		t.Fatalf("readiness = %+v, want owner_exists failure", ready)
	}
	if classified := errForCode(ready.Code, ready.Error); !errors.Is(classified, ErrOwnerExists) {
		t.Fatalf("classified error = %v, want ErrOwnerExists", classified)
	}
}

func TestReadReadinessEmptyAfterExitFailsPromptly(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readEnd.Close() }()
	if err := writeEnd.Close(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	close(exited)
	start := time.Now()
	if _, err := readReadiness(context.Background(), readEnd, 5*time.Second, exited); err == nil {
		t.Fatal("empty readiness accepted")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("empty readiness took %v, want a prompt drain failure", elapsed)
	}
}
