//go:build windows

package readeridentity_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
	"golang.org/x/sys/windows"
)

// Runs only on a disposable Windows test environment, never on the host in Linux CI.
func TestWindowsIdentityRejectsForeignACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")
	if _, err := readeridentity.Prepare(dir, true); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "reader.key")
	before, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetNamedSecurityInfo(key, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = readeridentity.Prepare(dir, false); err == nil {
		t.Fatal("foreign ACL accepted")
	}
	after, err := os.ReadFile(key)
	if err != nil || string(after) != string(before) {
		t.Fatal("identity changed", err)
	}
}
