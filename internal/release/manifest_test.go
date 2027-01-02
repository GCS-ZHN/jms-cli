package release

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testArchive(t *testing.T, name, binary string, data []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	if strings.HasSuffix(name, ".zip") {
		zw := zip.NewWriter(&buf)
		w, err := zw.Create(binary)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: binary, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes(), SHA256Hex(data)
}

func signedFixture(t *testing.T) (*Manifest, []byte, *ecdsa.PrivateKey, Keys) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, err := EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := ParseKeysPEM(pubPEM)
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("replacement jms test binary")
	archive, binaryHash := testArchive(t, "jms-cli_1.2.4_darwin_arm64.tar.gz", "jms", binary)
	m := &Manifest{
		Channel: "stable", Tag: "v1.2.4", Version: "1.2.4",
		Commit: "0123456789abcdef0123456789abcdef01234567",
		Assets: []Asset{{
			OS: "darwin", Arch: "arm64", ArchiveName: "jms-cli_1.2.4_darwin_arm64.tar.gz",
			ArchiveSize: int64(len(archive)), ArchiveHash: SHA256Hex(archive),
			BinaryName: "jms", BinarySize: int64(len(binary)), BinaryHash: binaryHash,
		}},
	}
	data, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	return m, data, key, keys
}

func TestManifestSignVerifyAndParse(t *testing.T) {
	m, data, key, keys := signedFixture(t)
	sig, err := Sign(data, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyAny(data, map[string][]byte{keys[0].ID: sig}, keys); err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Version != m.Version || len(parsed.Assets) != 1 || parsed.Assets[0] != m.Assets[0] {
		t.Fatalf("parsed manifest differs: %#v", parsed)
	}
	changed := append([]byte(nil), data...)
	changed[0] ^= 1
	if err := VerifyAny(changed, map[string][]byte{keys[0].ID: sig}, keys); err == nil {
		t.Fatal("modified manifest verified")
	}
}

func TestManifestRejectsAmbiguousAssetLines(t *testing.T) {
	m, data, _, _ := signedFixture(t)
	line := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	line = append(line, line[len(line)-1])
	if _, err := Parse([]byte(strings.Join(line, "\n") + "\n")); err == nil {
		t.Fatal("duplicate asset accepted")
	}
	if _, err := m.Selection("linux", "amd64"); err == nil {
		t.Fatal("missing platform accepted")
	}
}

func TestReadBinaryRejectsLinksAndNestedPaths(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "bin/jms", Mode: 0o755, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "jms", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/bin/sh"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBinary(p, "jms"); err == nil {
		t.Fatal("symlink executable accepted")
	}
}

func TestCNGPublicBlobMatchesP384Key(t *testing.T) {
	_, _, key, _ := signedFixture(t)
	blob, err := CNGPublicBlob(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(blob) != 104 || blob[0] != 'E' || blob[1] != 'C' || blob[2] != 'K' || blob[3] != '3' {
		t.Fatalf("unexpected CNG blob: %x", blob[:8])
	}
	raw := elliptic.Marshal(elliptic.P384(), key.PublicKey.X, key.PublicKey.Y)
	if !bytes.Equal(blob[8:], raw[1:]) {
		t.Fatal("CNG coordinates differ from P-384 public key")
	}
}

func TestProductionKeysAreAvailable(t *testing.T) {
	keys, err := ProductionKeys()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) == 0 {
		t.Fatal("no production keys")
	}
	for _, key := range keys {
		if len(key.ID) != 32 || key.Public.Curve != elliptic.P384() {
			t.Fatalf("invalid production trust key %q", key.ID)
		}
	}
}

func TestInstallerKeyCopiesMatchTrustStore(t *testing.T) {
	keys, err := ProductionKeys()
	if err != nil {
		t.Fatal(err)
	}
	shell, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	powershell, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	shellKeys, err := ParseKeysPEM(shell)
	if err != nil {
		t.Fatalf("parse shell installer keys: %v", err)
	}
	if len(shellKeys) != len(keys) {
		t.Fatalf("shell installer embeds %d keys, trust store has %d", len(shellKeys), len(keys))
	}
	for i := range keys {
		if shellKeys[i].ID != keys[i].ID || !bytes.Equal(shellKeys[i].SPKI, keys[i].SPKI) {
			t.Fatalf("shell installer key %s differs from %s", shellKeys[i].ID, keys[i].ID)
		}
		blob, err := CNGPublicBlob(keys[i].Public)
		if err != nil {
			t.Fatal(err)
		}
		encoded := base64.StdEncoding.EncodeToString(blob)
		if !bytes.Contains(powershell, []byte(keys[i].ID)) || !bytes.Contains(powershell, []byte(encoded)) {
			t.Fatalf("PowerShell installer does not embed key %s", keys[i].ID)
		}
	}
}

func TestOpenSSLVerifiesGoSignatureIfAvailable(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not available")
	}
	_, data, key, _ := signedFixture(t)
	pub, err := EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := Sign(data, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "key.pem")
	sigPath := filepath.Join(dir, "manifest.sig")
	manifestPath := filepath.Join(dir, "release.manifest")
	for path, content := range map[string][]byte{pubPath: pub, sigPath: sig, manifestPath: data} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(openssl, "dgst", "-sha384", "-verify", pubPath, "-signature", sigPath, manifestPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("OpenSSL rejected Go P-384 signature: %v\n%s", err, out)
	}
}

func TestManifestFromAllReleaseArtifacts(t *testing.T) {
	dir := t.TempDir()
	for _, osName := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			name := "jms-cli_9.9.9_" + osName + "_" + arch + ".tar.gz"
			data, _ := testArchive(t, name, "jms", []byte("binary-"+osName+"-"+arch))
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	windowsName := "jms-cli_9.9.9_windows_amd64.zip"
	windowsData, _ := testArchive(t, windowsName, "jms.exe", []byte("binary-windows-amd64"))
	if err := os.WriteFile(filepath.Join(dir, windowsName), windowsData, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := ManifestFromArtifacts(dir, "9.9.9", strings.Repeat("c", 40))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Assets) != 5 {
		t.Fatalf("assets = %d", len(m.Assets))
	}
	sel, err := m.Selection("windows", "amd64")
	if err != nil || sel.BinaryName != "jms.exe" {
		t.Fatalf("windows selection = %#v, %v", sel, err)
	}
}
