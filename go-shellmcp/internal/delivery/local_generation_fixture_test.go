package delivery

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

// Fixture-only: these types are intentionally unavailable to normal dispatch.
const fixtureJournalMarker = "fixture-journal-id-v1"

// Independent supervisor pin: observed directory+marker object and trusted
// executor enrollment, not merely metadata supplied by the journal consumer.
type fixtureTrustedBinding struct {
	generation                         [32]byte // opaque persisted journal ID + generation
	directory, marker                  os.FileInfo
	executorID, fingerprint, publicKey string
	lease                              *fixtureLease
}

type fixtureLease struct{ valid bool }

func fixturePublishJournalGeneration(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var material [32]byte
	if _, err = rand.Read(material[:]); err != nil {
		return err
	}
	// Hard-link publishes the already fsynced file atomically and never clobbers
	// an existing marker. Temporary name is a flat random filename in this root.
	temp := fmt.Sprintf(".fixture-identity-%x", material[:16])
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.Write(material[:])
	syncErr := f.Sync()
	closeErr := f.Close()
	if err = errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err = root.Link(temp, fixtureJournalMarker); err != nil {
		return err
	}
	handle, err := root.Open(".")
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func fixtureObserveJournal(dir string) (b fixtureTrustedBinding, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return b, err
	}
	defer root.Close()
	if b.directory, err = root.Stat("."); err != nil {
		return b, err
	}
	f, err := root.Open(fixtureJournalMarker)
	if err != nil {
		return b, err
	}
	defer f.Close()
	if b.marker, err = f.Stat(); err != nil {
		return b, err
	}
	if !b.directory.IsDir() || b.directory.Mode().Perm()&0077 != 0 ||
		!b.marker.Mode().IsRegular() || b.marker.Mode().Perm() != 0600 || b.marker.Size() != int64(len(b.generation)) {
		return b, fmt.Errorf("private fixture generation has wrong mode or length")
	}
	n, err := io.ReadFull(f, b.generation[:])
	if err != nil || n != len(b.generation) {
		return b, fmt.Errorf("invalid fixture generation")
	}
	return b, nil
}

func fixtureBindTerminal(dir string, enrollment *security.Identity, lease *fixtureLease) (fixtureTrustedBinding, error) {
	if enrollment == nil || lease == nil || !lease.valid {
		return fixtureTrustedBinding{}, fmt.Errorf("missing independent enrollment or lease")
	}
	b, err := fixtureObserveJournal(dir)
	if err != nil {
		return b, err
	}
	b.executorID, b.fingerprint, b.publicKey = enrollment.ServerID, enrollment.Fingerprint, enrollment.PublicKey
	b.lease = lease
	return b, nil
}

func (trusted fixtureTrustedBinding) allowTerminalRead(dir string, executor *security.Identity, activeLease *fixtureLease) bool {
	if executor == nil || activeLease == nil || !activeLease.valid || trusted.lease != activeLease || trusted.directory == nil || trusted.marker == nil ||
		executor.ServerID != trusted.executorID || executor.Fingerprint != trusted.fingerprint || executor.PublicKey != trusted.publicKey {
		return false
	}
	candidate, err := fixtureObserveJournal(dir)
	return err == nil && candidate.generation == trusted.generation && os.SameFile(candidate.directory, trusted.directory) && os.SameFile(candidate.marker, trusted.marker)
}

func TestFixtureJournalGenerationBoundToIndependentEnrollment(t *testing.T) {
	state := t.TempDir()
	enroll, err := security.LoadIdentity(state, "local-journal-fixture")
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(state, "shellmcp-operations")
	if err = os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	lease := &fixtureLease{true}
	if (fixtureTrustedBinding{}).allowTerminalRead(journal, enroll, lease) {
		t.Fatal("unobserved journal authorized")
	}
	if err = fixturePublishJournalGeneration(journal); err != nil {
		t.Fatal(err)
	}
	trust, err := fixtureBindTerminal(journal, enroll, lease)
	if err != nil {
		t.Fatal(err)
	}
	// Reopen uses stock persisted identity; supervisor lease and original binding
	// are independently retained. No enrollment is imported from the journal.
	reopened, err := security.LoadIdentity(state, "local-journal-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if !trust.allowTerminalRead(journal, reopened, lease) {
		t.Fatal("clean restart lost bound journal")
	}
	for _, action := range []struct {
		name  string
		check func() bool
	}{
		{"different-live-lease", func() bool { return trust.allowTerminalRead(journal, reopened, &fixtureLease{true}) }},
		{"fresh-executor", func() bool {
			rotated, e := security.LoadIdentity(t.TempDir(), "local-journal-fixture")
			if e != nil {
				t.Fatal(e)
			}
			return trust.allowTerminalRead(journal, rotated, lease)
		}},
		{"ambiguous-root-without-independent-binding", func() bool { return (fixtureTrustedBinding{}).allowTerminalRead(journal, reopened, lease) }},
	} {
		t.Run(action.name, func(t *testing.T) {
			if action.check() {
				t.Fatal("untrusted terminal read allowed")
			}
		})
	}
	t.Run("second-bootstrap-does-not-overwrite", func(t *testing.T) {
		if e := fixturePublishJournalGeneration(journal); e == nil {
			t.Fatal("bootstrap overwrote existing marker")
		}
		if !trust.allowTerminalRead(journal, reopened, lease) {
			t.Fatal("failed bootstrap changed enrollment")
		}
	})
	t.Run("byte-identical-marker-in-replacement-directory-denied", func(t *testing.T) {
		original, err := os.ReadFile(filepath.Join(journal, fixtureJournalMarker))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(journal, journal+".old"); err != nil {
			t.Fatal(err)
		}
		if err = os.Mkdir(journal, 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(journal, fixtureJournalMarker), original, 0600); err != nil {
			t.Fatal(err)
		}
		if trust.allowTerminalRead(journal, reopened, lease) {
			t.Fatal("copied marker authorized replacement")
		}
		if !trust.allowTerminalRead(journal+".old", reopened, lease) {
			t.Fatal("identity incorrectly tied only to string path")
		}
		lease.valid = false
		if trust.allowTerminalRead(journal+".old", reopened, lease) {
			t.Fatal("revoked lease restored access")
		}
	})
}
