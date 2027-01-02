//go:build windows

package release

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type ecdsaSignature struct {
	R, S *big.Int
}

// highBitSignature returns a valid signature whose r and s both require DER
// sign padding. PowerShell's DER-to-P1363 conversion used to reject precisely
// this common case.
func highBitSignature(t *testing.T, key *ecdsa.PrivateKey) ([]byte, []byte) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		data := []byte(fmt.Sprintf("high-bit signature vector %d", i))
		sig, err := Sign(data, key)
		if err != nil {
			t.Fatal(err)
		}
		var parsed ecdsaSignature
		if _, err := asn1.Unmarshal(sig, &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.R.BitLen() == 384 && parsed.S.BitLen() == 384 {
			return data, sig
		}
	}
	t.Fatal("could not obtain a signature with both scalars using their top bit")
	return nil, nil
}

func TestPowerShellVerifierAcceptsPaddedDerScalars(t *testing.T) {
	powershell, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("Windows PowerShell is not available")
	}
	script, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	script = bytes.ReplaceAll(script, []byte("\r\n"), []byte("\n"))
	const startMarker = "Add-Type -TypeDefinition @'\n"
	start := bytes.Index(script, []byte(startMarker))
	if start < 0 {
		t.Fatal("installer no longer contains the verifier source")
	}
	rest := script[start+len(startMarker):]
	end := bytes.Index(rest, []byte("\n'@"))
	if end < 0 {
		t.Fatal("verifier here-string is not terminated")
	}
	csharp := rest[:end]

	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data, sig := highBitSignature(t, key)
	blob, err := CNGPublicBlob(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), data...)
	tampered[0] ^= 1
	scriptText := strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		"Add-Type -AssemblyName System.Core -ErrorAction Stop",
		"Add-Type -TypeDefinition @'",
		string(csharp),
		"'@",
		"$data = [Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString(data) + "')",
		"$bad = [Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString(tampered) + "')",
		"$sig = [Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString(sig) + "')",
		"$blob = '" + base64.StdEncoding.EncodeToString(blob) + "'",
		"if (-not [JmsReleaseVerifier]::Verify($data, $sig, $blob)) { throw 'valid padded DER signature was rejected' }",
		"if ([JmsReleaseVerifier]::Verify($bad, $sig, $blob)) { throw 'modified data was accepted' }",
		"",
	}, "\n")
	path := filepath.Join(t.TempDir(), "verify-vectors.ps1")
	if err := os.WriteFile(path, []byte(scriptText), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(powershell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PowerShell verifier rejected or crashed: %v\n%s", err, out)
	}
}
