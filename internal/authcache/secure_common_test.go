package authcache

import (
	"strings"
	"testing"
)

func TestDACLAllowsOnlyCurrentUser(t *testing.T) {
	const user = "S-1-5-21-1000-2000-3000-1001"
	tests := []struct {
		name    string
		user    string
		entries []daclEntry
		wantErr string
	}{
		{
			name: "current user with system and administrators",
			user: user,
			entries: []daclEntry{
				{allow: true, sid: "S-1-5-18"},
				{allow: true, sid: "S-1-5-32-544"},
				{allow: true, sid: user},
			},
		},
		{
			name: "deny entries do not grant access",
			user: user,
			entries: []daclEntry{
				{allow: true, sid: user},
				{allow: false, sid: "S-1-1-0"},
			},
		},
		{
			name: "another user is rejected",
			user: user,
			entries: []daclEntry{
				{allow: true, sid: user},
				{allow: true, sid: "S-1-5-21-9999-2000-3000-1001"},
			},
			wantErr: "unexpected principal",
		},
		{
			name: "builtin users is rejected",
			user: user,
			entries: []daclEntry{
				{allow: true, sid: user},
				{allow: true, sid: "S-1-5-32-545"},
			},
			wantErr: "unexpected principal",
		},
		{
			name: "everyone is rejected",
			user: user,
			entries: []daclEntry{
				{allow: true, sid: user},
				{allow: true, sid: "S-1-1-0"},
			},
			wantErr: "unexpected principal",
		},
		{
			name:    "missing current user entry is rejected",
			user:    user,
			entries: []daclEntry{{allow: true, sid: "S-1-5-18"}},
			wantErr: "current user",
		},
		{
			name:    "empty dacl is rejected",
			user:    user,
			entries: nil,
			wantErr: "current user",
		},
		{
			name:    "missing current user sid is rejected",
			user:    "",
			entries: []daclEntry{{allow: true, sid: "S-1-5-18"}},
			wantErr: "current user",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := daclAllowsOnlyCurrentUser(tc.entries, tc.user)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}
