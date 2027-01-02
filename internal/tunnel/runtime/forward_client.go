package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// ForwardList returns the mappings currently owned by this tunnel.
func (c *Client) ForwardList(ctx context.Context) ([]ForwardMapping, error) {
	resp, _, err := c.forwardRequest(ctx, forwardRequest{Action: forwardActionList}, false)
	return resp.Mappings, err
}

// ForwardListWithTelemetry returns current mappings and their optional live
// statistics from the same list snapshot. Older owners return no telemetry.
func (c *Client) ForwardListWithTelemetry(ctx context.Context) ([]ForwardMapping, []ForwardMappingTelemetry, error) {
	resp, _, err := c.forwardRequest(ctx, forwardRequest{Action: forwardActionList}, false)
	return resp.Mappings, resp.Telemetry, err
}

// ForwardAdd creates persistent owner-owned mappings and returns after the
// owner has bound all of them. The mappings remain after this call and after
// the controlling CLI exits.
func (c *Client) ForwardAdd(ctx context.Context, specs []ForwardSpec) ([]ForwardMapping, error) {
	for i := range specs {
		normalized, err := NormalizeForwardSpec(specs[i])
		if err != nil {
			return nil, err
		}
		specs[i] = normalized
	}
	resp, _, err := c.forwardRequest(ctx, forwardRequest{Action: forwardActionAdd, Mappings: specs}, false)
	return resp.Mappings, err
}

// ForwardAttach creates mappings whose lifetime is tied to the returned
// attachment. Closing the attachment, or losing the CLI process, removes those
// mappings in the owner.
func (c *Client) ForwardAttach(ctx context.Context, specs []ForwardSpec) (*ForwardAttachment, []ForwardMapping, error) {
	for i := range specs {
		normalized, err := NormalizeForwardSpec(specs[i])
		if err != nil {
			return nil, nil, err
		}
		specs[i] = normalized
	}
	resp, conn, err := c.forwardRequest(ctx, forwardRequest{
		Action: forwardActionAdd, Mappings: specs, Foreground: true,
	}, true)
	if err != nil {
		return nil, nil, err
	}
	attachment := &ForwardAttachment{conn: conn, done: make(chan struct{})}
	go func() {
		var b [1]byte
		for {
			if _, err := conn.Read(b[:]); err != nil {
				close(attachment.done)
				return
			}
		}
	}()
	return attachment, resp.Mappings, nil
}

// ForwardRemove removes selected mappings, or every mapping when all is set.
// It returns the mappings that remain.
func (c *Client) ForwardRemove(ctx context.Context, ids []string, all bool) ([]ForwardMapping, error) {
	if !all && len(ids) == 0 {
		return nil, fmt.Errorf("%w: no forwarding mapping selected", ErrForward)
	}
	resp, _, err := c.forwardRequest(ctx, forwardRequest{Action: forwardActionRemove, IDs: ids, All: all}, false)
	return resp.Mappings, err
}

// ForwardAttachment represents a live foreground forward control session.
// The owner removes its mappings when Done closes or Close is called.
type ForwardAttachment struct {
	conn      net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

// Done closes when the owner ends the foreground attachment.
func (a *ForwardAttachment) Done() <-chan struct{} { return a.done }

// Close ends the attachment and asks the owner to remove its mappings.
func (a *ForwardAttachment) Close() error {
	a.closeOnce.Do(func() { _ = a.conn.Close() })
	return nil
}

func (c *Client) forwardRequest(ctx context.Context, req forwardRequest, keep bool) (forwardResponse, net.Conn, error) {
	if c == nil {
		return forwardResponse{}, nil, fmt.Errorf("%w: nil client", ErrUnavailable)
	}
	conn, hello, err := dialHello(ctx, c.socketPath, c.buildInfo, c.targetKey, kindForward, c.probeTimeout)
	if err != nil {
		return forwardResponse{}, nil, err
	}
	closeConn := true
	defer func() {
		if closeConn {
			_ = conn.Close()
		}
	}()
	if hello.ProtocolVersion != c.protocolVersion {
		return forwardResponse{}, nil, fmt.Errorf("%w: daemon protocol version %d, client %d", ErrIncompatible, hello.ProtocolVersion, c.protocolVersion)
	}
	if !hello.BuildInfo.Equal(c.buildInfo) {
		return forwardResponse{}, nil, fmt.Errorf("%w: daemon build %s, client build %s", ErrIncompatible, hello.BuildInfo, c.buildInfo)
	}
	if hello.TargetKey != c.targetKey || hello.Target.key() != c.targetKey {
		return forwardResponse{}, nil, fmt.Errorf("%w: daemon target does not match the requested target", ErrIncompatible)
	}

	stopWatch := watchContextClose(ctx, conn)
	err = writeJSONFrame(conn, frameForwardRequest, req)
	if err == nil {
		var f frame
		f, err = readFrame(conn)
		if err == nil {
			switch f.typ {
			case frameForwardOK:
				var resp forwardResponse
				if err = decodeJSONFrame(f, &resp); err == nil {
					stopWatch()
					closeConn = !keep
					if keep {
						_ = conn.SetDeadline(time.Time{})
					}
					return resp, conn, nil
				}
			case frameError:
				var msg errorMsg
				if err = decodeJSONFrame(f, &msg); err == nil {
					err = errForCode(msg.Code, msg.Message)
				}
			default:
				err = fmt.Errorf("%w: unexpected frame type %d for forward request", ErrProtocol, f.typ)
			}
		}
	}
	stopWatch()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return forwardResponse{}, nil, fmt.Errorf("%w: %w", ErrCancelled, ctxErr)
	}
	if err != nil {
		if errors.Is(err, ErrForward) || errors.Is(err, ErrIncompatible) || errors.Is(err, ErrUnsupported) ||
			errors.Is(err, ErrUnavailable) || errors.Is(err, ErrAuthExpired) || errors.Is(err, ErrIdentityChanged) ||
			errors.Is(err, ErrAssetNotFound) || errors.Is(err, ErrCancelled) || errors.Is(err, ErrHelper) ||
			errors.Is(err, ErrProtocol) || errors.Is(err, ErrClosed) || errors.Is(err, ErrInternal) {
			return forwardResponse{}, nil, err
		}
		return forwardResponse{}, nil, fmt.Errorf("%w: forward request: %v", ErrUnavailable, err)
	}
	return forwardResponse{}, nil, fmt.Errorf("%w: forward request failed", ErrUnavailable)
}
