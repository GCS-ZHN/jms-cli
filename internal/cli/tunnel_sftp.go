//go:build linux || darwin

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/transfer"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

func runSFTPTunnel(
	ctx context.Context,
	deps Deps,
	configPath string,
	parsed transfer.ParsedSpec,
	opts *sftpOptions,
	policy transfer.ChunkPolicy,
	splitPolicy transfer.ChunkSplitPolicy,
) error {
	xferOpts := sftpTransferOptions(deps, opts, policy, splitPolicy)
	usageID := newTunnelUsageID()
	if relay := parsed.Relay; relay != nil {
		src, err := findOrStartTunnel(ctx, deps, configPath, tunnelSpec(relay.SrcAsset, relay.SrcServer), tunnelStart{
			Account: opts.account, ServeCommand: defaultServeCommand,
			Required: []string{rpc.CapSFTP}, Interactive: true,
		})
		if err != nil {
			return fmt.Errorf("relay source: %w", err)
		}
		dst, err := findOrStartTunnel(ctx, deps, configPath, tunnelSpec(relay.DstAsset, relay.DstServer), tunnelStart{
			Account: opts.account, ServeCommand: defaultServeCommand,
			Required: []string{rpc.CapSFTP}, Interactive: true,
		})
		if err != nil {
			return fmt.Errorf("relay destination: %w", err)
		}
		xferOpts.TransportConnector = &orderedTunnelConnector{clients: []*runtime.Client{src, dst}, usageID: usageID}
		summary, err := transfer.Relay(
			ctx, nil, tunnelAsset(src.Target()), nil, tunnelAsset(dst.Target()),
			*relay, xferOpts,
		)
		if err != nil {
			return fmt.Errorf("sftp relay: %w", err)
		}
		printTransferSummary(deps.Stdout, summary)
		return nil
	}

	spec := parsed.Direct
	client, err := findOrStartTunnel(ctx, deps, configPath, tunnelSpec(spec.Asset, spec.Server), tunnelStart{
		Account: opts.account, ServeCommand: defaultServeCommand,
		Required: []string{rpc.CapSFTP}, Interactive: true,
	})
	if err != nil {
		return err
	}
	xferOpts.TransportConnector = &orderedTunnelConnector{clients: []*runtime.Client{client}, usageID: usageID}
	summary, err := transfer.Direct(ctx, nil, tunnelAsset(client.Target()), *spec, xferOpts)
	if err != nil {
		return fmt.Errorf("sftp: %w", err)
	}
	printTransferSummary(deps.Stdout, summary)
	return nil
}

func tunnelSpec(asset, server string) string {
	if server == "" {
		return asset
	}
	return asset + "@" + server
}

func tunnelAsset(target runtime.Target) jumpserver.Asset {
	return jumpserver.Asset{
		ID: target.AssetID, Name: target.AssetName,
		Account: target.Account, Protocol: target.Protocol,
	}
}

// orderedTunnelConnector supplies one fresh transport per transfer endpoint.
// Direct opens one; Relay opens source then destination. The transfer engine
// documents one dial per endpoint, so order is sufficient even if two servers
// happen to use the same asset ID.
type orderedTunnelConnector struct {
	mu      sync.Mutex
	clients []*runtime.Client
	next    int
	usageID string
}

func (c *orderedTunnelConnector) DialTransport(ctx context.Context, _ jumpserver.Session, _ jumpserver.Asset) (transfer.RemoteTransport, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.next >= len(c.clients) {
		return nil, fmt.Errorf("unexpected extra tunnel transfer endpoint")
	}
	client := c.clients[c.next]
	c.next++
	return &tunnelSFTPTransport{client: client, usageID: c.usageID, ops: make(map[*runtime.Operation]struct{})}, nil
}

// tunnelSFTPTransport implements transfer.RemoteTransport over one tunnel
// owner. Each SFTP session and each verification command gets its own RPC
// channel; the owner's single SSH transport is still reused.
type tunnelSFTPTransport struct {
	client  *runtime.Client
	usageID string

	mu     sync.Mutex
	closed bool
	ops    map[*runtime.Operation]struct{}
}

