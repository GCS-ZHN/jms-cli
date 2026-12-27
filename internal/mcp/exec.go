package mcp

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GCS-ZHN/jms-cli/internal/transport"
)

// exec implements jms_exec: resolve the asset, open the AUTO terminal backend
// and run the command under one overall timeout.
//
// A non-zero remote exit status is a normal result and returns the captured
// stdout, matching Python's terminal.execute(check=False). Only backend
// errors, timeouts and cancellations produce "ERROR: ..." text.
func (t *toolset) exec(ctx context.Context, _ *sdk.CallToolRequest, in execInput) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()

	timeoutSeconds := defaultExecTimeoutSeconds
	if in.Timeout != nil {
		timeoutSeconds = *in.Timeout
	}
	if timeoutSeconds <= 0 {
		return t.fail(scrub, fmt.Errorf(
			"invalid timeout %d: must be a positive number of seconds", timeoutSeconds))
	}
	if int64(timeoutSeconds) > math.MaxInt64/int64(time.Second) {
		return t.fail(scrub, fmt.Errorf("invalid timeout %d: too large", timeoutSeconds))
	}

	store, err := t.openStore(t.configPath(in.ConfigPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	ep, err := t.resolveEndpoint(ctx, store, optionalString(in.Server), in.Asset, scrub, "")
	if err != nil {
		return t.fail(scrub, err)
	}

	terminal, err := t.deps.OpenBackend(ctx, autoBackend, ep.session, ep.asset)
	if err != nil {
		return t.fail(scrub, fmt.Errorf(
			"open %s terminal for asset %q on server %q: %w",
			autoBackend, in.Asset, ep.server.Name, err))
	}
	if terminal == nil {
		return t.fail(scrub, fmt.Errorf(
			"open %s terminal for asset %q on server %q: no terminal returned",
			autoBackend, in.Asset, ep.server.Name))
	}
	defer func() { _ = terminal.Close() }()

	// The deadline bounds the complete command, not a single read. Passing the
	// same timeout in ExecOptions keeps backends consistent even if they do not
	// rely on the context.
	timeout := time.Duration(timeoutSeconds) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, err := terminal.Execute(execCtx, in.Command, transport.ExecOptions{Timeout: timeout})
	if err != nil {
		return t.fail(scrub, fmt.Errorf("execute command on %q: %w", in.Asset, err))
	}
	// Python's terminal.execute returns stripped stdout for any exit status.
	// The SSH backend leaves stderr separate (not part of the result), while
	// the WebSocket backend reports its merged stream in Stdout.
	return textResult(strings.TrimSpace(string(result.Stdout))), nil, nil
}
