//go:build windows

package authcache

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// checkOwner verifies that path is owned by the current user. Windows file
// ownership is stored in the security descriptor, not os.FileInfo.
func checkOwner(path string, _ os.FileInfo) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("cannot determine file owner: %w", err)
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
