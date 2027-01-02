package release

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"os"
)

// ReadBinary extracts exactly one regular executable member named binaryName
// from a release archive. It never creates files, follows links, or accepts an
// archive member at a nested or ambiguous path.
func ReadBinary(archivePath, binaryName string) ([]byte, error) {
	if binaryName != "jms" && binaryName != "jms.exe" {
		return nil, fmt.Errorf("release: unexpected executable name %q", binaryName)
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() <= 0 || info.Size() > MaxArtifactSize {
		return nil, fmt.Errorf("release: invalid archive size")
	}
	switch {
	case len(archivePath) >= 7 && archivePath[len(archivePath)-7:] == ".tar.gz":
		return readTarGzip(f, binaryName)
	case len(archivePath) >= 4 && archivePath[len(archivePath)-4:] == ".zip":
		return readZip(f, info.Size(), binaryName)
	default:
		return nil, fmt.Errorf("release: unsupported archive format")
	}
}

func readTarGzip(r io.Reader, name string) ([]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("release: open gzip: %w", err)
	}
	defer gz.Close()
	// The compressed stream may expand far beyond the archive size. Limit the
	// decompressed stream as well as each executable read.
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	var found []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("release: read tar: %w", err)
		}
		if h.Name != name {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > MaxArtifactSize {
			return nil, fmt.Errorf("release: %s is not a regular executable", name)
		}
		if found != nil {
			return nil, fmt.Errorf("release: duplicate %s in archive", name)
		}
		b, err := io.ReadAll(io.LimitReader(tr, MaxArtifactSize+1))
		if err != nil {
			return nil, fmt.Errorf("release: read %s: %w", name, err)
		}
		if int64(len(b)) != h.Size || len(b) > MaxArtifactSize {
			return nil, fmt.Errorf("release: truncated or oversized %s", name)
		}
		found = b
	}
	if found == nil {
		return nil, fmt.Errorf("release: %s not found in archive", name)
	}
	return found, nil
}

func readZip(r io.ReaderAt, size int64, name string) ([]byte, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("release: open zip: %w", err)
	}
	var found []byte
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		if f.FileInfo().IsDir() || f.Mode()&os.ModeType != 0 {
			return nil, fmt.Errorf("release: %s is not a regular executable", name)
		}
		if found != nil {
			return nil, fmt.Errorf("release: duplicate %s in archive", name)
		}
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > MaxArtifactSize {
			return nil, fmt.Errorf("release: invalid size for %s", name)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("release: open %s: %w", name, err)
		}
		b, readErr := io.ReadAll(io.LimitReader(rc, MaxArtifactSize+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("release: read %s: %w", name, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("release: close %s: %w", name, closeErr)
		}
		if uint64(len(b)) != f.UncompressedSize64 || len(b) > MaxArtifactSize {
			return nil, fmt.Errorf("release: truncated or oversized %s", name)
		}
		found = b
	}
	if found == nil {
		return nil, fmt.Errorf("release: %s not found in archive", name)
	}
	return found, nil
}
