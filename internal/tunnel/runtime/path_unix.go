//go:build linux || darwin

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// maxSocketPathLength returns the largest Unix socket path length accepted by
// the platform's sockaddr_un (excluding the trailing NUL): 103 bytes on macOS
// and 107 bytes on Linux.
func maxSocketPathLength() int {
	if runtime.GOOS == "darwin" {
		return 103
	}
	return 107
}

// runtimeDirDefault chooses the owner-only directory that holds tunnel
// sockets and locks. XDG_RUNTIME_DIR wins when set (it is validated as an
// owner-only directory); otherwise a per-uid directory under os.TempDir() is
// used. The directory name is stable so separate CLI invocations agree.
func runtimeDirDefault() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", fmt.Errorf("XDG_RUNTIME_DIR %q is not absolute", xdg)
		}
		if err := checkPrivateDir(xdg, true); err != nil {
			return "", fmt.Errorf("XDG_RUNTIME_DIR: %w", err)
		}
		return filepath.Join(xdg, "jms-tunnel"), nil
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("jms-tunnel-%d", os.Getuid())), nil
}

// runtimeDirPath resolves the runtime directory from an explicit override or
// the default location. When create is true the directory is created with
// owner-only permissions if missing. In both cases the final path must be a
// real directory owned by the current user with no group/other permissions.
func runtimeDirPath(override string, create bool) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		var err error
		dir, err = runtimeDirDefault()
		if err != nil {
			return "", err
		}
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("runtime directory %q is not absolute", dir)
	}
	dir = filepath.Clean(dir)
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create runtime directory: %w", err)
		}
	}
	if err := checkPrivateDir(dir, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("runtime directory: %w", err)
	}
	return dir, nil
}

// checkPrivateDir verifies that path is a real (non-symlink) directory owned
// by the current user with no group/other permission bits. When allowMissing
// is true a missing directory is accepted.
func checkPrivateDir(path string, allowMissing bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", path)
	}
	if err := checkOwnerOnly(info, path); err != nil {
		return err
	}
	return nil
}

// checkOwnerOnly requires the file to be owned by the current user and to
// have no group or other permission bits.
func checkOwnerOnly(info os.FileInfo, path string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine owner of %q", path)
	}
	if uid := os.Getuid(); int(st.Uid) != uid {
		return fmt.Errorf("%q is owned by uid %d, not current uid %d", path, st.Uid, uid)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%q has unsafe permissions %04o; must be owner-only", path, perm)
	}
	return nil
}

// socketPathFor returns the socket and lock paths for a target key. The
// socket name uses a 96-bit hash prefix ("t-" + 24 hex + ".sock") to stay
// inside the platform's Unix socket path limit even under a long macOS
// per-user temp directory; the daemon still compares the full target key
// during the handshake, so a hash-prefix collision is rejected rather than
// misrouted.
func socketPathFor(runtimeDir, targetKey string) (socketPath, lockPath string, err error) {
	short := targetKey
	if len(short) > 24 {
		short = short[:24]
	}
	socketPath = filepath.Join(runtimeDir, "t-"+short+".sock")
	lockPath = filepath.Join(runtimeDir, "t-"+short+".lock")
	if limit := maxSocketPathLength(); len(socketPath) > limit {
		return "", "", fmt.Errorf("tunnel socket path is %d bytes, exceeds the %d-byte limit; set a shorter XDG_RUNTIME_DIR or runtime directory", len(socketPath), limit)
	}
	return socketPath, lockPath, nil
}

// ownedSocketInfo validates that path is a socket owned by the current user
// with owner-only permissions. It returns the Lstat info so callers can
// compare inode identity.
func ownedSocketInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("%q is not a socket", path)
	}
	if err := checkOwnerOnly(info, path); err != nil {
		return nil, err
	}
	return info, nil
}

// fileIdentity captures dev+inode for a path so cleanup removes only the
// socket this owner created.
type fileIdentity struct {
	dev uint64
	ino uint64
}

// identityOf returns the dev+inode identity from Lstat info.
func identityOf(info os.FileInfo) (fileIdentity, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, errors.New("cannot determine file identity")
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, nil
}

