//go:build linux || darwin

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
)

// daemonOptions carries the daemon entry's dependencies. Production uses
// RunDaemon; tests may inject an opener factory and pipes.
type daemonOptions struct {
	newOpener OpenerFactory
	stdin     io.Reader
	readiness io.Writer
	// ownBuild is the identity compiled into this executable. Production
	// RunDaemon always sets it; tests that inject synthetic builds leave it
	// nil. When set, startup configuration must agree with the executable
	// rather than merely reporting the build identity supplied by its parent.
	ownBuild *buildinfo.Info
}

// RunDaemon runs the hidden tunnel daemon command. The CLI must call it when
// it is invoked with exactly one argument, HiddenDaemonCommand
// ("__tunnel-daemon"), and must not parse flags or print to the inherited
// readiness descriptor.
//
// RunDaemon reads one [StartupConfig] JSON object from stdin to EOF (the
// secret-bearing handoff), writes exactly one [Readiness] JSON line to fd 3
// ([ReadinessFD]) and closes fd 3, then serves until the idle timeout, an
// explicit down request, or SIGINT/SIGTERM. It returns nil after a graceful
// shutdown and an error (with a non-secret message) on startup failure. It
// never writes secrets to argv, the environment, files or logs.
func RunDaemon(version string) error {
	fd := os.NewFile(ReadinessFD, "readiness")
	if fd == nil {
		return fmt.Errorf("%w: readiness descriptor %d is unavailable", ErrStartup, ReadinessFD)
	}
	own := buildinfo.Current(version)
	if err := own.Validate(); err != nil {
		return fmt.Errorf("%w: daemon build identity: %v", ErrStartup, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDaemon(ctx, daemonOptions{
		newOpener: newSSHOpener,
		stdin:     os.Stdin,
		readiness: fd,
		ownBuild:  &own,
	})
}

// runDaemon implements RunDaemon with injectable dependencies.
func runDaemon(ctx context.Context, opts daemonOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.newOpener == nil {
		return fmt.Errorf("%w: no opener factory configured", ErrStartup)
	}
	if opts.stdin == nil {
		opts.stdin = os.Stdin
	}

	var readyOnce bool
	writeReady := func(r Readiness) error {
		if readyOnce {
			return nil
		}
		readyOnce = true
		return writeReadiness(opts.readiness, r)
	}
	fail := func(err error) error {
		if !isClassified(err) {
			err = fmt.Errorf("%w: %v", ErrStartup, err)
		}
		code, message := codeForError(err)
		_ = writeReady(Readiness{OK: false, Code: code, Error: message})
		return err
	}

	// 1. Read and validate the secret-bearing startup configuration.
	cfg, err := readStartupConfig(opts.stdin)
	if err != nil {
		return fail(fmt.Errorf("startup configuration: %w", err))
	}
	if err := cfg.validate(); err != nil {
		return fail(err)
	}
	if opts.ownBuild != nil {
		own := *opts.ownBuild
		if err := own.Validate(); err != nil {
			return fail(fmt.Errorf("%w: daemon build identity: %v", ErrIncompatible, err))
		}
		if !own.Equal(cfg.BuildInfo) {
			return fail(fmt.Errorf("%w: this daemon is build %s but startup requested %s", ErrIncompatible, own, cfg.BuildInfo))
		}
		if !own.Equal(cfg.Helper.BuildInfo) || cfg.Helper.Protocol != rpc.ProtocolVersion {
			return fail(fmt.Errorf("%w: helper expectation does not match this daemon build/protocol", ErrIncompatible))
		}
	}
	target := cfg.Target.normalize()
	if target.Server.BaseURL == "" {
		target.Server.BaseURL = normalizeBaseURL(cfg.Session.BaseURL)
	}
	cfg.Target = target
	if normalizeBaseURL(cfg.Session.BaseURL) != target.Server.BaseURL {
		return fail(fmt.Errorf("%w: target server URL does not match the session URL", ErrIdentityChanged))
	}
	idleTimeout := cfg.IdleTimeout
	if cfg.DisableIdle {
		idleTimeout = 0
	} else if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}

	// 2. Prepare the owner-only runtime directory and per-target lock.
	dir, err := runtimeDirPath(cfg.RuntimeDir, true)
	if err != nil {
		return fail(err)
	}
	targetKey := target.key()
	socketPath, lockPath, err := socketPathFor(dir, targetKey)
	if err != nil {
		return fail(err)
	}
	lock, err := acquireTargetLock(lockPath)
	if err != nil {
		return fail(err)
	}

	// 3. Restore the authenticated session in memory without logging in. Drop
	// the startup copy of the credentials as soon as they are restored.
	session, err := jumpserver.RestoreSession(cfg.Session)
	cfg.Session = jumpserver.SessionState{}
	if err != nil {
		_ = lock.Close()
		return fail(fmt.Errorf("restore session: %w", err))
	}

	// 4. Build the asset-side opener.
	opener, err := opts.newOpener(session, target, cfg.Helper, cfg.BuildInfo)
	if err != nil {
		_ = lock.Close()
		return fail(fmt.Errorf("create asset opener: %w", err))
	}

	runCtx, runCancel := context.WithCancel(ctx)
	d := &daemon{
		ctx:          runCtx,
		cancel:       runCancel,
		cfg:          cfg,
		target:       target,
		targetKey:    targetKey,
		buildInfo:    cfg.BuildInfo,
		session:      session,
		opener:       opener,
		socketPath:   socketPath,
		lockPath:     lockPath,
		lock:         lock,
		pid:          os.Getpid(),
		idleTimeout:  idleTimeout,
		idleDisabled: cfg.DisableIdle,
		activityCh:   make(chan struct{}, 1),
		shutdownCh:   make(chan struct{}),
		conns:        make(map[*serverConn]struct{}),
	}
	d.forwards = newForwardManager(d)

	cleanup := func() {
		runCancel()
		if d.listener != nil {
			_ = d.listener.Close()
			d.listener = nil
		}
		if d.opener != nil {
			_ = d.opener.Close()
			d.opener = nil
		}
		if d.socketID != (fileIdentity{}) {
			_ = removeOwnedSocket(d.socketPath, d.socketID)
			d.socketID = fileIdentity{}
		}
		if d.lock != nil {
			_ = d.lock.Close()
			d.lock = nil
		}
	}

	// 5. Revalidate the bound asset through the restored session and establish
	// the SSH/helper link before reporting readiness. Setup may retry
	// connection/auth at the transport layer with fresh one-use tokens, but
	// never after readiness.
	revalCtx, cancelReval := context.WithTimeout(ctx, revalidateTimeout)
	asset, err := d.revalidate(revalCtx)
	cancelReval()
	if err != nil {
		cleanup()
		return fail(err)
	}
	if _, err := d.ensureLink(ctx, asset); err != nil {
		cleanup()
		return fail(err)
	}

	// 6. Bind the owner-only Unix socket, then start accepting clients.
	if err := d.bindSocket(); err != nil {
		cleanup()
		return fail(err)
	}
	d.startedAt = time.Now()
	d.startMono = d.startedAt
	d.lastActivity = d.startedAt

	d.acceptWG.Add(1)
	go func() {
		defer d.acceptWG.Done()
		d.acceptLoop()
	}()
	go d.idleLoop()

	// 7. Readiness is written only after the socket is listening and the
	// asset link is ready.
	if err := writeReadiness(opts.readiness, Readiness{
		OK:              true,
		ProtocolVersion: ProtocolVersion,
		BuildInfo:       d.buildInfo,
		Target:          d.target,
		PID:             d.pid,
	}); err != nil {
		d.requestShutdown("readiness")
		<-d.shutdownCh
		d.shutdown()
		return fmt.Errorf("%w: report readiness: %v", ErrStartup, err)
	}

	// 8. Serve until down, idle timeout or signal.
	select {
	case <-d.shutdownCh:
	case <-ctx.Done():
		d.requestShutdown("signal")
		<-d.shutdownCh
	}
	d.shutdown()
	return nil
}

// readStartupConfig reads one bounded JSON StartupConfig from r.
func readStartupConfig(r io.Reader) (StartupConfig, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxStartupConfigSize+1))
	if err != nil {
		return StartupConfig{}, fmt.Errorf("read configuration: %w", err)
	}
	if len(data) == 0 {
		return StartupConfig{}, errors.New("empty configuration")
	}
	if len(data) > maxStartupConfigSize {
		return StartupConfig{}, fmt.Errorf("configuration exceeds %d bytes", maxStartupConfigSize)
	}
	var cfg StartupConfig
	err = json.Unmarshal(data, &cfg)
	// Drop the secret-bearing read buffer; the decoded fields stay in memory
	// only as long as needed for handoff.
	for i := range data {
		data[i] = 0
	}
	if err != nil {
		return StartupConfig{}, errors.New("configuration is not valid JSON")
	}
	return cfg, nil
}

