package transfer

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRemoteSpec(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		asset   string
		server  string
		path    string
		wantErr string
	}{
		{name: "simple", spec: "host:/tmp/a", asset: "host", path: "/tmp/a"},
		{name: "server", spec: "host@prod:/data/x", asset: "host", server: "prod", path: "/data/x"},
		{name: "path at and colon", spec: "host:/var/@weird/a:b", asset: "host", path: "/var/@weird/a:b"},
		{name: "trailing at is default server", spec: "host@:/p", asset: "host", server: "", path: "/p"},
		{name: "last at separates server", spec: "a@b@c:/p", asset: "a@b", server: "c", path: "/p"},
		{name: "leading at is asset text", spec: "@host:/p", asset: "@host", path: "/p"},
		{name: "first colon wins", spec: "host:a:b", asset: "host", path: "a:b"},
		{name: "relative path", spec: "host:dir/file", asset: "host", path: "dir/file"},
		{name: "no colon", spec: "host/tmp", wantErr: "expected <asset>[@<server>]:<path>"},
		{name: "empty asset", spec: ":/p", wantErr: "asset name is empty"},
		{name: "empty path", spec: "host:", wantErr: "remote path is empty"},
		{name: "empty spec", spec: "", wantErr: "expected <asset>[@<server>]:<path>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			asset, server, path, err := ParseRemoteSpec(tc.spec)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ParseRemoteSpec(%q) = (%q,%q,%q), want error", tc.spec, asset, server, path)
				}
				if !errors.Is(err, ErrInvalidSpec) {
					t.Errorf("error %v does not wrap ErrInvalidSpec", err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q does not contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRemoteSpec(%q) unexpected error: %v", tc.spec, err)
			}
			if asset != tc.asset || server != tc.server || path != tc.path {
				t.Errorf("ParseRemoteSpec(%q) = (%q,%q,%q), want (%q,%q,%q)",
					tc.spec, asset, server, path, tc.asset, tc.server, tc.path)
			}
		})
	}
}

func TestParseTransferSpecUpload(t *testing.T) {
	parsed, err := ParseTransferSpec("./report.pdf", "my-host:/tmp/report.pdf")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Relay != nil || parsed.Direct == nil {
		t.Fatalf("want direct spec, got %+v", parsed)
	}
	spec := parsed.Direct
	if !spec.IsUpload || spec.Asset != "my-host" || spec.Server != "" ||
		spec.RemotePath != "/tmp/report.pdf" || spec.LocalPath != "./report.pdf" {
		t.Errorf("unexpected spec: %+v", spec)
	}
}

func TestParseTransferSpecDownloadWithServer(t *testing.T) {
	parsed, err := ParseTransferSpec("my-host@prod:/data/out.csv", "./out.csv")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Direct == nil || parsed.Relay != nil {
		t.Fatalf("want direct spec, got %+v", parsed)
	}
	spec := parsed.Direct
	if spec.IsUpload || spec.Asset != "my-host" || spec.Server != "prod" ||
		spec.LocalPath != "./out.csv" || spec.RemotePath != "/data/out.csv" {
		t.Errorf("unexpected spec: %+v", spec)
	}
}

func TestParseTransferSpecRelay(t *testing.T) {
	parsed, err := ParseTransferSpec("h1@s1:/a.bin", "h2@s2:/b.bin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.Direct != nil || parsed.Relay == nil || !parsed.IsRelay() {
		t.Fatalf("want relay spec, got %+v", parsed)
	}
	relay := parsed.Relay
	if relay.SrcAsset != "h1" || relay.SrcServer != "s1" || relay.SrcPath != "/a.bin" ||
		relay.DstAsset != "h2" || relay.DstServer != "s2" || relay.DstPath != "/b.bin" {
		t.Errorf("unexpected relay spec: %+v", relay)
	}
}

