package transport

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// Backend capability metadata. Capabilities describe what a backend can do;
// the Terminal and InteractiveTerminal interfaces define the callable API.
type Capability string

const (
	CapabilityExec        Capability = "exec"
	CapabilityInteractive Capability = "interactive"
	CapabilityDisplay     Capability = "display"
)

// Backend errors.
var (
	ErrUnknownBackend = errors.New("transport: unknown backend")
	ErrNoBackends     = errors.New("transport: no backend available")
)

// OpenFunc establishes a ready terminal for one resolved asset. Connection
// setup must finish before it returns; callers perform AUTO fallback only on
// setup errors, never on errors from a subsequent Execute or Interactive call.
type OpenFunc func(ctx context.Context, session jumpserver.Session, asset jumpserver.Asset) (Terminal, error)

type backendEntry struct {
	open OpenFunc
	caps map[Capability]struct{}
}

// Registry is an isolated backend registry. The package-level functions use a
// process-wide default; tests can build their own with NewRegistry.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]backendEntry
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]backendEntry)}
}

var defaultRegistry = NewRegistry()

// autoSequence is the fixed AUTO order. It is intentionally explicit, not
// sorted, so SSH stays preferred and WS is the fallback.
var autoSequence = []string{"ssh", "ws"}

// RegisterBackend registers a factory in the process-wide registry. Duplicate
// or empty names are errors.
func RegisterBackend(name string, open OpenFunc, capabilities ...Capability) error {
	return defaultRegistry.Register(name, open, capabilities...)
}

// Register adds a backend factory. A backend can be registered once; repeated
// init() execution cannot silently replace it.
func (r *Registry) Register(name string, open OpenFunc, capabilities ...Capability) error {
	if name == "" {
		return errors.New("transport: backend name must not be empty")
	}
	if open == nil {
		return fmt.Errorf("transport: backend %q has a nil open function", name)
	}
	caps := make(map[Capability]struct{}, len(capabilities))
	for _, capability := range capabilities {
		caps[capability] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.entries[name]; exists {
		return fmt.Errorf("transport: backend %q is already registered", name)
	}
	r.entries[name] = backendEntry{open: open, caps: caps}
	return nil
}

// OpenBackend opens a terminal by name or uses AUTO order when name is
// "auto". AUTO tries only connection setup of each registered backend in
// order and falls back on setup errors. Unknown explicit names fail without
// trying another backend.
func OpenBackend(ctx context.Context, name string, session jumpserver.Session, asset jumpserver.Asset) (Terminal, error) {
	return defaultRegistry.Open(ctx, name, session, asset)
}

// Open opens a terminal from this registry. See OpenBackend for the name and
// fallback semantics.
func (r *Registry) Open(ctx context.Context, name string, session jumpserver.Session, asset jumpserver.Asset) (Terminal, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if name != "auto" {
		entry, ok := r.lookup(name)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownBackend, name)
		}
		return entry.open(ctx, session, asset)
	}

	var failures []error
	for _, candidate := range autoSequence {
		entry, ok := r.lookup(candidate)
		if !ok {
			continue
		}
		term, err := entry.open(ctx, session, asset)
		if err == nil {
			return term, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", candidate, err))
		if ctx.Err() != nil {
			// Once the caller canceled, trying another backend cannot help.
			break
		}
	}
	if len(failures) == 0 {
		return nil, ErrNoBackends
	}
	return nil, fmt.Errorf("transport: all AUTO backends failed: %w", errors.Join(failures...))
}

func (r *Registry) lookup(name string) (backendEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[name]
	return entry, ok
}

// ListBackends returns registered names in sorted order.
func ListBackends() []string { return defaultRegistry.List() }

// List returns registered names in sorted order.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.entries))
	for name := range r.entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// BackendCapabilities returns the capability metadata registered for name.
// Unknown names return nil.
func BackendCapabilities(name string) []Capability {
	return defaultRegistry.Capabilities(name)
}

// Capabilities returns the capability metadata registered for name.
func (r *Registry) Capabilities(name string) []Capability {
	entry, ok := r.lookup(name)
	if !ok {
		return nil
	}
	caps := make([]Capability, 0, len(entry.caps))
	for capability := range entry.caps {
		caps = append(caps, capability)
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i] < caps[j] })
	return caps
}
