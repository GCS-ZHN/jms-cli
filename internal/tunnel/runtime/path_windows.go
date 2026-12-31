//go:build windows

package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// endpointIdentity records the named pipe this owner created so cleanup
// removes only its own endpoint descriptor file.
type endpointIdentity struct {
	pipeName string
}

// runtimeDirDefault chooses the owner-only directory under the user's
// LocalAppData that holds tunnel endpoint descriptors and locks. The directory
// is stable so separate CLI invocations agree.
func runtimeDirDefault() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate per-user LocalAppData: %w", err)
	}
	base = filepath.Clean(base)
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("per-user LocalAppData %q is not absolute", base)
	}
	if err := checkLocalFixedVolume(base); err != nil {
		return "", fmt.Errorf("per-user LocalAppData: %w", err)
	}
	return filepath.Join(base, "jms", "tunnel"), nil
}

// checkLocalFixedVolume rejects UNC/device paths and paths on mapped network,
// removable or other non-fixed volumes. Tunnel state and local control pipes
// must stay on a local fixed drive.
func checkLocalFixedVolume(path string) error {
	clean := filepath.Clean(path)
	if isUNCPath(clean) {
		return fmt.Errorf("%q must be a local path", clean)
	}
	volume := filepath.VolumeName(clean)
	if volume == "" {
		return fmt.Errorf("%q has no drive volume", clean)
	}
	root := volume + string(filepath.Separator)
	driveType := windows.GetDriveType(windows.StringToUTF16Ptr(root))
	if driveType != windows.DRIVE_FIXED {
		return fmt.Errorf("%q is not on a local fixed drive", clean)
	}
	return nil
}

// runtimeDirPath resolves the runtime directory from an explicit override or
// the default location. When create is true a missing directory is created
// with a protected owner-only DACL; an existing directory is verified without
// rewriting its DACL. In both cases the final path must be on a local fixed
// volume and be a real directory (no reparse point on any component) owned by
// the current user with a DACL that only allows the current user, SYSTEM and
// Administrators.
func runtimeDirPath(override string, create bool) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		var err error
		dir, err = runtimeDirDefault()
		if err != nil {
			return "", err
		}
	}
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("runtime directory %q is not absolute", dir)
	}
	if err := checkLocalFixedVolume(dir); err != nil {
		return "", fmt.Errorf("runtime directory: %w", err)
	}
	if create {
		if err := ensureRuntimeDir(dir); err != nil {
			return "", err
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

// ensureRuntimeDir creates dir when missing and verifies an existing directory
// without rewriting its security descriptor. Only a directory created by this
// call is hardened. The protected DACL is applied atomically when the
// directory is created, so a concurrent creator never observes a half-secured
// directory and an existing directory owned by someone else is never modified.
func ensureRuntimeDir(dir string) error {
	if err := checkNoReparseComponents(dir); err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return fmt.Errorf("create runtime directory: %w", err)
		}
		if err := checkNoReparseComponents(parent); err != nil {
			return err
		}
	}
	created, err := createPrivateDir(dir)
	if err != nil {
		return fmt.Errorf("create runtime directory: %w", err)
	}
	if created {
		// The security descriptor is applied at creation. Verify it; if a
		// platform detail differed, harden only the directory this call
		// created and verify again.
		if err := verifyPrivatePathSecurity(dir); err != nil {
			if secureErr := securePrivateDir(dir); secureErr != nil {
				return fmt.Errorf("secure runtime directory: %w", secureErr)
			}
		}
	}
	return nil
}

// createPrivateDir creates path with the protected owner-only DACL atomically.
// It reports created=false when path already exists (file or directory); the
// caller then verifies it without changing its security descriptor.
func createPrivateDir(path string) (created bool, err error) {
	userSID, err := currentUserSIDString()
	if err != nil {
		return false, err
	}
	sddl, err := privateFileSDDL(userSID, true)
	if err != nil {
		return false, err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return false, fmt.Errorf("build directory security descriptor: %w", err)
	}
	utf16Path, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	sa := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	createErr := windows.CreateDirectory(utf16Path, &sa)
	runtime.KeepAlive(sd)
	if createErr == nil {
		return true, nil
	}
	if errors.Is(createErr, windows.ERROR_ALREADY_EXISTS) || errors.Is(createErr, windows.ERROR_FILE_EXISTS) {
		return false, nil
	}
	// Fall back to a plain create only when the API did not create the
	// directory. The caller hardens a directory reported as created by this
	// call; this covers platforms/edge cases where CreateDirectory rejects the
	// supplied self-relative security descriptor, without ever rewriting an
	// existing directory's ACL.
	if mkErr := os.Mkdir(path, 0o700); mkErr != nil {
		if errors.Is(mkErr, os.ErrExist) {
			return false, nil
		}
		return false, createErr
	}
	return true, nil
}

