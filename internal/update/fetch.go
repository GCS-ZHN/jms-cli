package update

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/release"
)

const (
	officialBase = "https://github.com/GCS-ZHN/jms-cli"
	requestLimit = 5 * time.Minute
)

var (
	errTransport = errors.New("release source unavailable")
	errIntegrity = errors.New("release integrity check failed")
)

// sourceBase validates and normalizes a release origin. The value can contain
// a path so a mirror or URL-prefix proxy can serve the GitHub release layout.
func sourceBase(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty release source")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("release source must be an HTTPS URL without credentials, query or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func normalizeSources(values []string) ([]string, error) {
	if len(values) == 0 {
		values = []string{officialBase}
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(values))
	for _, raw := range values {
		if raw == "github" {
			raw = officialBase
		}
		base, err := sourceBase(raw)
		if err != nil {
			return nil, err
		}
		if !seen[base] {
			seen[base] = true
			out = append(out, base)
		}
	}
	return out, nil
}

func latestManifestURL(base string) string {
	return base + "/releases/latest/download/" + release.ManifestName
}

func signatureURL(base, keyID string) string {
	return base + "/releases/latest/download/" + release.SignatureName(keyID)
}

func artifactURL(base, tag, name string) string {
	return base + "/releases/download/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
}

func secureClient(original *http.Client) *http.Client {
	var c http.Client
	if original != nil {
		c = *original
	} else {
		c.Transport = &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		}
	}
	previous := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("release download refused an HTTPS downgrade")
		}
		if len(via) >= 10 {
			return fmt.Errorf("release download stopped after too many redirects")
		}
		if previous != nil {
			return previous(req, via)
		}
		return nil
	}
	return &c
}

func (c *client) get(ctx context.Context, rawURL string, limit int64, userAgent string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errTransport, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errTransport, err)
	}
	defer resp.Body.Close()
	if resp.Request == nil || resp.Request.URL.Scheme != "https" {
		return nil, fmt.Errorf("%w: response was not HTTPS", errIntegrity)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: HTTP 404", errTransport)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: HTTP %d", errTransport, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errTransport, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: response exceeds size limit", errIntegrity)
	}
	return data, nil
}

func (c *client) manifest(ctx context.Context, base, userAgent string) (*release.Manifest, error) {
	data, err := c.get(ctx, latestManifestURL(base), release.MaxManifestSize, userAgent)
	if err != nil {
		return nil, err
	}
	sigs := make(map[string][]byte)
	var lastTransport error
	for _, key := range c.keys {
		sig, err := c.get(ctx, signatureURL(base, key.ID), 512, userAgent)
		if err != nil {
			if errors.Is(err, errIntegrity) {
				return nil, err
			}
			lastTransport = err
			continue
		}
		sigs[key.ID] = sig
	}
	if len(sigs) == 0 {
		if lastTransport != nil {
			return nil, fmt.Errorf("%w: no trusted signature could be downloaded: %v", errTransport, lastTransport)
		}
		return nil, fmt.Errorf("%w: release has no signature from a trusted key", errIntegrity)
	}
	if err := release.VerifyAny(data, sigs, c.keys); err != nil {
		return nil, fmt.Errorf("%w: %v", errIntegrity, err)
	}
	m, err := release.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIntegrity, err)
	}
	return m, nil
}

func (c *client) download(ctx context.Context, u string, dest string, size int64, wantHash, userAgent string) error {
	if size <= 0 || size > release.MaxArtifactSize {
		return fmt.Errorf("%w: invalid expected archive size", errIntegrity)
	}
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", errTransport, err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errTransport, err)
	}
	defer resp.Body.Close()
	if resp.Request == nil || resp.Request.URL.Scheme != "https" {
		return fmt.Errorf("%w: response was not HTTPS", errIntegrity)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: HTTP 404", errTransport)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: HTTP %d", errTransport, resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, size+1))
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("%w: %v", errTransport, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if n != size {
		return fmt.Errorf("%w: archive size mismatch", errIntegrity)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantHash {
		return fmt.Errorf("%w: archive SHA-256 mismatch", errIntegrity)
	}
	return nil
}
