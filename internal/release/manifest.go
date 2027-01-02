// Package release defines the signed, format-stable release metadata shared by
// the jms updater and the platform installers.
package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// ManifestName is the release asset that carries the signed description.
	ManifestName = "release.manifest"
	// ManifestFormat is the current line format version.
	ManifestFormat = 1
	// Product is the only release product accepted by this format.
	Product = "jms-cli"

	// MaxManifestSize bounds untrusted metadata before it is parsed.
	MaxManifestSize = 64 << 10
	// MaxArtifactSize bounds archives and extracted executables.
	MaxArtifactSize = 1 << 30
)

// Manifest is the authenticated description of one release. It intentionally
// contains no free-form prose: every field has a fixed grammar that the POSIX
// shell and PowerShell installers can also parse.
type Manifest struct {
	Channel string
	Tag     string
	Version string
	Commit  string
	Assets  []Asset
}

// Asset describes one platform archive and its expected executable.
type Asset struct {
	OS          string
	Arch        string
	ArchiveName string
	ArchiveSize int64
	ArchiveHash string
	BinaryName  string
	BinarySize  int64
	BinaryHash  string
}

// Selection is an archive paired with the executable it must contain.
type Selection struct {
	Asset
	Version string
}

var (
	versionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	commitRE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	tokenRE   = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
	hashRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// FormatVersion reports whether s is a strictly formatted stable version.
func FormatVersion(s string) bool { return versionRE.MatchString(s) }

// Render encodes m in its canonical byte representation. Fields are sorted so
// that re-encoding a parsed manifest is deterministic.
func (m *Manifest) Render() ([]byte, error) {
	if err := m.validateShape(); err != nil {
		return nil, err
	}
	assets := append([]Asset(nil), m.Assets...)
	if len(assets) == 0 {
		return nil, fmt.Errorf("release: manifest has no assets")
	}
	sort.Slice(assets, func(i, j int) bool {
		if assets[i].OS != assets[j].OS {
			return assets[i].OS < assets[j].OS
		}
		return assets[i].Arch < assets[j].Arch
	})
	var b bytes.Buffer
	fmt.Fprintf(&b, "format %d\n", ManifestFormat)
	fmt.Fprintf(&b, "product %s\n", Product)
	fmt.Fprintf(&b, "channel %s\n", m.Channel)
	fmt.Fprintf(&b, "tag %s\n", m.Tag)
	fmt.Fprintf(&b, "version %s\n", m.Version)
	fmt.Fprintf(&b, "commit %s\n", m.Commit)
	seen := make(map[string]bool)
	for _, a := range assets {
		key := a.OS + "/" + a.Arch
		if seen[key] {
			return nil, fmt.Errorf("release: duplicate asset for %s", key)
		}
		seen[key] = true
		if err := validateAsset(m.Version, a); err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "asset %s %s %s %d %s %s %d %s\n",
			a.OS, a.Arch, a.ArchiveName, a.ArchiveSize, a.ArchiveHash,
			a.BinaryName, a.BinarySize, a.BinaryHash)
	}
	return b.Bytes(), nil
}

func (m *Manifest) validateShape() error {
	if m.Channel != "stable" {
		return fmt.Errorf("release: unsupported channel %q", m.Channel)
	}
	if !versionRE.MatchString(m.Version) {
		return fmt.Errorf("release: invalid version %q", m.Version)
	}
	if m.Tag != "v"+m.Version {
		return fmt.Errorf("release: tag %q does not match version %q", m.Tag, m.Version)
	}
	if !commitRE.MatchString(m.Commit) {
		return fmt.Errorf("release: invalid commit %q", m.Commit)
	}
	return nil
}