// isReparseInfo reports whether info carries the Windows reparse-point
// attribute (symlinks, junctions, mount points and other reparsers).
func isReparseInfo(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return false
	}
	return data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// checkNoReparseComponents rejects any existing component of path that is a
// reparse point, so a junction cannot redirect tunnel state outside the user's
// real LocalAppData tree.
func checkNoReparseComponents(path string) error {
	clean := filepath.Clean(path)
	if err := checkLocalFixedVolume(clean); err != nil {
		return err
	}
	volume := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, volume)
	current := volume + string(filepath.Separator)
	for _, part := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(current))
		if err != nil {
			if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
				return nil
			}
			return fmt.Errorf("inspect %q: %w", current, err)
		}
		if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fmt.Errorf("%q is a reparse point; refusing to use it for tunnel state", current)
		}
	}
	return nil
}

// checkPrivateDir verifies that path is a real directory (not a reparse
// point), that no ancestor is a reparse point, and that its owner and DACL are
// owner-only.
func checkPrivateDir(path string, allowMissing bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || isReparseInfo(info) {
		return fmt.Errorf("%q is a reparse point", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", path)
	}
	if err := checkNoReparseComponents(filepath.Dir(path)); err != nil {
		return err
	}
	return verifyPrivatePathSecurity(path)
}

// currentUserSID returns a heap copy of the current process token's user SID.
func currentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read current user SID: %w", err)
	}
	if user == nil || user.User.Sid == nil {
		return nil, errors.New("current process token has no user SID")
	}
	sid, err := user.User.Sid.Copy()
	if err != nil {
		return nil, fmt.Errorf("copy current user SID: %w", err)
	}
	return sid, nil
}

// currentUserSIDString returns the current user's SID in SDDL/SID form.
func currentUserSIDString() (string, error) {
	sid, err := currentUserSID()
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}

// verifyAllowedOwner accepts the current user, Administrators or SYSTEM as
// the owner. Elevated processes may create objects owned by Administrators;
// access is still restricted by the protected DACL.
func verifyAllowedOwner(owner *windows.SID) error {
	if owner == nil {
		return errors.New("object has no owner")
	}
	want, err := currentUserSID()
	if err != nil {
		return err
	}
	if owner.Equals(want) {
		return nil
	}
	for _, sidType := range []windows.WELL_KNOWN_SID_TYPE{
		windows.WinBuiltinAdministratorsSid,
		windows.WinLocalSystemSid,
	} {
		wellKnown, werr := windows.CreateWellKnownSid(sidType)
		if werr == nil && owner.Equals(wellKnown) {
			return nil
		}
	}
	return errors.New("object is not owned by the current user, Administrators or SYSTEM")
}

// verifyPrivatePathSecurity checks the owner and DACL of an existing path. The
// path must already have been checked to be a real non-reparse object.
func verifyPrivatePathSecurity(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read security descriptor for %q: %w", path, err)
	}
	if sd == nil {
		return fmt.Errorf("%q has no security descriptor", path)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read owner of %q: %w", path, err)
	}
	if err := verifyAllowedOwner(owner); err != nil {
		return fmt.Errorf("%q: %w", path, err)
	}
	userSID, err := currentUserSIDString()
	if err != nil {
		return err
	}
	if err := validatePrivateDACL(sd.String(), userSID); err != nil {
		return fmt.Errorf("%q has an unsafe DACL: %w", path, err)
	}
	return nil
}

// securePrivateDir replaces the directory's DACL with a protected owner-only
// DACL and verifies the result.
func securePrivateDir(path string) error {
	userSID, err := currentUserSIDString()
	if err != nil {
		return err
	}
	sddl, err := privateFileSDDL(userSID, true)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("build directory security descriptor: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("extract directory DACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("set directory DACL: %w", err)
	}
	runtime.KeepAlive(sd)
	return verifyPrivatePathSecurity(path)
}

// securePrivateHandle replaces a file handle's DACL with a protected
// owner-only DACL and verifies owner and DACL through the same handle, so a
// path replacement cannot race the checks.
func securePrivateHandle(handle windows.Handle, directory bool) error {
	userSID, err := currentUserSIDString()
	if err != nil {
		return err
	}
	sddl, err := privateFileSDDL(userSID, directory)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("build object security descriptor: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("extract object DACL: %w", err)
	}
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("set object DACL: %w", err)
	}
	runtime.KeepAlive(sd)
	return verifyPrivateHandleSecurity(handle)
}