func TestParseTransferSpecNeitherRemote(t *testing.T) {
	_, err := ParseTransferSpec("./a.txt", "./b.txt")
	if err == nil {
		t.Fatal("want error for two local paths")
	}
	if !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("error %v does not wrap ErrInvalidSpec", err)
	}
	if !strings.Contains(err.Error(), "Neither argument") {
		t.Errorf("error %q does not contain Python's message", err)
	}
}

func TestParseTransferSpecLocalPathWithColonIsRemote(t *testing.T) {
	// On macOS and Linux, direction detection is "contains a colon", like
	// Python. Windows drive/UNC detection is covered below.
	parsed, err := ParseTransferSpec("./local.txt", "host:/p")
	if err != nil || parsed.Direct == nil {
		t.Fatalf("unexpected parse: %+v, %v", parsed, err)
	}
	// A non-drive local side containing ':' is treated as remote by both
	// Python and Go on POSIX hosts.
	if _, err := ParseTransferSpec("./a:b", "host:/p"); err != nil {
		t.Fatalf("two remote-looking specs should parse as relay: %v", err)
	}
}

func TestParseTransferSpecWindowsDriveAndUNC(t *testing.T) {
	cases := []struct {
		name       string
		src        string
		dst        string
		wantLocal  string
		wantRemote string
		upload     bool
	}{
		{
			name: "absolute drive upload", src: `C:\Users\alice\report.pdf`, dst: "host:/reports/report.pdf",
			wantLocal: `C:\Users\alice\report.pdf`, wantRemote: "/reports/report.pdf", upload: true,
		},
		{
			name: "forward slash drive download", src: "host:/data/out.csv", dst: "C:/Users/alice/out.csv",
			wantLocal: "C:/Users/alice/out.csv", wantRemote: "/data/out.csv", upload: false,
		},
		{
			name: "drive relative upload", src: `D:work\report.pdf`, dst: "host:/reports/report.pdf",
			wantLocal: `D:work\report.pdf`, wantRemote: "/reports/report.pdf", upload: true,
		},
		{
			name: "unc upload", src: `\\server\share\report.pdf`, dst: "host:/reports/report.pdf",
			wantLocal: `\\server\share\report.pdf`, wantRemote: "/reports/report.pdf", upload: true,
		},
		{
			name: "forward slash unc download", src: "host:/reports/report.pdf", dst: "//server/share/report.pdf",
			wantLocal: "//server/share/report.pdf", wantRemote: "/reports/report.pdf", upload: false,
		},
		{
			name: "one letter asset collision is local", src: "C:/data/report.pdf", dst: "host:/reports/report.pdf",
			wantLocal: "C:/data/report.pdf", wantRemote: "/reports/report.pdf", upload: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := parseTransferSpecFor("windows", tc.src, tc.dst)
			if err != nil {
				t.Fatalf("parseTransferSpecFor(windows, %q, %q): %v", tc.src, tc.dst, err)
			}
			if parsed.Relay != nil || parsed.Direct == nil {
				t.Fatalf("want direct spec, got %+v", parsed)
			}
			spec := parsed.Direct
			if spec.IsUpload != tc.upload || spec.LocalPath != tc.wantLocal {
				t.Errorf("spec = %+v, want IsUpload=%v LocalPath=%q", spec, tc.upload, tc.wantLocal)
			}
			if spec.Asset != "host" || spec.Server != "" || spec.RemotePath != tc.wantRemote {
				t.Errorf("remote side = %q@%q:%q, want host@:%q",
					spec.Asset, spec.Server, spec.RemotePath, tc.wantRemote)
			}
		})
	}
}