// prepareStaleSocket removes a leftover socket at path only when it is a real
// socket owned by the current user with owner-only permissions. Anything else
// (a regular file, symlink, directory or a socket owned by someone else) is
// left untouched and reported as an error.
func prepareStaleSocket(path string) error {
	if _, err := ownedSocketInfo(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("refusing to remove stale socket %q: %w", path, err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	return nil
}

// removeOwnedSocket removes path only if it is still the socket identified by
// want (same device and inode, still owned by the current user with
// owner-only permissions). It never removes a replacement socket.
func removeOwnedSocket(path string, want fileIdentity) error {
	info, err := ownedSocketInfo(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	got, err := identityOf(info)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("socket %q was replaced by another file; not removing it", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// listOwnedSockets returns every valid owner-only socket file in dir. Other
// files (including locks and foreign entries) are ignored. A missing
// directory yields no sockets.
func listOwnedSockets(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	sockets := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "t-") || !strings.HasSuffix(name, ".sock") {
			continue
		}
		path := filepath.Join(dir, name)
		if _, err := ownedSocketInfo(path); err != nil {
			continue
		}
		sockets = append(sockets, path)
	}
	return sockets, nil
}

// endpointIdentity records the device/inode identity of the socket this owner
// created so cleanup removes only its own socket.
type endpointIdentity = fileIdentity

// bindLocalEndpoint removes only an owned stale socket, binds a fresh
// owner-only Unix socket and records its inode identity for cleanup.
func bindLocalEndpoint(path string) (net.Listener, endpointIdentity, error) {
	if err := prepareStaleSocket(path); err != nil {
		return nil, endpointIdentity{}, err
	}
	addr := &net.UnixAddr{Name: path, Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, endpointIdentity{}, fmt.Errorf("listen on tunnel socket: %w", err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return nil, endpointIdentity{}, fmt.Errorf("secure tunnel socket: %w", err)
	}
	info, err := ownedSocketInfo(path)
	if err != nil {
		_ = listener.Close()
		return nil, endpointIdentity{}, fmt.Errorf("verify tunnel socket: %w", err)
	}
	id, err := identityOf(info)
	if err != nil {
		_ = listener.Close()
		return nil, endpointIdentity{}, fmt.Errorf("identify tunnel socket: %w", err)
	}
	return listener, id, nil
}

// removeLocalEndpoint removes path only when it is still the socket this
// owner created.
func removeLocalEndpoint(path string, id endpointIdentity) error {
	return removeOwnedSocket(path, id)
}

// listLocalEndpoints returns every valid owner-only socket in dir.
func listLocalEndpoints(dir string) ([]string, error) {
	return listOwnedSockets(dir)
}

// dialLocalEndpoint connects to an owner's Unix socket and verifies that the
// peer is the same user. timeout, when positive, bounds only the local connect.
func dialLocalEndpoint(ctx context.Context, socketPath string, timeout time.Duration) (net.Conn, error) {
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
		}
		return nil, fmt.Errorf("%w: connect to tunnel owner: %v", ErrUnavailable, err)
	}
	conn, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("%w: unexpected socket type %T", ErrInternal, raw)
	}
	uid, err := peerUID(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: verify socket peer: %v", ErrUnavailable, err)
	}
	if int(uid) != os.Getuid() {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: socket peer uid %d is not current uid %d", ErrUnavailable, uid, os.Getuid())
	}
	return conn, nil
}

// verifyListenerPeer verifies that an accepted Unix-socket connection belongs
// to the current user before any protocol work. The socket directory and
// permissions already enforce this; SO_PEERCRED/LOCAL_PEERCRED is defense in
// depth.
func verifyListenerPeer(conn net.Conn) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("unexpected local connection type %T", conn)
	}
	uid, err := peerUID(unixConn)
	if err != nil {
		return err
	}
	if int(uid) != os.Getuid() {
		return fmt.Errorf("socket peer uid %d is not current uid %d", uid, os.Getuid())
	}
	return nil
}

// unreachableEndpointIsStopped preserves the Unix behavior of waiting for the
// owner to unlink its socket before Down reports the owner stopped.
func unreachableEndpointIsStopped() bool { return false }
