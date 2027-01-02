//go:build windows

package update

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsTransactionReplacesAliasesAndCanRollback(t *testing.T) {
	dir := t.TempDir()
	jmsPath := filepath.Join(dir, "jms.exe")
	aliasPath := filepath.Join(dir, "jumpserver.exe")
	old := []byte("old executable")
	if err := os.WriteFile(jmsPath, old, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aliasPath, old, 0o755); err != nil {
		t.Fatal(err)
	}
	txDir := filepath.Join(dir, "tx")
	if err := os.Mkdir(txDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(txDir, "payload.exe")
	newBytes := []byte("new executable")
	if err := os.WriteFile(payloadPath, newBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	tx := updateTransaction{
		Version: "1.3.0", Targets: []string{jmsPath, aliasPath},
		Payload: payloadPath, PayloadSum: sumBytes(newBytes),
	}
	if err := applyTransaction(&tx); err != nil {
		t.Fatal(err)
	}
	for _, target := range tx.Targets {
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, newBytes) {
			t.Fatalf("%s was not replaced", target)
		}
	}
	if err := rollbackWindows(&tx, filepath.Join(txDir, "backup")); err != nil {
		t.Fatal(err)
	}
	for _, target := range tx.Targets {
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, old) {
			t.Fatalf("%s was not rolled back", target)
		}
	}
}

func TestWindowsTargetsComeFromInstallReceipt(t *testing.T) {
	dir := t.TempDir()
	jmsPath := filepath.Join(dir, "jms.exe")
	aliasPath := filepath.Join(dir, "jumpserver.exe")
	for _, path := range []string{jmsPath, aliasPath, filepath.Join(dir, ReceiptName)} {
		content := []byte("old")
		if filepath.Base(path) == ReceiptName {
			content = []byte("jms-install 1\nbinary jms.exe\nalias jumpserver.exe\n")
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := windowsTargets(aliasPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("targets = %#v", targets)
	}
}
