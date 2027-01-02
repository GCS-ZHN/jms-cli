package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/release"
)

type releaseFixture struct {
	manifest []byte
	sig      []byte
	keyID    string
	keys     release.Keys
	archive  []byte
	binary   []byte
}

func fixture(t *testing.T, version string) releaseFixture {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pem, err := release.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := release.ParseKeysPEM(pem)
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("new-jms-binary-" + version)
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("jms.exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(binary); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: "jms", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(binary); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	archive := buf.Bytes()
	ext := ".tar.gz"
	binaryName := "jms"
	if runtime.GOOS == "windows" {
		ext = ".zip"
		binaryName = "jms.exe"
	}
	archiveName := "jms-cli_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ext
	m := &release.Manifest{
		Channel: "stable", Version: version, Tag: "v" + version,
		Commit: strings.Repeat("a", 40),
		Assets: []release.Asset{{
			OS: runtime.GOOS, Arch: runtime.GOARCH, ArchiveName: archiveName,
			ArchiveSize: int64(len(archive)), ArchiveHash: release.SHA256Hex(archive),
			BinaryName: binaryName, BinarySize: int64(len(binary)), BinaryHash: release.SHA256Hex(binary),
		}},
	}
	data, err := m.Render()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := release.Sign(data, key)
	if err != nil {
		t.Fatal(err)
	}
	return releaseFixture{manifest: data, sig: sig, keyID: keys[0].ID, keys: keys, archive: archive, binary: binary}
}

func releaseServer(t *testing.T, fx releaseFixture) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/releases/latest/download/release.manifest":
			_, _ = w.Write(fx.manifest)
		case r.URL.Path == "/releases/latest/download/"+release.SignatureName(fx.keyID):
			_, _ = w.Write(fx.sig)
		case strings.HasPrefix(r.URL.Path, "/releases/download/"):
			_, _ = w.Write(fx.archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func executableFixture(t *testing.T) string {
	t.Helper()
	p := t.TempDir() + string(os.PathSeparator) + "jms"
	if err := os.WriteFile(p, []byte("old-jms-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckDoesNotDownloadOrModify(t *testing.T) {
	fx := fixture(t, "1.2.4")
	srv := releaseServer(t, fx)
	target := executableFixture(t)
	before, _ := os.ReadFile(target)
	var owners int32
	res, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		Check: true, ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
		CheckActiveOwners: func(context.Context) error { atomic.AddInt32(&owners, 1); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Available || res.Latest != "1.2.4" || res.Current != "1.2.3" {
		t.Fatalf("result = %#v", res)
	}
	if owners != 0 {
		t.Fatal("check consulted active owners")
	}
	after, _ := os.ReadFile(target)
	if !bytes.Equal(before, after) {
		t.Fatal("check modified executable")
	}
}

func TestRunReplacesExecutableAfterVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows replacement uses the asynchronous helper tested separately")
	}
	fx := fixture(t, "1.2.4")
	srv := releaseServer(t, fx)
	target := executableFixture(t)
	res, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.Source != srv.URL {
		t.Fatalf("result = %#v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, fx.binary) {
		t.Fatal("executable was not replaced with the verified bytes")
	}
}

func TestTamperedManifestNeverReplaces(t *testing.T) {
	fx := fixture(t, "1.2.4")
	fx.manifest = bytes.Replace(fx.manifest, []byte("1.2.4"), []byte("9.9.9"), 1)
	srv := releaseServer(t, fx)
	target := executableFixture(t)
	_, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("error = %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old-jms-binary" {
		t.Fatal("tampered release changed executable")
	}
}

func TestCorruptArchiveHashNeverReplaces(t *testing.T) {
	fx := fixture(t, "1.2.4")
	fx.archive = append(append([]byte(nil), fx.archive...), byte('x'))
	srv := releaseServer(t, fx)
	target := executableFixture(t)
	_, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "archive size mismatch") {
		t.Fatalf("error = %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old-jms-binary" {
		t.Fatal("corrupt archive changed executable")
	}
}

func TestActiveOwnerRefusalHappensBeforeDownload(t *testing.T) {
	fx := fixture(t, "1.2.4")
	var artifactRequests int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/releases/latest/download/release.manifest":
			_, _ = w.Write(fx.manifest)
		case strings.HasPrefix(r.URL.Path, "/releases/latest/download/release.manifest."):
			_, _ = w.Write(fx.sig)
		default:
			atomic.AddInt32(&artifactRequests, 1)
			_, _ = w.Write(fx.archive)
		}
	}))
	defer srv.Close()
	target := executableFixture(t)
	_, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
		CheckActiveOwners: func(context.Context) error { return errors.New("owner is running") },
	})
	if err == nil || !strings.Contains(err.Error(), "owner is running") {
		t.Fatalf("error = %v", err)
	}
	if artifactRequests != 0 {
		t.Fatal("archive download started before the owner check")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old-jms-binary" {
		t.Fatal("refused update changed executable")
	}
}

func TestNewerCurrentVersionIsNotDowngraded(t *testing.T) {
	fx := fixture(t, "1.2.4")
	srv := releaseServer(t, fx)
	target := executableFixture(t)
	res, err := Run(context.Background(), Options{
		Current: "1.3.0", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		Check: true, ReleaseBuild: true, Executable: target, StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Available || res.Updated || res.Latest != "1.2.4" {
		t.Fatalf("result = %#v", res)
	}
}

func TestNetworkFailureFallsBackToNextExplicitSource(t *testing.T) {
	fx := fixture(t, "1.2.4")
	bad := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	good := releaseServer(t, fx)
	res, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{bad.URL, good.URL}, HTTP: good.Client(), Keys: fx.keys,
		Check: true, ReleaseBuild: true, StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != good.URL || !res.Available {
		t.Fatalf("result = %#v", res)
	}
}

func TestDevelopmentBuildCannotSelfUpdate(t *testing.T) {
	_, err := Run(context.Background(), Options{Current: "1.2.3", Sources: []string{"https://example.invalid"}, Check: true})
	if err == nil || !strings.Contains(err.Error(), "not a signed release") {
		t.Fatalf("error = %v", err)
	}
}

func TestSourceMustUseHTTPSWithoutCredentials(t *testing.T) {
	for _, raw := range []string{"http://example.test", "https://user:pass@example.test", "https://example.test/?x=1"} {
		if _, err := sourceBase(raw); err == nil {
			t.Fatalf("source %q accepted", raw)
		}
	}
}

func TestHTTPResponseTooLargeIsIntegrityFailure(t *testing.T) {
	fx := fixture(t, "1.2.4")
	body := bytes.Repeat([]byte("x"), release.MaxManifestSize+1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	_, err := Run(context.Background(), Options{
		Current: "1.2.3", Sources: []string{srv.URL}, HTTP: srv.Client(), Keys: fx.keys,
		Check: true, ReleaseBuild: true, StateDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("error = %v", err)
	}
}
