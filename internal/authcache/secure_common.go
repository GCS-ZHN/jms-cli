package authcache

import (
	"errors"
	"fmt"
)

// daclEntry is one access-control entry relevant to cache privacy. It is
// populated from the Windows DACL and kept platform-neutral so the allowlist
// decision can be tested on every host.
type daclEntry struct {
	allow bool
	sid   string
}

// daclAllowsOnlyCurrentUser verifies that every access-granting entry belongs
// to the current user, LocalSystem, or Builtin Administrators, and that the
// current user actually has an entry. Deny entries do not grant access and are
// ignored.
func daclAllowsOnlyCurrentUser(entries []daclEntry, userSID string) error {
	if userSID == "" {
		return errors.New("cannot determine current user SID")
	}
	allowed := map[string]struct{}{
		userSID:        {},
		"S-1-5-18":     {}, // NT AUTHORITY\SYSTEM
		"S-1-5-32-544": {}, // BUILTIN\Administrators
	}
	hasUser := false
	for _, entry := range entries {
		if !entry.allow {
			continue
		}
		if entry.sid == userSID {
			hasUser = true
		}
		if _, ok := allowed[entry.sid]; !ok {
			return fmt.Errorf("cache permissions grant access to unexpected principal %q", entry.sid)
		}
	}
	if !hasUser {
		return errors.New("cache permissions do not grant access to the current user")
	}
	return nil
}