// verifyPrivateHandleSecurity checks the owner and DACL of an already-open
// object through its handle. It works after a file has been unlinked from its
// directory and cannot be redirected by a path replacement.
func verifyPrivateHandleSecurity(handle windows.Handle) error {
	userSID, err := currentUserSIDString()
	if err != nil {
		return err
	}
	got, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("verify object security: %w", err)
	}
	if got == nil {
		return errors.New("object has no security descriptor")
	}
	owner, _, err := got.Owner()
	if err != nil {
		return fmt.Errorf("read object owner: %w", err)
	}
	if err := verifyAllowedOwner(owner); err != nil {
		return err
	}
	if err := validatePrivateDACL(got.String(), userSID); err != nil {
		return fmt.Errorf("object has an unsafe DACL: %w", err)
	}
	return nil
}

// socketPathFor returns the endpoint descriptor file and lock file for a
// target key. The full target key is used because Windows named pipes and
// files do not share the short Unix socket path limit.
func socketPathFor(runtimeDir, targetKey string) (endpointPath, lockPath string, err error) {
	runtimeDir = filepath.Clean(runtimeDir)
	if !filepath.IsAbs(runtimeDir) {
		return "", "", fmt.Errorf("runtime directory %q is not absolute", runtimeDir)
	}
	if err := checkLocalFixedVolume(runtimeDir); err != nil {
		return "", "", fmt.Errorf("runtime directory: %w", err)
	}
	endpointName, lockName, err := windowsEndpointNames(targetKey)
	if err != nil {
		return "", "", err
	}
	endpointPath = filepath.Join(runtimeDir, endpointName)
	lockPath = filepath.Join(runtimeDir, lockName)
	if len(endpointPath) > 240 || len(lockPath) > 240 {
		return "", "", fmt.Errorf("tunnel endpoint path is too long; use a shorter runtime directory")
	}
	return endpointPath, lockPath, nil
}

// openEndpointFileHandle opens a descriptor file for reading with full
// sharing, including delete. A reader must never block the daemon's shutdown
// unlink (or a concurrent stale cleanup) with a sharing violation.
func openEndpointFileHandle(path string) (windows.Handle, error) {
	utf16Path, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(utf16Path,
		windows.GENERIC_READ|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return 0, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		}
		return 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return handle, nil
}

// inspectEndpointHandle rejects reparse points and directories and returns the
// file information for an open endpoint descriptor.
func inspectEndpointHandle(handle windows.Handle, path string) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return info, fmt.Errorf("inspect tunnel endpoint %q: %w", path, err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return info, fmt.Errorf("%q is not a regular file", path)
	}
	return info, nil
}

// readEndpointFile reads and validates an owner-only endpoint descriptor file
// and returns the named pipe it names. It holds the file open with delete
// sharing and verifies owner/DACL through the handle, so a concurrent shutdown
// unlink cannot turn a status/down probe into a sharing violation and a path
// replacement cannot redirect the check.
func readEndpointFile(path string) (string, error) {
	handle, err := openEndpointFileHandle(path)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	info, err := inspectEndpointHandle(handle, path)
	if err != nil {
		return "", err
	}
	size := uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow)
	if size > 256 {
		return "", fmt.Errorf("%q is too large to be a tunnel endpoint", path)
	}
	if err := verifyPrivateHandleSecurity(handle); err != nil {
		return "", fmt.Errorf("%q: %w", path, err)
	}
	buf := make([]byte, 257)
	var n uint32
	if err := windows.ReadFile(handle, buf, &n, nil); err != nil {
		if !errors.Is(err, windows.ERROR_HANDLE_EOF) {
			return "", fmt.Errorf("read tunnel endpoint %q: %w", path, err)
		}
		n = 0
	}
	if n > 256 {
		return "", fmt.Errorf("%q is too large to be a tunnel endpoint", path)
	}
	name := strings.TrimSpace(string(buf[:n]))
	if err := validateTunnelPipeName(name); err != nil {
		return "", fmt.Errorf("%q: %w", path, err)
	}
	return name, nil
}

