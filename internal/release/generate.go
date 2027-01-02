package release

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ManifestFromArtifacts describes the five published stable release archives
// found in distDir. Every expected archive must be present and contain the
// executable its platform requires.
func ManifestFromArtifacts(distDir, version, commit string) (*Manifest, error) {
	m := &Manifest{Channel: "stable", Tag: "v" + version, Version: version, Commit: commit}
	if err := m.validateShape(); err != nil {
		return nil, err
	}
	platforms := [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "amd64"}, {"darwin", "arm64"}, {"windows", "amd64"}}
	for _, platform := range platforms {
		goos, goarch := platform[0], platform[1]
		a := Asset{OS: goos, Arch: goarch}
		if goos == "windows" {
			a.ArchiveName = fmt.Sprintf("%s_%s_%s_%s.zip", Product, version, goos, goarch)
			a.BinaryName = "jms.exe"
		} else {
			a.ArchiveName = fmt.Sprintf("%s_%s_%s_%s.tar.gz", Product, version, goos, goarch)
			a.BinaryName = "jms"
		}
		archivePath := filepath.Join(distDir, a.ArchiveName)
		info, err := os.Stat(archivePath)
		if err != nil {
			return nil, fmt.Errorf("release: expected archive %s: %w", a.ArchiveName, err)
		}
		a.ArchiveSize = info.Size()
		a.ArchiveHash, err = hashFile(archivePath)
		if err != nil {
			return nil, err
		}
		binary, err := ReadBinary(archivePath, a.BinaryName)
		if err != nil {
			return nil, err
		}
		a.BinarySize = int64(len(binary))
		a.BinaryHash = SHA256Hex(binary)
		if err := validateAsset(version, a); err != nil {
			return nil, err
		}
		m.Assets = append(m.Assets, a)
	}
	return m, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// KeyIDForPrivate derives the identifier of the public key corresponding to a
// release signing key.
func KeyIDForPrivate(key *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", err
	}
	return KeyID(der), nil
}
