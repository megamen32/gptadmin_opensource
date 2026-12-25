package hub

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A pause that a loaded disk can cause leaves the role where it is. A stopped
// disk gives it up, and keeps it away for a while after the disk returns.
func TestOnlyStoppedDiskGivesUpTheRole(t *testing.T) {
	s, mesh := coordinatorMesh(t)
	now := time.Now()
	var yield roleYield
	at := func(second int, pause time.Duration) []time.Duration {
		moment := now.Add(time.Duration(second) * time.Second)
		s.stateLocks.since.Store(nil)
		if pause > 0 {
			since := moment.Add(-pause)
			s.stateLocks.since.Store(&since)
		}
		yield.step(t.Context(), s.ordered.mesh, s.stateLocks.waited(moment), moment)
		mesh.mu.Lock()
		defer mesh.mu.Unlock()
		return slices.Clone(mesh.withdrawn)
	}
	for second := range 60 {
		if asked := at(second, time.Duration(second%10)*time.Second); len(asked) != 0 {
			t.Fatalf("a pause of %d s gave up the role", second%10)
		}
	}
	if asked := at(100, orderedYieldAfter+time.Second); !slices.Equal(asked, []time.Duration{orderedYieldHold}) {
		t.Fatalf("a stopped disk kept the role: %v", asked)
	}
	if asked := at(101, orderedYieldAfter+2*time.Second); len(asked) != 1 {
		t.Fatalf("asked again after one second: %v", asked)
	}
	if asked := at(100+int(orderedYieldRenew.Seconds())+1, time.Minute); len(asked) != 2 {
		t.Fatalf("a disk that is still stopped must keep the role away: %v", asked)
	}
	if asked := at(200, 0); len(asked) != 2 {
		t.Fatalf("a working disk still gives up the role: %v", asked)
	}
}

// The coordinator may lose its role while its disk is stopped. The rights it
// was writing must not appear afterwards beside those of its successor.
func TestLateCommitDoesNotOutliveTheRole(t *testing.T) {
	s, mesh := coordinatorMesh(t)
	release, done := commitOnSlowDisk(t, s)
	mesh.elect("a")
	time.AfterFunc(slowDisk, release)
	if err := <-done; err == nil {
		t.Fatal("the former coordinator finished its commit")
	}
	var stored authSnapshotState
	if err := readAccessStateJSON(s.authStatePath(), 4096, &stored); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]authSnapshotState{"memory": s.authState, "disk": stored} {
		if state.Generation != 7 || state.Pending {
			t.Errorf("%s holds generation %d, pending %t", name, state.Generation, state.Pending)
		}
	}
	if state := s.admissionState.Load(); state == nil || state.Generation != 7 {
		t.Fatalf("the node cannot follow its successor: %+v", state)
	}
}

// A slow disk alone does not cost the coordinator its commit.
func TestSlowCommitOfTheCoordinatorStands(t *testing.T) {
	s := coordinatorServer(t)
	release, done := commitOnSlowDisk(t, s)
	time.AfterFunc(slowDisk, release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.authState.Generation != 8 || s.admissionState.Load().Generation != 8 {
		t.Fatalf("generation %d", s.authState.Generation)
	}
}

// The same holds for one file: a registration that ends after the role moved
// is refused, because the successor does not know it.
func TestLateRegistrationIsNotAcknowledged(t *testing.T) {
	s, mesh := coordinatorMesh(t)
	path := filepath.Join(t.TempDir(), "clients.json")
	before := oauthClientsState{Clients: map[string]oauthClientMetadata{}}
	after := oauthClientsState{Clients: map[string]oauthClientMetadata{"late": {}}}
	change := authorityChange{held: s.admissionState.Load(), started: time.Now().Add(-time.Minute)}
	if err := s.stillHeld(change); err != nil {
		t.Fatalf("a slow disk alone cost the coordinator its change: %v", err)
	}
	mesh.elect("a")
	if err := s.stillHeld(change); err == nil {
		t.Fatal("the former coordinator still holds the authority")
	}
	// An ordinary write asks nobody a second time.
	if err := s.writeHeldAuthority(path, after, before, oauthClientsStateMaxBytes); err != nil {
		t.Fatal(err)
	}
}