func validateAsset(version string, a Asset) error {
	switch a.OS {
	case "linux", "darwin", "windows":
	default:
		return fmt.Errorf("release: unsupported operating system %q", a.OS)
	}
	switch a.Arch {
	case "amd64", "arm64":
	default:
		return fmt.Errorf("release: unsupported architecture %q", a.Arch)
	}
	if a.OS == "windows" && a.Arch == "arm64" {
		return fmt.Errorf("release: unsupported platform windows/arm64")
	}
	ext := ".tar.gz"
	binary := "jms"
	if a.OS == "windows" {
		ext = ".zip"
		binary = "jms.exe"
	}
	if a.BinaryName != binary {
		return fmt.Errorf("release: executable for %s/%s must be %s", a.OS, a.Arch, binary)
	}
	wantArchive := fmt.Sprintf("%s_%s_%s_%s%s", Product, version, a.OS, a.Arch, ext)
	if a.ArchiveName != wantArchive {
		return fmt.Errorf("release: archive for %s/%s must be %s", a.OS, a.Arch, wantArchive)
	}
	if a.ArchiveSize <= 0 || a.ArchiveSize > MaxArtifactSize {
		return fmt.Errorf("release: invalid archive size for %s/%s", a.OS, a.Arch)
	}
	if a.BinarySize <= 0 || a.BinarySize > MaxArtifactSize {
		return fmt.Errorf("release: invalid executable size for %s/%s", a.OS, a.Arch)
	}
	if !hashRE.MatchString(a.ArchiveHash) || !hashRE.MatchString(a.BinaryHash) {
		return fmt.Errorf("release: invalid digest for %s/%s", a.OS, a.Arch)
	}
	return nil
}

// Parse strictly parses an already signature-verified manifest.
func Parse(data []byte) (*Manifest, error) {
	if len(data) == 0 || len(data) > MaxManifestSize {
		return nil, fmt.Errorf("release: invalid manifest size")
	}
	if bytes.IndexByte(data, 0) >= 0 || bytes.Contains(data, []byte("\r")) || !bytes.HasSuffix(data, []byte("\n")) {
		return nil, fmt.Errorf("release: manifest must be LF-terminated ASCII")
	}
	for _, c := range data {
		if c < 0x20 && c != '\n' || c > 0x7e {
			return nil, fmt.Errorf("release: manifest contains a non-printable byte")
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) < 7 {
		return nil, fmt.Errorf("release: manifest is truncated")
	}
	m := &Manifest{}
	if lines[0] != fmt.Sprintf("format %d", ManifestFormat) {
		return nil, fmt.Errorf("release: unsupported manifest format")
	}
	if lines[1] != "product "+Product || lines[2] != "channel stable" {
		return nil, fmt.Errorf("release: manifest product or channel is invalid")
	}
	m.Channel = strings.TrimPrefix(lines[2], "channel ")
	for i, prefix := range []struct {
		prefix string
		dst    *string
	}{
		{"tag ", &m.Tag},
		{"version ", &m.Version},
		{"commit ", &m.Commit},
	} {
		line := lines[3+i]
		if !strings.HasPrefix(line, prefix.prefix) {
			return nil, fmt.Errorf("release: malformed manifest header")
		}
		*prefix.dst = strings.TrimPrefix(line, prefix.prefix)
	}
	if err := m.validateShape(); err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, line := range lines[6:] {
		fields := strings.Split(line, " ")
		if len(fields) != 9 || fields[0] != "asset" {
			return nil, fmt.Errorf("release: malformed asset line")
		}
		for _, field := range fields {
			if field == "" || !tokenRE.MatchString(field) {
				return nil, fmt.Errorf("release: invalid asset field")
			}
		}
		archiveSize, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("release: invalid archive size")
		}
		binarySize, err := strconv.ParseInt(fields[7], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("release: invalid executable size")
		}
		a := Asset{
			OS: fields[1], Arch: fields[2], ArchiveName: fields[3],
			ArchiveSize: archiveSize, ArchiveHash: fields[5],
			BinaryName: fields[6], BinarySize: binarySize, BinaryHash: fields[8],
		}
		if err := validateAsset(m.Version, a); err != nil {
			return nil, err
		}
		key := a.OS + "/" + a.Arch
		if seen[key] {
			return nil, fmt.Errorf("release: duplicate asset for %s", key)
		}
		seen[key] = true
		m.Assets = append(m.Assets, a)
	}
	return m, nil
}

// Text renders an asset selector for diagnostics.
func (a Asset) Text() string { return a.OS + "/" + a.Arch }

// Selection returns the asset for goos/goarch.
func (m *Manifest) Selection(goos, goarch string) (Selection, error) {
	for _, a := range m.Assets {
		if a.OS == goos && a.Arch == goarch {
			return Selection{Asset: a, Version: m.Version}, nil
		}
	}
	return Selection{}, fmt.Errorf("release: no artifact for %s/%s", goos, goarch)
}

// SHA256Hex returns the lowercase digest of b.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
