//go:build windows

package authcache

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// checkOwner verifies that path is owned by the current user. Windows file
// ownership is stored in the security descriptor, not os.FileInfo.
func checkOwner(path string, _ os.FileInfo) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("cannot determine file owner: %w", err)
	}
	if sd == nil {
		return errors.New("cannot determine file owner: no security descriptor")
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("cannot determine file owner: %w", err)
	}
	if owner == nil {
		return errors.New("cannot determine file owner")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("cannot determine current user: %w", err)
	}
	if !windows.EqualSid(owner, user.User.Sid) {
		return errors.New("cache state belongs to another user")
	}
	return nil
}

// rejectReparsePoint rejects symlinks, junctions, and other reparse points. A
// reparse point can redirect cache access to state outside the checked
// directory, so it is never accepted.
func rejectReparsePoint(path string, info os.FileInfo) error {
	if info != nil && info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("cache state is a symlink or reparse point")
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("cannot inspect reparse point: %w", err)
	}
	attrs, err := windows.GetFileAttributes(name)
	if err != nil {
		return fmt.Errorf("cannot inspect reparse point: %w", err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("cache state is a reparse point")
	}
	return nil
}

// securePrivatePath replaces path's DACL with an owner-only protected DACL
// and verifies the result. SYSTEM and Administrators retain access, matching
// the Windows security model; no other user or group is granted access.
func securePrivatePath(path string, isDir bool) error {
	userSID, err := currentUserSID()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(privateDACL(userSID, isDir))
	if err != nil {
		return fmt.Errorf("cannot build cache permissions: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("cannot build cache permissions: %w", err)
	}
	if dacl == nil {
		return errors.New("cannot build cache permissions: empty DACL")
	}
	if err := windows.SetNamedSecurityInfo(
		path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	); err != nil {
		return fmt.Errorf("cannot restrict cache permissions: %w", err)
	}
	return verifyPrivatePath(path, userSID)
}

// verifyPrivatePath reads path's DACL and confirms that only the current
// user, LocalSystem, and Builtin Administrators are granted access.
func verifyPrivatePath(path, userSID string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("cannot read cache permissions: %w", err)
	}
	if sd == nil {
		return errors.New("cache has no security descriptor")
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("cannot read cache permissions: %w", err)
	}
	if dacl == nil {
		return errors.New("cache permissions are missing")
	}
	entries := make([]daclEntry, 0, int(dacl.AceCount))
	for i := 0; i < int(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return fmt.Errorf("cannot read cache permissions entry: %w", err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		switch ace.Header.AceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			entries = append(entries, daclEntry{allow: true, sid: sid})
		case windows.ACCESS_DENIED_ACE_TYPE:
			entries = append(entries, daclEntry{allow: false, sid: sid})
		default:
			return fmt.Errorf("cache permissions contain unsupported entry type %d", ace.Header.AceType)
		}
	}
	return daclAllowsOnlyCurrentUser(entries, userSID)
}

func currentUserSID() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("cannot determine current user: %w", err)
	}
	if user == nil || user.User.Sid == nil {
		return "", errors.New("cannot determine current user")
	}
	sid := user.User.Sid.String()
	if sid == "" {
		return "", errors.New("cannot format current user SID")
	}
	return sid, nil
}

// privateDACL returns the SDDL for a protected DACL that grants full file
// access only to LocalSystem, Builtin Administrators, and the current user.
// Directories propagate the entries to child objects.
func privateDACL(userSID string, isDir bool) string {
	flags := ""
	if isDir {
		flags = "OICI"
	}
	return "D:P" +
		"(A;" + flags + ";FA;;;SY)" +
		"(A;" + flags + ";FA;;;BA)" +
		"(A;" + flags + ";FA;;;" + userSID + ")"
}
