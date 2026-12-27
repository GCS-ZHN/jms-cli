package jms_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli"
)

func TestParseChunkPolicies(t *testing.T) {
	policyCases := []struct {
		in   string
		want jms.ChunkPolicy
	}{
		{in: "", want: jms.ChunkPolicyFull},
		{in: "full", want: jms.ChunkPolicyFull},
		{in: "FULL", want: jms.ChunkPolicyFull},
		{in: "files_only", want: jms.ChunkPolicyFilesOnly},
		{in: "Files_Only", want: jms.ChunkPolicyFilesOnly},
	}
	for _, tc := range policyCases {
		got, err := jms.ParseChunkPolicy(tc.in)
		if err != nil {
			t.Errorf("ParseChunkPolicy(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseChunkPolicy(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := jms.ParseChunkPolicy("bogus"); !errors.Is(err, jms.ErrInvalidOption) {
		t.Errorf("ParseChunkPolicy(bogus) error = %v, want ErrInvalidOption", err)
	}

	splitCases := []struct {
		in   string
		want jms.ChunkSplitPolicy
	}{
		{in: "", want: jms.ChunkSplitSeek},
		{in: "seek", want: jms.ChunkSplitSeek},
		{in: "SEEK", want: jms.ChunkSplitSeek},
		{in: "split-files", want: jms.ChunkSplitFiles},
		{in: "SPLIT-FILES", want: jms.ChunkSplitFiles},
	}
	for _, tc := range splitCases {
		got, err := jms.ParseSplitPolicy(tc.in)
		if err != nil {
			t.Errorf("ParseSplitPolicy(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSplitPolicy(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := jms.ParseSplitPolicy("bogus"); !errors.Is(err, jms.ErrInvalidOption) {
		t.Errorf("ParseSplitPolicy(bogus) error = %v, want ErrInvalidOption", err)
	}
}

func TestParseTransferSpec(t *testing.T) {
	t.Run("upload", func(t *testing.T) {
		parsed, err := jms.ParseTransferSpec("local.txt", "web-01@prod:/tmp/remote.txt")
		if err != nil {
			t.Fatalf("ParseTransferSpec: %v", err)
		}
		if parsed.IsRelay() || parsed.Relay != nil {
			t.Errorf("upload parsed as relay: %+v", parsed)
		}
		if parsed.Direct == nil {
			t.Fatal("upload parsed with nil Direct")
		}
		want := jms.TransferSpec{
			Asset:      "web-01",
			Server:     "prod",
			RemotePath: "/tmp/remote.txt",
			LocalPath:  "local.txt",
			IsUpload:   true,
		}
		if *parsed.Direct != want {
			t.Errorf("Direct = %+v, want %+v", *parsed.Direct, want)
		}
	})

	t.Run("download", func(t *testing.T) {
		parsed, err := jms.ParseTransferSpec("web-01:/tmp/remote.txt", "out.txt")
		if err != nil {
			t.Fatalf("ParseTransferSpec: %v", err)
		}
		if parsed.IsRelay() || parsed.Relay != nil {
			t.Errorf("download parsed as relay: %+v", parsed)
		}
		if parsed.Direct == nil {
			t.Fatal("download parsed with nil Direct")
		}
		want := jms.TransferSpec{
			Asset:      "web-01",
			Server:     "",
			RemotePath: "/tmp/remote.txt",
			LocalPath:  "out.txt",
			IsUpload:   false,
		}
		if *parsed.Direct != want {
			t.Errorf("Direct = %+v, want %+v", *parsed.Direct, want)
		}
	})

	t.Run("relay", func(t *testing.T) {
		parsed, err := jms.ParseTransferSpec("a@prod:/src/file", "b@prod2:/dst/file")
		if err != nil {
			t.Fatalf("ParseTransferSpec: %v", err)
		}
		if parsed.Direct != nil {
			t.Errorf("relay parsed with Direct = %+v", parsed.Direct)
		}
		if !parsed.IsRelay() || parsed.Relay == nil {
			t.Fatal("relay parsed without Relay")
		}
		want := jms.RelaySpec{
			SrcAsset:  "a",
			SrcServer: "prod",
			SrcPath:   "/src/file",
			DstAsset:  "b",
			DstServer: "prod2",
			DstPath:   "/dst/file",
		}
		if *parsed.Relay != want {
			t.Errorf("Relay = %+v, want %+v", *parsed.Relay, want)
		}
	})

	t.Run("colons in remote path are preserved", func(t *testing.T) {
		parsed, err := jms.ParseTransferSpec("web-01:/var/log/a:b.log", "local.log")
		if err != nil {
			t.Fatalf("ParseTransferSpec: %v", err)
		}
		if parsed.Direct == nil {
			t.Fatal("download parsed with nil Direct")
		}
		if parsed.Direct.Asset != "web-01" || parsed.Direct.Server != "" || parsed.Direct.RemotePath != "/var/log/a:b.log" {
			t.Errorf("Direct = %+v", *parsed.Direct)
		}
		if parsed.Direct.IsUpload {
			t.Error("IsUpload = true for a download spec")
		}
	})

	t.Run("invalid specs", func(t *testing.T) {
		for _, tc := range []struct{ name, src, dst string }{
			{name: "both local", src: "local-a", dst: "local-b"},
			{name: "empty both", src: "", dst: ""},
			{name: "remote without path", src: "web-01:", dst: "local"},
			{name: "remote without path after server", src: "web-01@prod:", dst: "local"},
		} {
			parsed, err := jms.ParseTransferSpec(tc.src, tc.dst)
			if err == nil {
				t.Errorf("%s: ParseTransferSpec(%q, %q) succeeded: %+v", tc.name, tc.src, tc.dst, parsed)
				continue
			}
			if !errors.Is(err, jms.ErrInvalidSpec) {
				t.Errorf("%s: error = %v, want ErrInvalidSpec", tc.name, err)
			}
			if parsed.Direct != nil || parsed.Relay != nil {
				t.Errorf("%s: failed parse returned partial spec: %+v", tc.name, parsed)
			}
		}
	})
}

func TestRunDirectErrors(t *testing.T) {
	ctx := context.Background()
	session := &fakeSession{baseURL: "https://jump.example.com"}

	t.Run("nil session is rejected", func(t *testing.T) {
		_, err := jms.RunDirect(ctx, nil, jms.Asset{}, jms.TransferSpec{
			RemotePath: "/tmp/x", LocalPath: "local.txt", IsUpload: true,
		}, jms.TransferOptions{})
		if err == nil {
			t.Fatal("RunDirect with nil session succeeded")
		}
		if !strings.Contains(err.Error(), "session must not be nil") {
			t.Errorf("error = %q, want nil-session explanation", err.Error())
		}
	})

	t.Run("empty remote path matches ErrInvalidSpec", func(t *testing.T) {
		_, err := jms.RunDirect(ctx, session, jms.Asset{}, jms.TransferSpec{
			LocalPath: "local.txt", IsUpload: true,
		}, jms.TransferOptions{})
		if !errors.Is(err, jms.ErrInvalidSpec) {
			t.Errorf("error = %v, want ErrInvalidSpec", err)
		}
	})

	t.Run("nil context is treated as background", func(t *testing.T) {
		var nilCtx context.Context
		// The engine rejects the empty remote path before any I/O; reaching
		// that error instead of panicking proves the facade normalized nil ctx.
		_, err := jms.RunDirect(nilCtx, session, jms.Asset{}, jms.TransferSpec{
			LocalPath: "local.txt", IsUpload: true,
		}, jms.TransferOptions{})
		if !errors.Is(err, jms.ErrInvalidSpec) {
			t.Errorf("error = %v, want ErrInvalidSpec", err)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := jms.RunDirect(canceled, session, jms.Asset{}, jms.TransferSpec{
			RemotePath: "/tmp/x", LocalPath: "local.txt", IsUpload: true,
		}, jms.TransferOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid options match ErrInvalidOption", func(t *testing.T) {
		spec := jms.TransferSpec{RemotePath: "/tmp/x", LocalPath: "local.txt", IsUpload: true}
		cases := []struct {
			name string
			opts jms.TransferOptions
		}{
			{name: "negative workers", opts: jms.TransferOptions{Workers: -1}},
			{name: "unknown chunk policy", opts: jms.TransferOptions{Policy: jms.ChunkPolicy("bogus")}},
			{name: "unknown split policy", opts: jms.TransferOptions{SplitPolicy: jms.ChunkSplitPolicy("bogus")}},
			{name: "negative max retries", opts: jms.TransferOptions{MaxRetries: -1}},
		}
		for _, tc := range cases {
			_, err := jms.RunDirect(ctx, session, jms.Asset{}, spec, tc.opts)
			if !errors.Is(err, jms.ErrInvalidOption) {
				t.Errorf("%s: error = %v, want ErrInvalidOption", tc.name, err)
			}
		}
	})

	t.Run("directory without Recursive is rejected before connecting", func(t *testing.T) {
		dir := t.TempDir()
		_, err := jms.RunDirect(ctx, session, jms.Asset{}, jms.TransferSpec{
			RemotePath: "/remote/dir", LocalPath: dir, IsUpload: true,
		}, jms.TransferOptions{})
		if !errors.Is(err, jms.ErrInvalidOption) {
			t.Errorf("error = %v, want ErrInvalidOption", err)
		}
		if calls := session.tokenCallsSnapshot(); len(calls) != 0 {
			t.Errorf("directory rejection created a connection token: %+v", calls)
		}
	})

	t.Run("missing local file matches ErrNotFound and ErrLocalIO", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.txt")
		_, err := jms.RunDirect(ctx, session, jms.Asset{}, jms.TransferSpec{
			RemotePath: "/remote/x", LocalPath: missing, IsUpload: true,
		}, jms.TransferOptions{})
		if !errors.Is(err, jms.ErrNotFound) {
			t.Errorf("error = %v, want ErrNotFound", err)
		}
		if !errors.Is(err, jms.ErrLocalIO) {
			t.Errorf("error = %v, want ErrLocalIO", err)
		}
		var notFound *jms.NotFoundError
		if !errors.As(err, &notFound) {
			t.Fatalf("error %v is not *jms.NotFoundError", err)
		}
		if notFound.Remote || notFound.Path != missing {
			t.Errorf("NotFoundError = %+v, want local path %q", notFound, missing)
		}
		if calls := session.tokenCallsSnapshot(); len(calls) != 0 {
			t.Errorf("missing local source created a connection token: %+v", calls)
		}
	})

	t.Run("production connector token failure matches ErrSSH", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "upload.txt")
		if err := os.WriteFile(file, []byte("hello from the public API test"), 0o600); err != nil {
			t.Fatalf("write local source: %v", err)
		}
		connectorSession := &fakeSession{baseURL: "https://jump.example.com"}
		asset := jms.Asset{ID: "asset-1", Name: "web-01", Account: "@USER", Protocol: "ssh"}
		_, err := jms.RunDirect(ctx, connectorSession, asset, jms.TransferSpec{
			Asset: "web-01", RemotePath: "/tmp/remote.txt", LocalPath: file, IsUpload: true,
		}, jms.TransferOptions{})
		if err == nil {
			t.Fatal("RunDirect with a failing token returned no error")
		}
		if !errors.Is(err, jms.ErrSSH) {
			t.Errorf("error = %v, want ErrSSH", err)
		}
		calls := connectorSession.tokenCallsSnapshot()
		if len(calls) == 0 {
			t.Fatal("production connector never called session.CreateConnectionToken")
		}
		for _, call := range calls {
			if call.protocol != "ssh" || call.connectMethod != "web_sftp" {
				t.Errorf("token call = %+v, want protocol ssh and connect_method web_sftp", call)
			}
			if call.asset.ID != "asset-1" || call.asset.Account != "@USER" || call.asset.Name != "web-01" {
				t.Errorf("token call asset = %+v, want public asset fields forwarded", call.asset)
			}
		}
	})
}

func TestRunRelayErrors(t *testing.T) {
	ctx := context.Background()
	srcAsset := jms.Asset{ID: "src-asset", Name: "src-host", Account: "@USER", Protocol: "ssh"}
	dstAsset := jms.Asset{ID: "dst-asset", Name: "dst-host", Account: "@USER", Protocol: "ssh"}

	t.Run("nil sessions are rejected", func(t *testing.T) {
		srcSession := &fakeSession{baseURL: "https://src.example.com"}
		dstSession := &fakeSession{baseURL: "https://dst.example.com"}
		spec := jms.RelaySpec{SrcPath: "/src/a", DstPath: "/dst/b"}
		if _, err := jms.RunRelay(ctx, nil, srcAsset, dstSession, dstAsset, spec, jms.TransferOptions{}); err == nil {
			t.Error("RunRelay with nil source session succeeded")
		}
		if _, err := jms.RunRelay(ctx, srcSession, srcAsset, nil, dstAsset, spec, jms.TransferOptions{}); err == nil {
			t.Error("RunRelay with nil destination session succeeded")
		}
	})

	t.Run("empty paths match ErrInvalidSpec", func(t *testing.T) {
		srcSession := &fakeSession{baseURL: "https://src.example.com"}
		dstSession := &fakeSession{baseURL: "https://dst.example.com"}
		if _, err := jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{DstPath: "/dst/b"}, jms.TransferOptions{}); !errors.Is(err, jms.ErrInvalidSpec) {
			t.Errorf("empty SrcPath error = %v, want ErrInvalidSpec", err)
		}
		if _, err := jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{SrcPath: "/src/a"}, jms.TransferOptions{}); !errors.Is(err, jms.ErrInvalidSpec) {
			t.Errorf("empty DstPath error = %v, want ErrInvalidSpec", err)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		srcSession := &fakeSession{baseURL: "https://src.example.com"}
		dstSession := &fakeSession{baseURL: "https://dst.example.com"}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := jms.RunRelay(canceled, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{SrcPath: "/src/a", DstPath: "/dst/b"}, jms.TransferOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid options match ErrInvalidOption", func(t *testing.T) {
		srcSession := &fakeSession{baseURL: "https://src.example.com"}
		dstSession := &fakeSession{baseURL: "https://dst.example.com"}
		_, err := jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{SrcPath: "/src/a", DstPath: "/dst/b"}, jms.TransferOptions{Workers: -2})
		if !errors.Is(err, jms.ErrInvalidOption) {
			t.Errorf("error = %v, want ErrInvalidOption", err)
		}
		_, err = jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{SrcPath: "/src/a", DstPath: "/dst/b"}, jms.TransferOptions{MaxRetries: -1})
		if !errors.Is(err, jms.ErrInvalidOption) {
			t.Errorf("negative retries error = %v, want ErrInvalidOption", err)
		}
	})

	t.Run("production connector token failure matches ErrSSH", func(t *testing.T) {
		srcSession := &fakeSession{baseURL: "https://src.example.com"}
		dstSession := &fakeSession{baseURL: "https://dst.example.com"}
		_, err := jms.RunRelay(ctx, srcSession, srcAsset, dstSession, dstAsset, jms.RelaySpec{
			SrcAsset: "src-host", SrcPath: "/src/a", DstAsset: "dst-host", DstPath: "/dst/b",
		}, jms.TransferOptions{})
		if err == nil {
			t.Fatal("RunRelay with a failing source token returned no error")
		}
		if !errors.Is(err, jms.ErrSSH) {
			t.Errorf("error = %v, want ErrSSH", err)
		}
		srcCalls := srcSession.tokenCallsSnapshot()
		if len(srcCalls) == 0 {
			t.Fatal("production connector never called the source session for a token")
		}
		for _, call := range srcCalls {
			if call.protocol != "ssh" || call.connectMethod != "web_sftp" {
				t.Errorf("source token call = %+v, want ssh/web_sftp", call)
			}
			if call.asset.ID != "src-asset" || call.asset.Account != "@USER" {
				t.Errorf("source token call asset = %+v, want source asset forwarded", call.asset)
			}
		}
		if dstCalls := dstSession.tokenCallsSnapshot(); len(dstCalls) != 0 {
			t.Errorf("destination was dialed after the source dial failed: %+v", dstCalls)
		}
	})
}