func TestParseTransferSpecWindowsRemoteDisambiguation(t *testing.T) {
	cases := []struct {
		name       string
		src        string
		dst        string
		asset      string
		server     string
		remotePath string
		localPath  string
		upload     bool
	}{
		{
			name: "one letter asset with explicit server", src: "C@server:/data/file", dst: `C:\local\file`,
			asset: "C", server: "server", remotePath: "/data/file", localPath: `C:\local\file`, upload: false,
		},
		{
			name: "one letter asset with empty server alias", src: `C:\local\file`, dst: "C@:/data/file",
			asset: "C", server: "", remotePath: "/data/file", localPath: `C:\local\file`, upload: true,
		},
		{
			name: "colon inside remote path is preserved", src: "host:/a:b", dst: `C:\local\file`,
			asset: "host", server: "", remotePath: "/a:b", localPath: `C:\local\file`, upload: false,
		},
		{
			name: "drive-like text after a multi-letter asset stays remote", src: "host:C:/posix/relative", dst: `C:\local\file`,
			asset: "host", server: "", remotePath: "C:/posix/relative", localPath: `C:\local\file`, upload: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := parseTransferSpecFor("windows", tc.src, tc.dst)
			if err != nil {
				t.Fatalf("parseTransferSpecFor(windows, %q, %q): %v", tc.src, tc.dst, err)
			}
			if parsed.Relay != nil || parsed.Direct == nil {
				t.Fatalf("want direct spec, got %+v", parsed)
			}
			spec := parsed.Direct
			if spec.Asset != tc.asset || spec.Server != tc.server ||
				spec.RemotePath != tc.remotePath || spec.LocalPath != tc.localPath ||
				spec.IsUpload != tc.upload {
				t.Errorf("spec = %+v, want %+v", spec, tc)
			}
		})
	}
}

func TestParseTransferSpecWindowsBothLocalAndRelay(t *testing.T) {
	for _, pair := range [][2]string{
		{`C:\a`, `D:\b`},
		{"C:/a", "C:/b"},
		{`\\server\share\a`, `C:\b`},
		{`C:\a`, "//server/share/b"},
		{"C:", "C:relative"},
	} {
		if _, err := parseTransferSpecFor("windows", pair[0], pair[1]); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("parseTransferSpecFor(windows, %q, %q) error = %v, want ErrInvalidSpec",
				pair[0], pair[1], err)
		}
	}
	parsed, err := parseTransferSpecFor("windows", "h1@s1:/a.bin", "h2@s2:/b.bin")
	if err != nil || parsed.Relay == nil {
		t.Fatalf("windows relay = %+v, %v; want relay", parsed, err)
	}
	if parsed.Relay.SrcAsset != "h1" || parsed.Relay.DstAsset != "h2" ||
		parsed.Relay.SrcPath != "/a.bin" || parsed.Relay.DstPath != "/b.bin" {
		t.Fatalf("unexpected windows relay: %+v", parsed.Relay)
	}
}

func TestParseTransferSpecExplicitPOSIX(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		// Drive-looking text remains a remote spec on POSIX hosts.
		parsed, err := parseTransferSpecFor(goos, "C:/data", "./local")
		if err != nil {
			t.Fatalf("%s: %v", goos, err)
		}
		if parsed.Direct == nil || parsed.Direct.IsUpload ||
			parsed.Direct.Asset != "C" || parsed.Direct.RemotePath != "/data" ||
			parsed.Direct.LocalPath != "./local" {
			t.Fatalf("%s: spec = %+v", goos, parsed.Direct)
		}
		// A UNC-looking path has no colon and stays local on POSIX too.
		parsed, err = parseTransferSpecFor(goos, `\\server\share\file`, "host:/dest")
		if err != nil {
			t.Fatalf("%s: unc: %v", goos, err)
		}
		if parsed.Direct == nil || !parsed.Direct.IsUpload ||
			parsed.Direct.LocalPath != `\\server\share\file` {
			t.Fatalf("%s: unc spec = %+v", goos, parsed.Direct)
		}
	}
	// Windows treats the same drive-qualified text as local, so this pair has
	// no remote side at all.
	if _, err := parseTransferSpecFor("windows", "C:/data", "./local"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("windows drive path with local side error = %v, want ErrInvalidSpec", err)
	}
}

func TestPlanFailuresWrapSentinel(t *testing.T) {
	if _, err := ParseTransferSpec("host:", "./x"); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("empty remote path error not ErrInvalidSpec: %v", err)
	}
	if _, err := ParseTransferSpec(":/p", "./x"); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("empty asset error not ErrInvalidSpec: %v", err)
	}
}