// writeReadiness writes one readiness JSON line and closes the writer when it
// is a Closer (the inherited fd). It never includes secrets.
func writeReadiness(w io.Writer, r Readiness) error {
	if w == nil {
		return errors.New("readiness writer is unavailable")
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	_, werr := w.Write(line)
	if closer, ok := w.(io.Closer); ok {
		if cerr := closer.Close(); werr == nil && cerr != nil {
			werr = cerr
		}
	}
	if werr != nil {
		return fmt.Errorf("write readiness: %w", werr)
	}
	return nil
}

// isClassified reports whether err already wraps one of the exported sentinel
// errors, so startup failures keep their classification.
func isClassified(err error) bool {
	for _, sentinel := range []error{
		ErrIncompatible, ErrNotFound, ErrAmbiguous, ErrUnavailable, ErrAuthExpired,
		ErrIdentityChanged, ErrAssetNotFound, ErrCancelled, ErrClosed, ErrHelper,
		ErrProtocol, ErrStartup, ErrUnsupported, ErrOwnerExists, ErrInternal,
	} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// bindSocket removes only an owned stale socket, binds a fresh owner-only
// Unix socket and records its inode identity for cleanup.
func (d *daemon) bindSocket() error {
	if err := prepareStaleSocket(d.socketPath); err != nil {
		return err
	}
	addr := &net.UnixAddr{Name: d.socketPath, Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return fmt.Errorf("listen on tunnel socket: %w", err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(d.socketPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(d.socketPath)
		return fmt.Errorf("secure tunnel socket: %w", err)
	}
	info, err := ownedSocketInfo(d.socketPath)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("verify tunnel socket: %w", err)
	}
	id, err := identityOf(info)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("identify tunnel socket: %w", err)
	}
	d.listener = listener
	d.socketID = id
	return nil
}

// shutdown stops accepting clients, aborts active operations, closes the asset
// link/helper, waits a bounded time for handlers, removes only this owner's
// socket and releases the per-target lock.
func (d *daemon) shutdown() {
	d.shutdownOnce.Do(func() {
		d.mu.Lock()
		d.shuttingDown = true
		d.mu.Unlock()
		if d.cancel != nil {
			d.cancel()
		}
		d.requestShutdown("shutdown")
		if d.forwards != nil {
			d.forwards.closeAll()
		}

		if d.listener != nil {
			_ = d.listener.Close()
		}
		d.acceptWG.Wait()

		// Signal active operation connections first so clients get a
		// classified shutdown error when possible.
		d.connsMu.Lock()
		conns := make([]*serverConn, 0, len(d.conns))
		for sc := range d.conns {
			conns = append(conns, sc)
		}
		d.connsMu.Unlock()
		for _, sc := range conns {
			sc.shutdown()
		}

		// Close the SSH transport and helper to stop asset-side processes.
		if d.opener != nil {
			_ = d.opener.Close()
		}

		done := make(chan struct{})
		go func() {
			if d.forwards != nil {
				d.forwards.wait()
			}
			d.handlersWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(DefaultCancelGrace):
		}

		if d.socketID != (fileIdentity{}) {
			_ = removeOwnedSocket(d.socketPath, d.socketID)
			d.socketID = fileIdentity{}
		}
		if d.lock != nil {
			_ = d.lock.Close()
			d.lock = nil
		}
	})
}
