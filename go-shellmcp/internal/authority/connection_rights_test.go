package authority

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

type rightsStoreFixture struct {
	t      *testing.T
	signer ed25519.PrivateKey
	anchor originalenvelope.Anchor
	dir    string
	now    time.Time
}

func newRightsStoreFixture(t *testing.T) *rightsStoreFixture {
	signer, err := connectionrights.SigningKey("fixture")
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := connectionrights.Anchor(signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	return &rightsStoreFixture{t: t, signer: signer, anchor: anchor, dir: filepath.Join(t.TempDir(), "rights"), now: time.Now()}
}

func (f *rightsStoreFixture) open() *ConnectionRights {
	f.t.Helper()
	store, err := OpenConnectionRights(f.dir, f.anchor, allowsMachineA)
	if err != nil {
		f.t.Fatal(err)
	}
	return store
}

func (f *rightsStoreFixture) record(id string, version uint64, until time.Duration, machines ...string) originalenvelope.SignedRights {
	f.t.Helper()
	record, err := connectionrights.Issue(f.signer, connectionrights.SubjectOf(connectionrights.KindOAuth, id), version, machines, f.now.Add(until))
	if err != nil {
		f.t.Fatal(err)
	}
	return record
}

func allowsMachineA(record originalenvelope.SignedRights) bool {
	return connectionrights.AllowsMachine(record, "machine-a")
}

func (f *rightsStoreFixture) admit(store *ConnectionRights, record originalenvelope.SignedRights) error {
	return store.Admit(record.Record.Subject, &record, f.now, func(installed originalenvelope.SignedRights) error {
		if connectionrights.Revoked(installed) {
			return errors.New("revoked")
		}
		if !allowsMachineA(installed) {
			return errors.New("no access to this machine")
		}
		return nil
	}, func() error { return nil })
}

// Two executor processes can share one state directory during a replacement.
func TestRevocationSavedByOneProcessBindsAnother(t *testing.T) {
	f := newRightsStoreFixture(t)
	first, second := f.open(), f.open()
	granted := f.record("chat", 1, time.Hour, "*")
	if f.admit(first, granted) != nil || f.admit(second, granted) != nil {
		t.Fatal("live access refused")
	}
	if err := first.Store([]originalenvelope.SignedRights{f.record("chat", 2, time.Hour)}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.admit(second, granted); err == nil || err.Error() != "revoked" {
		t.Fatalf("the other process still admits: %v", err)
	}
}

func TestOneBadRecordDoesNotHoldBackRevocation(t *testing.T) {
	f := newRightsStoreFixture(t)
	store := f.open()
	granted := f.record("chat", 1, time.Hour, "*")
	if err := f.admit(store, granted); err != nil {
		t.Fatal(err)
	}
	broken := f.record("other", 1, time.Hour, "*")
	broken.Signature[0] ^= 1
	if err := store.Store([]originalenvelope.SignedRights{broken, f.record("chat", 2, time.Hour)}, f.now); err == nil {
		t.Fatal("a broken record was not reported")
	}
	if err := f.admit(store, granted); err == nil {
		t.Fatal("the revocation beside a broken record was lost")
	}
}

func TestTwoDecisionsOfOneVersionStopTheConnection(t *testing.T) {
	f := newRightsStoreFixture(t)
	store := f.open()
	if err := f.admit(store, f.record("chat", 1, time.Hour, "machine-a")); err != nil {
		t.Fatal(err)
	}
	if err := f.admit(store, f.record("chat", 1, time.Hour, "machine-b")); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting decisions: %v", err)
	}
}

func TestFullMemoryKeepsRevocationsAndAdmitsConnections(t *testing.T) {
	f := newRightsStoreFixture(t)
	store := f.open()
	records := make([]originalenvelope.SignedRights, maxSubjects)
	for i := range records {
		records[i] = f.record(fmt.Sprint(i), 1, time.Hour, "*")
	}
	records[7] = f.record("7", 2, time.Hour)
	records[8] = f.record("8", 2, time.Hour, "machine-b") // Lost this machine, kept another.
	if err := store.Store(records, f.now); err != nil {
		t.Fatal(err)
	}
	for i := range 2 * maxSubjects {
		if err := f.admit(store, f.record(fmt.Sprint("late ", i), 1, 2*time.Hour, "*")); err != nil {
			t.Fatalf("a permitted connection is refused by a full memory: %v", err)
		}
	}
	for _, refused := range []string{"7", "8"} {
		if err := f.admit(store, f.record(refused, 1, time.Hour, "*")); err == nil {
			t.Fatalf("a full memory let connection %s back to this machine", refused)
		}
	}
	for i := range maxSubjects {
		records[i] = f.record(fmt.Sprint("gone ", i), 1, 3*time.Hour)
	}
	if err := store.Store(records[:maxSubjects-2], f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.admit(store, f.record("one more", 1, 48*time.Hour, "*")); !errors.Is(err, errConnectionCapacity) {
		t.Fatalf("revocations gave way to a new connection: %v", err)
	}
	f.now = f.now.Add(4 * time.Hour)
	if err := f.admit(store, f.record("one more", 1, 48*time.Hour, "*")); err != nil {
		t.Fatalf("ended decisions still take the room: %v", err)
	}
}

func TestManyAnnouncedRevocationsLeaveRoomForConnections(t *testing.T) {
	f := newRightsStoreFixture(t)
	store := f.open()
	if err := f.admit(store, f.record("known", 1, 24*time.Hour, "*")); err != nil {
		t.Fatal(err)
	}
	announced := make([]originalenvelope.SignedRights, 5*maxSubjects)
	for i := range announced {
		announced[i] = f.record(fmt.Sprint("gone ", i), 1, 24*time.Hour)
	}
	// A revoked connection this machine already knows is stopped even then.
	announced = append(announced, f.record("known", 2, 24*time.Hour))
	if err := store.Announce(announced, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.admit(store, f.record("new one", 1, 24*time.Hour, "*")); err != nil {
		t.Fatalf("revocations of others stopped a permitted connection: %v", err)
	}
	if err := f.admit(store, f.record("known", 1, 24*time.Hour, "*")); err == nil {
		t.Fatal("a revoked connection still works")
	}
	if err := f.admit(store, f.record("gone 0", 1, 24*time.Hour)); err == nil {
		t.Fatal("an announced revocation was not kept while there was room")
	}
}

// A node can die between any two disk writes: power, SIGKILL during an update,
// a full disk. Refusing every later command would need a repair by hand.
func TestConnectionsWorkAfterCrashDuringSave(t *testing.T) {
	path := func(f *rightsStoreFixture, name string) string {
		return filepath.Join(f.dir, v06RightsDirectory, name)
	}
	for name, breakIt := range map[string]func(*rightsStoreFixture) error{
		"while saving":        func(f *rightsStoreFixture) error { return os.WriteFile(path(f, guardName), []byte{dirtyGuard}, 0600) },
		"while saving a flag": func(f *rightsStoreFixture) error { return os.Truncate(path(f, guardName), 0) },
		"before the flag":     func(f *rightsStoreFixture) error { return os.Remove(path(f, guardName)) },
	} {
		for _, reopened := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reopened=%v", name, reopened), func(t *testing.T) {
				f := newRightsStoreFixture(t)
				store := f.open()
				grant := f.record("gone", 1, time.Hour, "*")
				if err := f.admit(store, grant); err != nil {
					t.Fatal(err)
				}
				if err := f.admit(store, f.record("gone", 2, time.Hour)); err == nil {
					t.Fatal("a revoked connection was admitted")
				}
				if err := breakIt(f); err != nil {
					t.Fatal(err)
				}
				if reopened {
					store = f.open()
				}
				if err := f.admit(store, f.record("chat", 1, time.Hour, "*")); err != nil {
					t.Fatalf("a permitted connection is refused after the crash: %v", err)
				}
				if err := f.admit(store, grant); err == nil {
					t.Fatal("the crash brought a revoked connection back")
				}
			})
		}
	}
	for name, content := range map[string]string{"empty": "", "torn": `{"Schema":"x`} {
		t.Run("memory file "+name, func(t *testing.T) {
			f := newRightsStoreFixture(t)
			f.open()
			if err := os.WriteFile(path(f, stateName), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			if err := f.admit(f.open(), f.record("chat", 1, time.Hour, "*")); err != nil {
				t.Fatalf("a permitted connection is refused: %v", err)
			}
		})
	}
	t.Run("first start cut short", func(t *testing.T) {
		f := newRightsStoreFixture(t)
		if err := os.MkdirAll(filepath.Join(f.dir, v06RightsDirectory), 0700); err != nil {
			t.Fatal(err)
		}
		if err := f.admit(f.open(), f.record("chat", 1, time.Hour, "*")); err != nil {
			t.Fatalf("a permitted connection is refused: %v", err)
		}
	})
}

// Too many open files or a disk error says nothing about the content.
func TestFailedReadKeepsRevocations(t *testing.T) {
	f := newRightsStoreFixture(t)
	store := f.open()
	grant := f.record("gone", 1, time.Hour, "*")
	if err := f.admit(store, f.record("gone", 2, time.Hour)); err == nil {
		t.Fatal("a revoked connection was admitted")
	}
	rights := filepath.Join(f.dir, v06RightsDirectory)
	if err := os.WriteFile(filepath.Join(rights, guardName), []byte{dirtyGuard}, 0600); err != nil {
		t.Fatal(err)
	}
	// A link to itself cannot be opened, also not by root.
	path, aside := filepath.Join(rights, stateName), filepath.Join(rights, "aside")
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	if err := f.admit(store, f.record("chat", 1, time.Hour, "*")); err == nil {
		t.Fatal("a command was admitted without the saved decisions")
	}
	if _, err := OpenConnectionRights(f.dir, f.anchor, allowsMachineA); err == nil {
		t.Fatal("an unreadable memory was replaced")
	}
	if err := os.Rename(aside, path); err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]*ConnectionRights{"same process": store, "restarted": f.open()} {
		if err := f.admit(store, grant); err == nil {
			t.Fatalf("%s: a failed read lost a revocation", name)
		}
		if err := f.admit(store, f.record("chat", 1, time.Hour, "*")); err != nil {
			t.Fatalf("%s: a permitted connection is refused: %v", name, err)
		}
	}
}
