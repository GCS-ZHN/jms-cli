package jms_test

import (
	"context"
	"errors"
	"sync"

	"github.com/GCS-ZHN/jms-cli"
)

// errFakeNoToken is returned by fakeSession.CreateConnectionToken when a test
// does not override tokenFn. It lets backend/transfer routing tests fail before
// any real network I/O.
var errFakeNoToken = errors.New("fake session: no connection token")

type fakeListCall struct {
	keyword string
	limit   int
}

type fakeResolveCall struct {
	name     string
	account  string
	protocol string
}

type fakeTokenCall struct {
	asset         jms.Asset
	protocol      string
	connectMethod string
}

// fakeSession is an external implementation of the public jms.Session
// interface. It proves callers can supply their own Session without importing
// internal packages.
type fakeSession struct {
	baseURL   string
	sessionID string

	mu           sync.Mutex
	listCalls    []fakeListCall
	resolveCalls []fakeResolveCall
	tokenCalls   []fakeTokenCall

	listFn    func(ctx context.Context, keyword string, limit int) ([]jms.Asset, error)
	resolveFn func(ctx context.Context, name, account, protocol string) (jms.Asset, error)
	tokenFn   func(ctx context.Context, asset jms.Asset, protocol, connectMethod string) (jms.Token, error)
}

var _ jms.Session = (*fakeSession)(nil)

// BaseURL implements jms.Session.
func (s *fakeSession) BaseURL() string { return s.baseURL }

// SessionID implements jms.Session.
func (s *fakeSession) SessionID() string { return s.sessionID }

// ListAssets implements jms.Session.
func (s *fakeSession) ListAssets(ctx context.Context, keyword string, limit int) ([]jms.Asset, error) {
	s.mu.Lock()
	s.listCalls = append(s.listCalls, fakeListCall{keyword: keyword, limit: limit})
	fn := s.listFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, keyword, limit)
	}
	return nil, errors.New("fake session: ListAssets is not configured")
}

// ResolveAsset implements jms.Session.
func (s *fakeSession) ResolveAsset(ctx context.Context, name, account, protocol string) (jms.Asset, error) {
	s.mu.Lock()
	s.resolveCalls = append(s.resolveCalls, fakeResolveCall{name: name, account: account, protocol: protocol})
	fn := s.resolveFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, account, protocol)
	}
	return jms.Asset{}, errors.New("fake session: ResolveAsset is not configured")
}

// CreateConnectionToken implements jms.Session.
func (s *fakeSession) CreateConnectionToken(ctx context.Context, asset jms.Asset, protocol, connectMethod string) (jms.Token, error) {
	s.mu.Lock()
	s.tokenCalls = append(s.tokenCalls, fakeTokenCall{asset: asset, protocol: protocol, connectMethod: connectMethod})
	fn := s.tokenFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, asset, protocol, connectMethod)
	}
	return jms.Token{}, errFakeNoToken
}

func (s *fakeSession) tokenCallsSnapshot() []fakeTokenCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeTokenCall(nil), s.tokenCalls...)
}

type fakeExecCall struct {
	command string
	opts    jms.ExecOptions
}

// fakeTerminal is an external implementation of the public jms.Terminal
// interface. It records calls so tests can assert that OpenTerminal forwarded
// sessions, assets, options and results.
type fakeTerminal struct {
	name        string
	sessionBase string
	asset       jms.Asset

	mu               sync.Mutex
	execCalls        []fakeExecCall
	closeCalls       int
	interactiveCalls int
	execFn           func(ctx context.Context, command string, opts jms.ExecOptions) (jms.ExecResult, error)
}

var _ jms.Terminal = (*fakeTerminal)(nil)

// Execute implements jms.Terminal.
func (t *fakeTerminal) Execute(ctx context.Context, command string, opts jms.ExecOptions) (jms.ExecResult, error) {
	t.mu.Lock()
	t.execCalls = append(t.execCalls, fakeExecCall{command: command, opts: opts})
	fn := t.execFn
	t.mu.Unlock()
	if fn != nil {
		return fn(ctx, command, opts)
	}
	return jms.ExecResult{
		Stdout:   []byte("fake stdout"),
		Stderr:   []byte("fake stderr"),
		ExitCode: 7,
	}, nil
}

// Close implements jms.Terminal.
func (t *fakeTerminal) Close() error {
	t.mu.Lock()
	t.closeCalls++
	t.mu.Unlock()
	return nil
}

// BackendName implements jms.Terminal.
func (t *fakeTerminal) BackendName() string { return t.name }

func (t *fakeTerminal) execSnapshot() []fakeExecCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]fakeExecCall(nil), t.execCalls...)
}

func (t *fakeTerminal) closeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closeCalls
}

func (t *fakeTerminal) interactiveCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.interactiveCalls
}

// fakeInteractiveTerminal adds Interactive to fakeTerminal, satisfying the
// public jms.InteractiveTerminal interface.
type fakeInteractiveTerminal struct {
	*fakeTerminal
}

var _ jms.InteractiveTerminal = (*fakeInteractiveTerminal)(nil)

// Interactive implements jms.InteractiveTerminal.
func (t *fakeInteractiveTerminal) Interactive(ctx context.Context) error {
	t.mu.Lock()
	t.interactiveCalls++
	t.mu.Unlock()
	return nil
}