func (t *tunnelSFTPTransport) NewSFTPClient(ctx context.Context) (*sftp.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	op, err := t.client.Open(ctx, runtime.OperationSpec{
		Kind: runtime.OpSFTP, CountUsage: true, UsageID: t.usageID,
	})
	if err != nil {
		return nil, err
	}
	if err := t.track(op); err != nil {
		_ = op.Close()
		return nil, err
	}
	tail := &tailBuffer{limit: 16 << 10}
	// sftp-server's stderr is not part of the SFTP byte stream. Drain it so a
	// chatty failure can never block the helper. It may only be consumed after
	// the session ends; this goroutine owns the read for the operation.
	go func() { _, _ = io.Copy(tail, op.Stderr()) }()
	client, err := sftp.NewClientPipe(op.Stdout(), op.Stdin())
	if err != nil {
		op.Cancel()
		_ = op.Close()
		if detail := tail.String(); detail != "" {
			return nil, fmt.Errorf("open tunnel SFTP subsystem: %w (%s)", err, detail)
		}
		return nil, fmt.Errorf("open tunnel SFTP subsystem: %w", err)
	}
	return client, nil
}

func (t *tunnelSFTPTransport) track(op *runtime.Operation) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return runtime.ErrClosed
	}
	t.ops[op] = struct{}{}
	return nil
}

func (t *tunnelSFTPTransport) CommandRunner() transfer.CommandRunner {
	return &tunnelCommandRunner{client: t.client}
}

func (t *tunnelSFTPTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	ops := make([]*runtime.Operation, 0, len(t.ops))
	for op := range t.ops {
		ops = append(ops, op)
	}
	t.ops = nil
	t.mu.Unlock()
	var first error
	for _, op := range ops {
		if err := op.Close(); err != nil && first == nil && !errors.Is(err, runtime.ErrClosed) {
			first = err
		}
	}
	return first
}

// tunnelCommandRunner implements the transfer engine's short remote commands
// (md5sum, dd, cat, stat, rm) through tunnel exec channels.
type tunnelCommandRunner struct {
	client *runtime.Client
}

func (r *tunnelCommandRunner) Execute(ctx context.Context, command string, timeout time.Duration) (stdout, stderr []byte, exitCode int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, &transfer.RemoteCommandError{Op: "exec", Command: command, Err: fmt.Errorf("transfer canceled before command start: %w", err)}
	}
	op, err := r.client.Open(ctx, runtime.OperationSpec{
		Kind: runtime.OpExec, Command: command, LoginShell: false,
	})
	if err != nil {
		return nil, nil, 0, &transfer.RemoteCommandError{Op: "exec", Command: command, Err: err}
	}
	defer func() { _ = op.Close() }()
	outCh := make(chan []byte, 1)
	errCh := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(op.Stdout())
		outCh <- data
	}()
	go func() {
		data, _ := io.ReadAll(op.Stderr())
		errCh <- data
	}()
	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	status, waitErr := op.Wait(execCtx)
	if waitErr != nil {
		if execCtx.Err() != nil {
			op.Cancel()
		}
		_ = op.Close()
	}
	out := <-outCh
	errOut := <-errCh
	if waitErr != nil {
		return out, errOut, 0, &transfer.RemoteCommandError{Op: "exec", Command: command, Stdout: out, Stderr: errOut, Err: waitErr}
	}
	if status.Code != 0 {
		// A non-zero status is a normal result to this interface, not a
		// transport error. The transfer engine decides whether it is fatal.
		return out, errOut, status.Code, nil
	}
	return out, errOut, 0, nil
}

// tailBuffer keeps only the last limit bytes written to it and reports success
// for every write so a diagnostic reader never blocks its producer.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		b.limit = 16 << 10
	}
	_, _ = b.buf.Write(p)
	if b.buf.Len() > b.limit {
		trimmed := append([]byte(nil), b.buf.Bytes()[b.buf.Len()-b.limit:]...)
		b.buf.Reset()
		_, _ = b.buf.Write(trimmed)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
