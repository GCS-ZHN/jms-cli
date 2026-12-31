package runtime

import (
	"context"
	"fmt"
	"sync"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// sessionSlot is a swappable jumpserver.Session. The daemon and its Opener
// hold the same slot: revalidating an asset and creating one-use connection
// tokens both read the current session through it. A CLI-driven
// RenewSession request replaces the wrapped session atomically only after the
// replacement was restored from state and revalidated successfully.
type sessionSlot struct {
	mu      sync.RWMutex
	session jumpserver.Session
}

// newSessionSlot wraps session for in-place replacement.
func newSessionSlot(session jumpserver.Session) *sessionSlot {
	return &sessionSlot{session: session}
}

// current returns the session currently held by the slot.
func (s *sessionSlot) current() jumpserver.Session {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.session
}

// set atomically replaces the wrapped session. Callers must only pass a
// fully restored and validated session.
func (s *sessionSlot) set(session jumpserver.Session) {
	if s == nil || session == nil {
		return
	}
	s.mu.Lock()
	s.session = session
	s.mu.Unlock()
}

// BaseURL implements jumpserver.Session.
func (s *sessionSlot) BaseURL() string {
	current := s.current()
	if current == nil {
		return ""
	}
	return current.BaseURL()
}

// SessionID implements jumpserver.Session.
func (s *sessionSlot) SessionID() string {
	current := s.current()
	if current == nil {
		return ""
	}
	return current.SessionID()
}

// ListAssets implements jumpserver.Session.
func (s *sessionSlot) ListAssets(ctx context.Context, keyword string, limit int) ([]jumpserver.Asset, error) {
	current := s.current()
	if current == nil {
		return nil, fmt.Errorf("%w: no JumpServer session available", ErrUnavailable)
	}
	return current.ListAssets(ctx, keyword, limit)
}

// ResolveAsset implements jumpserver.Session.
func (s *sessionSlot) ResolveAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	current := s.current()
	if current == nil {
		return jumpserver.Asset{}, fmt.Errorf("%w: no JumpServer session available", ErrUnavailable)
	}
	return current.ResolveAsset(ctx, name, account, protocol)
}

// CreateConnectionToken implements jumpserver.Session. Link setup reads the
// current session so a reconnect after a renew uses the new credentials.
func (s *sessionSlot) CreateConnectionToken(ctx context.Context, asset jumpserver.Asset, protocol, connectMethod string) (jumpserver.Token, error) {
	current := s.current()
	if current == nil {
		return jumpserver.Token{}, fmt.Errorf("%w: no JumpServer session available", ErrUnavailable)
	}
	return current.CreateConnectionToken(ctx, asset, protocol, connectMethod)
}

// RevalidateAsset delegates the live account/protocol check to the current
// session. Production sessions and test stubs implement the same method; a
// session without it cannot prove current permissions and is rejected.
func (s *sessionSlot) RevalidateAsset(ctx context.Context, name, account, protocol string) (jumpserver.Asset, error) {
	current := s.current()
	if current == nil {
		return jumpserver.Asset{}, fmt.Errorf("%w: no JumpServer session available", ErrUnavailable)
	}
	checker, ok := current.(interface {
		RevalidateAsset(context.Context, string, string, string) (jumpserver.Asset, error)
	})
	if !ok {
		return jumpserver.Asset{}, fmt.Errorf("%w: restored session cannot revalidate account and protocol permissions", ErrUnavailable)
	}
	return checker.RevalidateAsset(ctx, name, account, protocol)
}

// Ensure sessionSlot can be used anywhere a jumpserver.Session is accepted and
// satisfies the daemon's revalidation capability check.
var _ jumpserver.Session = (*sessionSlot)(nil)
