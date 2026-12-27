package transfer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// relayDialCall records one connector dial made by Relay, including which
// endpoint session/asset was used.
type relayDialCall struct {
	Role      string
	AssetID   string
	AssetName string
}

// relayConnector routes Relay's two endpoint dials to two independent
// in-process SSH+SFTP test servers by session identity, and records every
// dial. This lets tests assert exactly one connection per endpoint and that
// each endpoint receives its own resolved session and asset.
type relayConnector struct {
	srcSrv, dstSrv         *testSSHServer
	srcSession, dstSession jumpserver.Session
	failRole               string

	mu    sync.Mutex
	calls []relayDialCall
}

func (c *relayConnector) Dial(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Connection, error) {
	role := ""
	var srv *testSSHServer
	switch session {
	case c.srcSession:
		role, srv = "src", c.srcSrv
	case c.dstSession:
		role, srv = "dst", c.dstSrv
	default:
		return nil, fmt.Errorf("relayConnector: unexpected session passed to Dial (asset %q)", asset.Name)
	}
	c.mu.Lock()
	c.calls = append(c.calls, relayDialCall{Role: role, AssetID: asset.ID, AssetName: asset.Name})
	fail := c.failRole == role
	c.mu.Unlock()
	if fail {
		return nil, errors.New("injected connector failure for " + role)
	}
	if srv == nil {
		return nil, fmt.Errorf("relayConnector: no server configured for role %s", role)
	}
	client, err := dialTestClient(ctx, srv.addr())
	if err != nil {
		return nil, err
	}
	return &testConnection{client: client}, nil
}

func (c *relayConnector) callsSnapshot() []relayDialCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]relayDialCall(nil), c.calls...)
}

func (c *relayConnector) dialCount() int {
	return len(c.callsSnapshot())
}

func (c *relayConnector) countRole(role string) int {
	n := 0
	for _, call := range c.callsSnapshot() {
		if call.Role == role {
			n++
		}
	}
	return n
}

func (c *relayConnector) roles() []string {
	calls := c.callsSnapshot()
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.Role
	}
	return out
}

// relayEnv bundles two real in-process SSH+SFTP endpoints (source and
// destination), distinct fake sessions and assets, and a routing connector.
type relayEnv struct {
	srcSrv, dstSrv         *testSSHServer
	conn                   *relayConnector
	srcSession, dstSession *fakeSession
	srcAsset, dstAsset     jumpserver.Asset
}

func newRelayEnv(t *testing.T) *relayEnv {
	t.Helper()
	return newRelayEnvWith(t, newTestSSHServer(t), newTestSSHServer(t))
}

func newRelayEnvWith(t *testing.T, srcSrv, dstSrv *testSSHServer) *relayEnv {
	t.Helper()
	srcSess := &fakeSession{baseURL: "http://src.test"}
	dstSess := &fakeSession{baseURL: "http://dst.test"}
	conn := &relayConnector{srcSrv: srcSrv, dstSrv: dstSrv, srcSession: srcSess, dstSession: dstSess}
	return &relayEnv{
		srcSrv: srcSrv, dstSrv: dstSrv, conn: conn,
		srcSession: srcSess, dstSession: dstSess,
		srcAsset: jumpserver.Asset{ID: "src-asset", Name: "src-asset"},
		dstAsset: jumpserver.Asset{ID: "dst-asset", Name: "dst-asset"},
	}
}

func (e *relayEnv) opts() Options { return Options{Connector: e.conn} }

func (e *relayEnv) relay(ctx context.Context, spec RelaySpec, mutate func(*Options)) (Summary, error) {
	opts := e.opts()
	if mutate != nil {
		mutate(&opts)
	}
	return Relay(ctx, e.srcSession, e.srcAsset, e.dstSession, e.dstAsset, spec, opts)
}

func relaySpecOf(srcPath, dstPath string) RelaySpec {
	return RelaySpec{
		SrcAsset: "src-asset", SrcPath: srcPath,
		DstAsset: "dst-asset", DstPath: dstPath,
	}
}

// assertEndpointsClosed waits until both test servers report no open SSH
// connection (Relay must close both connections before returning).
func (e *relayEnv) assertEndpointsClosed(t *testing.T) {
	t.Helper()
	waitFor(t, 5*time.Second, "source server connection to close", func() bool { return e.srcSrv.openConns() == 0 })
	waitFor(t, 5*time.Second, "destination server connection to close", func() bool { return e.dstSrv.openConns() == 0 })
}
