// Command jms-release-manifest builds and signs the release metadata that the
// updater and installers verify. It is release tooling and is not part of the
// jms binary.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GCS-ZHN/jms-cli/internal/release"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "jms-release-manifest:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("jms-release-manifest", flag.ContinueOnError)
	version := fs.String("version", "", "release version without the leading v")
	commit := fs.String("commit", "", "full release commit")
	dist := fs.String("dist", "dist", "GoReleaser artifact directory")
	out := fs.String("out", "", "output directory for metadata and signatures")
	keys := &multiFlag{}
	fs.Var(keys, "key-file", "PKCS#8 PEM P-384 signing key; repeat during rotation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" || *commit == "" || *out == "" || len(*keys) == 0 {
		return fmt.Errorf("--version, --commit, --out and at least one --key-file are required")
	}
	m, err := release.ManifestFromArtifacts(*dist, *version, *commit)
	if err != nil {
		return err
	}
	manifest, err := m.Render()
	if err != nil {
		return err
	}
	trusted, err := release.ProductionKeys()
	if err != nil {
		return err
	}
	signatures := make(map[string][]byte)
	for _, path := range *keys {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read signing key: %w", err)
		}
		key, err := release.ParsePrivateKey(data)
		if err != nil {
			return err
		}
		id, err := release.KeyIDForPrivate(key)
		if err != nil {
			return err
		}
		allowed := false
		for _, k := range trusted {
			if k.ID == id {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("signing key %s is not present in internal/release/trusted.pem", id)
		}
		sig, err := release.Sign(manifest, key)
		if err != nil {
			return err
		}
		if err := writeOutput(*out, release.SignatureName(id), sig); err != nil {
			return err
		}
		signatures[id] = sig
	}
	if err := release.VerifyAny(manifest, signatures, trusted); err != nil {
		return err
	}
	return writeOutput(*out, release.ManifestName, manifest)
}

func writeOutput(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".release-*")
	if err != nil {
		return err
	}
	nameTmp := tmp.Name()
	defer os.Remove(nameTmp)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(nameTmp, filepath.Join(dir, name))
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}
