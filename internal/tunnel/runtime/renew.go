package runtime

import (
	"context"
	"fmt"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// handleRenew serves one CLI-driven session hot-swap request after hello. The
// client sends the freshly authenticated in-memory SessionState (including
// optional refresh credentials) in a frameRenew frame; the owner restores and
// revalidates it before atomically replacing the session shared with its
// opener. A failed validation leaves the current session untouched. The
// request and its response never contain logs of the session state.
func (d *daemon) handleRenew(sc *serverConn) {
	f, err := readFrame(sc.conn)
	if err != nil {
		return
	}
	defer func() {
		for i := range f.payload {
			f.payload[i] = 0
		}
	}()
	if f.typ != frameRenew {
		_ = sc.writeError(fmt.Errorf("%w: expected renew frame, got type %d", ErrProtocol, f.typ))
		return
	}
	var state jumpserver.SessionState
	if err := decodeJSONFrame(f, &state); err != nil {
		// Never echo the decode error: it can describe secret-bearing fields
		// of a malformed request.
		_ = sc.writeError(fmt.Errorf("%w: invalid renew request", ErrProtocol))
		return
	}
	defer func() { state = jumpserver.SessionState{} }()
	if d.isShuttingDown() {
		_ = sc.writeError(fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable))
		return
	}
	if err := d.renewSession(d.ctx, state); err != nil {
		_ = sc.writeError(err)
		return
	}
	_ = sc.writeJSON(frameRenewOK, struct{}{})
}

// renewSession validates a replacement session and atomically installs it.
// The bound server URL must match, the state must restore without any login,
// and one live asset revalidation (including its account/protocol permissions
// and bound asset id) must succeed through the replacement before the old
// session is replaced. renewMu serializes concurrent swaps.
func (d *daemon) renewSession(ctx context.Context, state jumpserver.SessionState) error {
	d.renewMu.Lock()
	defer d.renewMu.Unlock()
	slot := d.sessionSlot
	if slot == nil {
		if current, ok := d.session.(*sessionSlot); ok {
			slot = current
		}
	}
	if slot == nil {
		return fmt.Errorf("%w: session hot-swap is unavailable", ErrInternal)
	}
	if d.isShuttingDown() {
		return fmt.Errorf("%w: tunnel owner is shutting down", ErrUnavailable)
	}
	if normalizeBaseURL(state.BaseURL) != normalizeBaseURL(d.target.Server.BaseURL) {
		return fmt.Errorf("%w: renewed session server URL does not match the bound target", ErrIdentityChanged)
	}
	restored, err := jumpserver.RestoreSession(state)
	if err != nil {
		// RestoreSession errors are secret-free; keep a bounded, classified
		// message without echoing state fields.
		return fmt.Errorf("%w: renewed session state is invalid: %v", ErrProtocol, err)
	}
	parent := ctx
	if parent == nil {
		parent = context.Background()
	}
	revalCtx, cancel := context.WithTimeout(parent, revalidateTimeout)
	defer cancel()
	if _, err := revalidateAssetWithSession(revalCtx, restored, d.target); err != nil {
		// The old session remains installed; its diagnostic bit is unchanged.
		return err
	}
	slot.set(restored)
	d.clearAuthFailure()
	return nil
}
