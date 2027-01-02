//go:build !linux && !darwin

package rpc

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
)

// ServerConfig configures the asset-side RPC handler. On platforms other than
// Linux and macOS the asset-side operations are unavailable and NewHandler
// fails with ErrUnsupportedPlatform.
type ServerConfig struct {
	Token             string
	Build             buildinfo.Info
	Protocol          int
	Shell             string
	SFTPPath          string
	StdinWindow       int
	TerminateGrace    time.Duration
	HandshakeTimeout  time.Duration
	ShutdownRequested func()
	// Admission is accepted here for source compatibility with the helper;
	// asset-side handlers are unavailable on this platform.
	Admission func(operation string) (release func(), ok bool)
}

// Handler serves the asset-side end of the tunnel RPC. It is unavailable on
// platforms other than Linux and macOS.
type Handler struct{}

// NewHandler always fails with ErrUnsupportedPlatform on this platform.
func NewHandler(ServerConfig) (*Handler, error) {
	return nil, fmt.Errorf("%w: asset-side tunnel helper requires Linux or macOS", ErrUnsupportedPlatform)
}

// Serve closes stream and returns ErrUnsupportedPlatform on this platform.
func (h *Handler) Serve(_ context.Context, stream io.ReadWriteCloser) error {
	if stream != nil {
		_ = stream.Close()
	}
	return fmt.Errorf("%w: asset-side tunnel helper requires Linux or macOS", ErrUnsupportedPlatform)
}
