package delivery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

// The production identity loader and durable journal lifecycle are distinct.
// Neither matching the enrollment nor matching a path is a journal binding.
func TestStockExecutorIdentityCannotIdentifyReplacedJournal(t *testing.T) {
	state := t.TempDir()
	enroll, err := security.LoadIdentity(state, "approved-local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(state, "shellmcp-operations", "sequence-v1")
	if err = os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	stat := func() os.FileInfo {
		t.Helper()
		f, err := os.Stat(journal)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	prior := stat()
	again, err := security.LoadIdentity(state, "approved-local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if again.ServerID != enroll.ServerID || again.Fingerprint != enroll.Fingerprint || again.PublicKey != enroll.PublicKey || !os.SameFile(prior, stat()) {
		t.Fatal("ordinary reopen unexpectedly changed stock objects")
	}
	if err = os.Rename(journal, journal+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	reloaded, err := security.LoadIdentity(state, "approved-local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ServerID != enroll.ServerID || reloaded.Fingerprint != enroll.Fingerprint || reloaded.PublicKey != enroll.PublicKey {
		t.Fatal("expected stock enrollment to remain identical despite journal replacement")
	}
	if os.SameFile(prior, stat()) {
		t.Fatal("filesystem witness did not distinguish new directory at same path")
	}
	liveJournal := stat()
	rotated, err := security.LoadIdentity(t.TempDir(), "approved-local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if rotated.ServerID == enroll.ServerID || rotated.Fingerprint == enroll.Fingerprint {
		t.Fatal("expected real replacement identity not to match enrollment")
	}
	if !os.SameFile(liveJournal, stat()) {
		t.Fatal("journal witness should not depend on executor key rotation")
	}
}
