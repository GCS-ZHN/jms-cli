//go:build windows

package authcache

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestOpenCreatesPrivateDACL checks the real NTFS DACL on the cache directory
// and on the files the store creates.
func TestOpenCreatesPrivateDACL(t *testing.T) {
	store := openTestStore(t)
	userSID, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	snap := testSnapshot(t, store, "prod")
	if saved, err := store.Save(snap); err != nil || !saved {
		t.Fatalf("Save = %v, %v; want true, nil", saved, err)
	}
	paths := []string{
		store.dir,
		filepath.Join(store.dir, "key"),
		filepath.Join(store.dir, "epoch"),
		filepath.Join(store.dir, store.fileName(snap.Identity)),
	}
	for _, path := range paths {
		if err := verifyPrivatePath(path, userSID); err != nil {
			t.Errorf("verifyPrivatePath(%q): %v", path, err)
		}
	}
	name, err := windows.UTF16PtrFromString(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := windows.GetFileAttributes(name)
	if err != nil {
		t.Fatal(err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		t.Fatal("cache directory is unexpectedly a reparse point")
	}
}

// TestOpenRepairsBroadenedDACL verifies that verification rejects a cache
// directory whose DACL grants another principal access and that Open restores
// owner-only access.
func TestOpenRepairsBroadenedDACL(t *testing.T) {
	store := openTestStore(t)
	userSID, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := setDACLFromSDDL(store.dir, fmt.Sprintf(
		"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;BU)(A;OICI;FA;;;%s)", userSID)); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivatePath(store.dir, userSID); err == nil {
		t.Fatal("verifyPrivatePath accepted a DACL that grants Builtin Users access")
	}
	if _, err := Open(store.dir); err != nil {
		t.Fatalf("Open did not repair the cache DACL: %v", err)
	}
	if err := verifyPrivatePath(store.dir, userSID); err != nil {
		t.Fatalf("cache DACL is still not private after Open: %v", err)
	}
}

// TestVerifyPrivatePathRejectsBroadFileDACL demonstrates that verification
// rejects a file readable by Builtin Users rather than trusting the owner.
func TestVerifyPrivatePathRejectsBroadFileDACL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record")
	if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setDACLFromSDDL(path, "D:P(A;;FA;;;BU)"); err != nil {
		t.Fatal(err)
	}
	userSID, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	err = verifyPrivatePath(path, userSID)
	if err == nil || !strings.Contains(err.Error(), "unexpected principal") {
		t.Fatalf("verifyPrivatePath = %v, want an unexpected-principal error", err)
	}
}

// TestRejectsJunctionCacheDirectory creates an NTFS junction (a reparse point
// that needs no special privilege) and confirms Open refuses it.
func TestRejectsJunctionCacheDirectory(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "auth")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("cannot create junction: %v: %s", err, out)
	}
	if _, err := Open(link); err == nil {
		t.Fatal("Open accepted a junction cache directory")
	}
	if _, err := StatusList(link); err == nil {
		t.Fatal("StatusList accepted a junction cache directory")
	}
}

func setDACLFromSDDL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if dacl == nil {
		return errors.New("empty DACL")
	}
	return windows.SetNamedSecurityInfo(
		path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	)
}
