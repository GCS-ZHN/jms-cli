package update

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"

	"github.com/GCS-ZHN/jms-cli/internal/release"
)

// Options controls one check or replacement operation.
type Options struct {
	Current string
	GOOS    string
	GOARCH  string
	Sources []string
	HTTP    *http.Client
	Keys    release.Keys
	Check   bool
	// ReleaseBuild is true only for binaries produced by the signed release
	// pipeline. Development and go-install builds are never self-replaced.
	ReleaseBuild bool
	Executable   string
	StateDir     string
	// CheckActiveOwners is called after a newer release is found and before
	// downloading it. The CLI uses it to refuse while local owners run.
	CheckActiveOwners func(context.Context) error
}

// Result describes what was found and, when requested, installed.
type Result struct {
	Current   string
	Latest    string
	Available bool
	Updated   bool
	Source    string
}

type client struct {
	http *http.Client
	keys release.Keys
}

func defaultSources(values []string) ([]string, error) {
	if len(values) == 0 {
		if fromEnv := os.Getenv("JMS_RELEASE_BASE"); fromEnv != "" {
			values = []string{fromEnv}
		}
	}
	return normalizeSources(values)
}

func stateDir(override string) (string, error) {
	if override != "" {
		if err := os.MkdirAll(override, 0o700); err != nil {
			return "", err
		}
		return override, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache directory: %w", err)
	}
	dir := base + string(os.PathSeparator) + "jms"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Run checks the configured release sources and, unless Check is set,
// downloads, verifies and atomically installs the newer stable release.
func Run(ctx context.Context, opts Options) (Result, error) {
	res := Result{Current: opts.Current}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if !opts.ReleaseBuild {
		return res, fmt.Errorf("this jms build is not a signed release; use its installer or go install to update it")
	}
	current, err := parseStableVersion(opts.Current)
	if err != nil {
		return res, fmt.Errorf("current version %q is not a stable release; this build cannot self-update", opts.Current)
	}
	sources, err := defaultSources(opts.Sources)
	if err != nil {
		return res, err
	}
	keys := opts.Keys
	if len(keys) == 0 {
		keys, err = release.ProductionKeys()
		if err != nil {
			return res, err
		}
	}
	c := &client{http: secureClient(opts.HTTP), keys: keys}
	userAgent := "jms/" + opts.Current + " updater"

	var transportErr error
	ownersChecked := false
	for _, base := range sources {
		m, err := c.manifest(ctx, base, userAgent)
		if err != nil {
			if errors.Is(err, errIntegrity) {
				return res, err
			}
			transportErr = err
			continue
		}
		if m.Channel != "stable" {
			return res, fmt.Errorf("%w: release channel is %q", errIntegrity, m.Channel)
		}
		target, err := parseStableVersion(m.Version)
		if err != nil {
			return res, fmt.Errorf("%w: release version %q is not stable", errIntegrity, m.Version)
		}
		res.Latest = m.Version
		res.Source = base
		if compareSemver(target, current) <= 0 {
			if res.Available {
				// A newer release was verified but its archive could not be
				// fetched. Do not let a later stale source turn that failure
				// into a successful no-op.
				continue
			}
			return res, nil
		}
		res.Available = true
		if opts.Check {
			return res, nil
		}
		if !ownersChecked {
			if opts.CheckActiveOwners != nil {
				if err := opts.CheckActiveOwners(ctx); err != nil {
					return res, err
				}
			}
			ownersChecked = true
		}
		asset, err := m.Selection(opts.GOOS, opts.GOARCH)
		if err != nil {
			return res, fmt.Errorf("%w: %v", errIntegrity, err)
		}
		state, err := stateDir(opts.StateDir)
		if err != nil {
			return res, err
		}
		attempt, err := os.MkdirTemp(state, "attempt-")
		if err != nil {
			return res, err
		}
		cleanup := func() { _ = os.RemoveAll(attempt) }
		archive := filepath.Join(attempt, asset.ArchiveName)
		err = c.download(ctx, artifactURL(base, m.Tag, asset.ArchiveName), archive, asset.ArchiveSize, asset.ArchiveHash, userAgent)
		if err != nil {
			cleanup()
			if errors.Is(err, errIntegrity) {
				return res, err
			}
			transportErr = err
			continue
		}
		binary, err := release.ReadBinary(archive, asset.BinaryName)
		if err != nil {
			cleanup()
			return res, fmt.Errorf("%w: %v", errIntegrity, err)
		}
		if int64(len(binary)) != asset.BinarySize || release.SHA256Hex(binary) != asset.BinaryHash {
			cleanup()
			return res, fmt.Errorf("%w: executable size or SHA-256 mismatch", errIntegrity)
		}
		exe := opts.Executable
		if exe == "" {
			exe, err = os.Executable()
			if err != nil {
				cleanup()
				return res, fmt.Errorf("locate current executable: %w", err)
			}
		}
		if err := applyBinary(exe, opts.GOOS, binary, attempt, m.Version); err != nil {
			cleanup()
			return res, err
		}
		cleanup()
		res.Updated = true
		return res, nil
	}
	if transportErr != nil {
		return res, transportErr
	}
	return res, fmt.Errorf("no release source was available")
}
