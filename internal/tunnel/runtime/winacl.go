package runtime

import (
	"errors"
	"fmt"
	"strings"
)

// Windows SDDL helpers. These are platform-independent so the parsing and
// policy checks can be unit tested on any host; the Windows endpoint code
// supplies the SDDL read from the object's security descriptor.

// sddlACE is one access-control entry parsed from an SDDL DACL.
type sddlACE struct {
	Type    string
	Flags   string
	Rights  string
	Trustee string
}

// validSIDString reports whether sid is a well-formed SID string such as
// "S-1-5-21-1234-5678-9012-1001". Well-known aliases are not accepted here
// because callers use this for real account SIDs.
func validSIDString(sid string) bool {
	if len(sid) < 4 || sid[0] != 'S' || sid[1] != '-' {
		return false
	}
	parts := strings.Split(sid[2:], "-")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 10 {
			return false
		}
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// privatePipeSDDL returns the SDDL for an owner-only named pipe: protected DACL
// granting full access only to SYSTEM, Administrators and the current user.
func privatePipeSDDL(userSID string) (string, error) {
	if !validSIDString(userSID) {
		return "", fmt.Errorf("invalid user SID %q for pipe security", userSID)
	}
	return "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;" + userSID + ")", nil
}

// privateFileSDDL returns the SDDL for an owner-only file or directory. A
// directory uses OICI flags so children inherit the same protected DACL.
func privateFileSDDL(userSID string, directory bool) (string, error) {
	if !validSIDString(userSID) {
		return "", fmt.Errorf("invalid user SID %q for file security", userSID)
	}
	flags := ""
	if directory {
		flags = "OICI"
	}
	return "D:P(A;" + flags + ";FA;;;SY)(A;" + flags + ";FA;;;BA)(A;" + flags + ";FA;;;" + userSID + ")", nil
}

// parseSDDLDACL extracts the ACEs of the DACL section of an SDDL string. It
// stops at the next top-level section (for example an SACL "S:"), tolerates
// DACL control flags, and rejects malformed or unterminated entries.
func parseSDDLDACL(sddl string) ([]sddlACE, error) {
	idx := strings.Index(sddl, "D:")
	if idx < 0 {
		return nil, errors.New("security descriptor has no DACL")
	}
	rest := sddl[idx+2:]
	var aces []sddlACE
	for i := 0; i < len(rest); {
		switch rest[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '(':
			end := strings.IndexByte(rest[i:], ')')
			if end < 0 {
				return nil, errors.New("unterminated ACE in DACL")
			}
			fields := strings.Split(rest[i+1:i+end], ";")
			if len(fields) != 6 {
				return nil, fmt.Errorf("malformed ACE %q", rest[i:i+end+1])
			}
			aces = append(aces, sddlACE{
				Type:    fields[0],
				Flags:   fields[1],
				Rights:  fields[2],
				Trustee: fields[5],
			})
			i += end + 1
		default:
			// In SDDL only O:, G:, D: and S: are top-level sections; D: is
			// handled above, so any other "X:" ends the DACL section.
			if i+1 < len(rest) && rest[i+1] == ':' {
				return aces, nil
			}
			i++
		}
	}
	return aces, nil
}

// validatePrivateDACL verifies that every ACE in the DACL is an allow ACE for
// the current user, SYSTEM (SY) or Administrators (BA), and that the DACL is
// not empty (an empty DACL grants everyone full access). Deny entries and
// callbacks are rejected so an unexpected security descriptor is never
// trusted.
func validatePrivateDACL(sddl, userSID string) error {
	if !validSIDString(userSID) {
		return fmt.Errorf("invalid current user SID %q", userSID)
	}
	aces, err := parseSDDLDACL(sddl)
	if err != nil {
		return err
	}
	if len(aces) == 0 {
		return errors.New("DACL is empty")
	}
	allowed := map[string]struct{}{
		"SY":                     {},
		"S-1-5-18":               {}, // Local System
		"BA":                     {},
		"S-1-5-32-544":           {}, // Builtin Administrators
		"LA":                     {}, // Built-in local Administrator account (member of BA)
		strings.ToUpper(userSID): {},
	}
	for _, ace := range aces {
		switch strings.ToUpper(ace.Type) {
		case "A", "OA":
			// Allow and object-allow ACEs are expected.
		default:
			return fmt.Errorf("DACL contains unexpected ACE type %q", ace.Type)
		}
		if _, ok := allowed[strings.ToUpper(ace.Trustee)]; !ok {
			return fmt.Errorf("DACL grants access to unexpected trustee %q", ace.Trustee)
		}
	}
	return nil
}