// validateRemovableEndpoint verifies that path is a safe stale endpoint file
// we may unlink even when its content is invalid: a regular, non-reparse file
// with the exact t-<64 hex>.pipe shape and an owner-only owner/DACL (current
// user, SYSTEM or Administrators). Foreign names, links, directories and files
// with unsafe security are refused.
func validateRemovableEndpoint(path string) error {
	if _, err := endpointTargetKeyFromName(filepath.Base(path)); err != nil {
		return err
	}
	handle, err := openEndpointFileHandle(path)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	if _, err := inspectEndpointHandle(handle, path); err != nil {
		return err
	}
	return verifyPrivateHandleSecurity(handle)
}

// removeEndpointFile removes path with bounded retries for transient Windows
// sharing violations. Endpoint readers use delete sharing, but antivirus,
// indexing or a stale handle from another client can still hold the file for a
// moment; retrying avoids leaving a descriptor behind and making Down time out.
func removeEndpointFile(path string) error {
	const maxAttempts = 10
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		lastErr = err
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return lastErr
}

// prepareStaleEndpoint removes a leftover endpoint descriptor. A file with the
// endpoint name shape that is a regular, non-reparse, owner-only file is safe
// to remove even when its content is empty, truncated or malformed (a crash
// may leave such a descriptor); anything else (foreign name, link, directory,
// unsafe ACL) is left untouched and reported as an error.
func prepareStaleEndpoint(path string) error {
	if err := validateRemovableEndpoint(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("refusing to remove stale endpoint %q: %w", path, err)
	}
	if err := removeEndpointFile(path); err != nil {
		return fmt.Errorf("remove stale endpoint: %w", err)
	}
	return nil
}

// writeEndpointFile creates the endpoint descriptor with a protected
// owner-only DACL. CREATE_NEW plus the reparse-point check prevents following
// or truncating an existing file.
func writeEndpointFile(path, pipeName string) (err error) {
	utf16Path, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("create tunnel endpoint file: %w", err)
	}
	handle, err := windows.CreateFile(utf16Path,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.WRITE_DAC|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("create tunnel endpoint file: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return fmt.Errorf("inspect tunnel endpoint file: %w", err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return errors.New("tunnel endpoint path is not a regular file")
	}
	if err := securePrivateHandle(handle, false); err != nil {
		return err
	}
	data := []byte(pipeName + "\n")
	var written uint32
	if err := windows.WriteFile(handle, data, &written, nil); err != nil {
		return fmt.Errorf("write tunnel endpoint file: %w", err)
	}
	if int(written) != len(data) {
		return io.ErrShortWrite
	}
	closeErr := windows.CloseHandle(handle)
	closed = true
	if closeErr != nil {
		return fmt.Errorf("close tunnel endpoint file: %w", closeErr)
	}
	return nil
}

// privatePipeSDDLFromCurrentUser returns the owner-only DACL SDDL for a named
// pipe. WINIO accepts SDDL directly in PipeConfig.SecurityDescriptor.
func privatePipeSDDLFromCurrentUser() (string, error) {
	userSID, err := currentUserSIDString()
	if err != nil {
		return "", err
	}
	return privatePipeSDDL(userSID)
}

// bindLocalEndpoint removes only an owned stale endpoint, creates a fresh
// owner-only named-pipe listener with an unpredictable name and writes the
// endpoint descriptor clients use to find it.
func bindLocalEndpoint(endpointPath string) (net.Listener, endpointIdentity, error) {
	if _, err := endpointTargetKeyFromName(filepath.Base(endpointPath)); err != nil {
		return nil, endpointIdentity{}, err
	}
	if err := prepareStaleEndpoint(endpointPath); err != nil {
		return nil, endpointIdentity{}, err
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, endpointIdentity{}, fmt.Errorf("generate tunnel pipe name: %w", err)
	}
	pipeName, err := tunnelPipeName(nonce)
	if err != nil {
		return nil, endpointIdentity{}, err
	}
	sddl, err := privatePipeSDDLFromCurrentUser()
	if err != nil {
		return nil, endpointIdentity{}, err
	}
	listener, err := winio.ListenPipe(pipeName, &winio.PipeConfig{SecurityDescriptor: sddl})
	if err != nil {
		return nil, endpointIdentity{}, fmt.Errorf("listen on tunnel pipe: %w", err)
	}
	if err := writeEndpointFile(endpointPath, pipeName); err != nil {
		_ = listener.Close()
		return nil, endpointIdentity{}, err
	}
	return listener, endpointIdentity{pipeName: pipeName}, nil
}

// removeLocalEndpoint removes path only if it still names the pipe this owner
// created. It never removes a replacement endpoint.
func removeLocalEndpoint(path string, id endpointIdentity) error {
	if id.pipeName == "" {
		return nil
	}
	name, err := readEndpointFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if name != id.pipeName {
		return fmt.Errorf("tunnel endpoint %q was replaced by another file; not removing it", path)
	}
	return removeEndpointFile(path)
}

