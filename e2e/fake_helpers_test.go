package e2e

import (
	"testing"
)

// setupFake starts a fake JumpServer and returns an isolated test env whose
// secret list includes the fake's credentials.
func setupFake(t *testing.T, opts fakeOptions) (*testEnv, *fakeJumpServer) {
	t.Helper()
	f := newFakeJumpServer(t, opts)
	e := newTestEnv(t)
	e.syncFakeSecrets(f)
	return e, f
}

// syncFakeSecrets adds every credential-like value the fake has issued so far
// (including per-command token values) to the env's leak-check list. Call it
// after each CLI invocation that may have created connection tokens.
func (e *testEnv) syncFakeSecrets(f *fakeJumpServer) {
	e.secrets = append(e.secrets, f.liveSecrets()...)
}

// writeV1ConfigFor writes a v1 config pointing alias at the fake server.
func (f *fakeJumpServer) writeV1ConfigFor(t *testing.T, path, alias, otpSecret string) {
	t.Helper()
	writeV1Config(t, path, alias, v1Server{
		alias:    alias,
		host:     f.URL(),
		username: f.username,
		password: f.password,
		otp:      otpSecret,
	})
}

// setupFakeExec additionally starts a fake KoKo SSH endpoint on the hard-coded
// P0 KoKo port. If port 2222 cannot be bound, the test skips with a clear
// reason instead of producing a false negative.
func setupFakeExec(t *testing.T, opts fakeOptions) (*testEnv, *fakeJumpServer) {
	t.Helper()
	e, f := setupFake(t, opts)
	k, err := startFakeKoko(t, "127.0.0.1:2222", e.dir)
	if err != nil {
		t.Skipf("fake KoKo cannot bind 127.0.0.1:2222: %v (P0 SSH backend hard-codes the KoKo port; free it and rerun)", err)
	}
	f.attachKoko(k)
	e.syncFakeSecrets(f)
	return e, f
}
