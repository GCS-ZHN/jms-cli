package release

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"sort"
)

//go:embed trusted.pem
var trustedFiles embed.FS

// Key is a pinned P-384 verification key. ID is derived from the canonical
// SubjectPublicKeyInfo bytes so all three installers can agree on it.
type Key struct {
	ID     string
	Public *ecdsa.PublicKey
	SPKI   []byte
}

// Keys is an ordered trust set.
type Keys []Key

// ProductionKeys returns the keys compiled into this jms build.
func ProductionKeys() (Keys, error) {
	data, err := trustedFiles.ReadFile("trusted.pem")
	if err != nil {
		return nil, err
	}
	return ParseKeysPEM(data)
}

// ParseKeysPEM parses P-384 SubjectPublicKeyInfo blocks.
func ParseKeysPEM(data []byte) (Keys, error) {
	var keys Keys
	seen := make(map[string]bool)
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		if block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("release: unexpected PEM block %q", block.Type)
		}
		pub, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("release: parse public key: %w", err)
		}
		ec, ok := pub.(*ecdsa.PublicKey)
		if !ok || ec.Curve != elliptic.P384() {
			return nil, fmt.Errorf("release: trust key must be ECDSA P-384")
		}
		id := KeyID(block.Bytes)
		if seen[id] {
			return nil, fmt.Errorf("release: duplicate trust key %s", id)
		}
		seen[id] = true
		keys = append(keys, Key{ID: id, Public: ec, SPKI: append([]byte(nil), block.Bytes...)})
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("release: no trusted P-384 keys configured")
	}
	return keys, nil
}

// KeyID returns the stable 32-hex-character identifier used in signature
// filenames. It is a domain-separated SHA-256 prefix of the SPKI bytes.
func KeyID(spki []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte("jms-release-key-v1\x00"))
	_, _ = h.Write(spki)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// SignatureName is the release asset name for one key's detached signature.
func SignatureName(keyID string) string {
	return ManifestName + "." + keyID + ".sig"
}

// Digest is the exact SHA-384 digest signed by release keys.
func Digest(manifest []byte) []byte {
	sum := sha512.Sum384(manifest)
	return sum[:]
}

// VerifyAny accepts a manifest when at least one signature from a pinned key
// verifies. Signatures from unknown keys are ignored; callers must not fetch
// or trust keys from the release itself.
func VerifyAny(manifest []byte, signatures map[string][]byte, trusted Keys) error {
	if len(trusted) == 0 {
		return fmt.Errorf("release: no trusted keys")
	}
	var ids []string
	for id := range signatures {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	digest := Digest(manifest)
	for _, k := range trusted {
		sig, ok := signatures[k.ID]
		if !ok || len(sig) == 0 || len(sig) > 256 {
			continue
		}
		if ecdsa.VerifyASN1(k.Public, digest, sig) {
			return nil
		}
	}
	return fmt.Errorf("release: no valid signature from a trusted P-384 key")
}