// listLocalEndpoints returns every valid owner-only tunnel endpoint in dir.
// Other files (including locks and foreign entries) are ignored. A missing
// directory yields no endpoints.
func listLocalEndpoints(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	endpoints := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "t-") || !strings.HasSuffix(name, ".pipe") {
			continue
		}
		if _, err := endpointTargetKeyFromName(name); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		if _, err := readEndpointFile(path); err != nil {
			continue
		}
		endpoints = append(endpoints, path)
	}
	return endpoints, nil
}

// dialLocalEndpoint reads the endpoint descriptor, connects to the owner's
// named pipe and verifies that the pipe server runs as the current user.
// timeout, when positive, bounds only the local connect.
func dialLocalEndpoint(ctx context.Context, endpointPath string, timeout time.Duration) (net.Conn, error) {
	pipeName, err := readEndpointFile(endpointPath)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
		}
		return nil, fmt.Errorf("%w: read tunnel endpoint: %v", ErrUnavailable, err)
	}
	dialCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		dialCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	conn, err := winio.DialPipeContext(dialCtx, pipeName)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
		}
		return nil, fmt.Errorf("%w: connect to tunnel owner: %v", ErrUnavailable, err)
	}
	if err := verifyPipeServer(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: verify pipe server: %v", ErrUnavailable, err)
	}
	return conn, nil
}

// pipeHandle extracts the Win32 handle from a go-winio pipe connection. The
// concrete connection promotes Fd from its embedded handle wrapper; the
// assertion is kept explicit so a non-pipe connection is rejected.
func pipeHandle(conn net.Conn) (windows.Handle, error) {
	fdConn, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, fmt.Errorf("connection type %T does not expose a Windows handle", conn)
	}
	return windows.Handle(fdConn.Fd()), nil
}

// verifySameUserProcess checks that pid is a live process whose user SID
// equals the current process user SID.
func verifySameUserProcess(pid uint32) error {
	if pid == 0 {
		return errors.New("named-pipe peer has pid 0")
	}
	want, err := currentUserSID()
	if err != nil {
		return err
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("open peer process %d: %w", pid, err)
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return fmt.Errorf("open peer process %d token: %w", pid, err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("read peer process %d user: %w", pid, err)
	}
	if user == nil || user.User.Sid == nil || !user.User.Sid.Equals(want) {
		return fmt.Errorf("named-pipe peer process %d belongs to a different user", pid)
	}
	return nil
}

// verifyListenerPeer verifies that an accepted named-pipe client belongs to
// the current user before any protocol work. The pipe DACL already restricts
// connections to the current user, SYSTEM and Administrators; the SID check
// rejects an administrator running as a different user.
func verifyListenerPeer(conn net.Conn) error {
	handle, err := pipeHandle(conn)
	if err != nil {
		return err
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(handle, &pid); err != nil {
		return fmt.Errorf("read named-pipe client pid: %w", err)
	}
	return verifySameUserProcess(pid)
}

// verifyPipeServer verifies that the named-pipe server belongs to the current
// user.
func verifyPipeServer(conn net.Conn) error {
	handle, err := pipeHandle(conn)
	if err != nil {
		return err
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(handle, &pid); err != nil {
		return fmt.Errorf("read named-pipe server pid: %w", err)
	}
	return verifySameUserProcess(pid)
}

// verifyNamedPipeServerPID verifies both the server user and, when wantPID is
// positive, the exact server process (used for the readiness channel, whose
// server is the waiting parent CLI).
func verifyNamedPipeServerPID(conn net.Conn, wantPID int) error {
	handle, err := pipeHandle(conn)
	if err != nil {
		return err
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(handle, &pid); err != nil {
		return fmt.Errorf("read named-pipe server pid: %w", err)
	}
	if wantPID > 0 && int(pid) != wantPID {
		return fmt.Errorf("named-pipe server pid %d is not expected pid %d", pid, wantPID)
	}
	return verifySameUserProcess(pid)
}

// unreachableEndpointIsStopped reports that a down-acknowledged Windows owner
// whose named pipe no longer accepts connections has stopped, even if its
// descriptor file is still being unlinked or was left stale by a crash. The
// listener disappears with the process, so an unreachable pipe cannot be a
// live owner; the next Start removes any stale descriptor.
func unreachableEndpointIsStopped() bool { return true }
