package transfer

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// statusRecorder captures StatusFunc messages from a transfer.
type statusRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *statusRecorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

func (r *statusRecorder) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

// index returns the index of the first message containing substr, or -1.
func (r *statusRecorder) index(substr string) int {
	for i, m := range r.messages() {
		if strings.Contains(m, substr) {
			return i
		}
	}
	return -1
}

func (r *statusRecorder) count(substr string) int {
	n := 0
	for _, m := range r.messages() {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

func (r *statusRecorder) requireMessage(t *testing.T, substr string) string {
	t.Helper()
	for _, m := range r.messages() {
		if strings.Contains(m, substr) {
			return m
		}
	}
	t.Fatalf("status messages %q do not contain %q", r.messages(), substr)
	return ""
}

// progressRecorder captures ProgressFunc deltas from a transfer.
type progressRecorder struct {
	mu     sync.Mutex
	deltas []int64
	byPath map[string]int64
}

func newProgressRecorder() *progressRecorder {
	return &progressRecorder{byPath: make(map[string]int64)}
}

func (r *progressRecorder) add(task FileTask, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deltas = append(r.deltas, n)
	r.byPath[task.SrcPath+":"+task.DstPath] += n
}

func (r *progressRecorder) all() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.deltas...)
}

func (r *progressRecorder) sum() int64 {
	var total int64
	for _, d := range r.all() {
		total += d
	}
	return total
}

func (r *progressRecorder) has(delta int64) bool {
	for _, d := range r.all() {
		if d == delta {
			return true
		}
	}
	return false
}

func (r *progressRecorder) bytesFor(task FileTask) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byPath[task.SrcPath+":"+task.DstPath]
}

func uploadSpec(local, remote string) TransferSpec {
	return TransferSpec{Asset: "test-asset", RemotePath: remote, LocalPath: local, IsUpload: true}
}

func downloadSpec(remote, local string) TransferSpec {
	return TransferSpec{Asset: "test-asset", RemotePath: remote, LocalPath: local, IsUpload: false}
}

func jumpserverAssetForTest() jumpserver.Asset {
	return jumpserver.Asset{Name: "test-asset", ID: "asset-1"}
}

func (e *transferEnv) directUpload(ctx context.Context, spec TransferSpec, opts Options) (Summary, error) {
	return Direct(ctx, nil, jumpserver.Asset{Name: "test-asset", ID: "asset-1"}, spec, opts)
}

func (e *transferEnv) directDownload(ctx context.Context, spec TransferSpec, opts Options) (Summary, error) {
	return Direct(ctx, nil, jumpserver.Asset{Name: "test-asset", ID: "asset-1"}, spec, opts)
}

// waitFor polls cond until it is true or timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

// requireCommandWith returns the first recorded remote command containing all
// substrings, failing the test if none matches.
func requireCommandWith(t *testing.T, commands []string, substrings ...string) string {
	t.Helper()
	for _, cmd := range commands {
		ok := true
		for _, sub := range substrings {
			if !strings.Contains(cmd, sub) {
				ok = false
				break
			}
		}
		if ok {
			return cmd
		}
	}
	t.Fatalf("no remote command contains %q; commands: %q", substrings, commands)
	return ""
}

func countCommandsWith(commands []string, substrings ...string) int {
	n := 0
	for _, cmd := range commands {
		ok := true
		for _, sub := range substrings {
			if !strings.Contains(cmd, sub) {
				ok = false
				break
			}
		}
		if ok {
			n++
		}
	}
	return n
}
