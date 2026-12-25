package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// With one of three members down, the vote of a member that has just joined is
// the only one a write can get. It must wait for its own lock, not refuse.
func TestJoinedMemberWaitsForItsOwnLockBeforeItVotes(t *testing.T) {
	roster := (&ingressMesh{roster: []string{"mesh-a", "mesh-b", "mesh-c"}}).signedView()
	owners := json.RawMessage(`{"coordinator":{"owner_node_id":"mesh-a"}}`)
	socket, stop := fakeMeshDaemon(t, map[string]json.RawMessage{
		"roster": roster, "owners": owners,
		"alive_table": json.RawMessage(`{"mesh-a":{"status":"alive"},"mesh-b":{"status":"dead"},"mesh-c":{"status":"alive"}}`),
	})
	defer stop()
	client, err := meshcore.New(socket)
	if err != nil {
		t.Fatal(err)
	}
	mirror := filepath.Join(filepath.Dir(socket), "status.json")
	if err := os.WriteFile(mirror, []byte(`{"roles":{"coordinator":{"owner_node_id":"mesh-a"}},"candidates":{"mesh-a":{},"mesh-c":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	group, err := electorate(roster, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	hub := &Server{cfg: Config{AuthMode: "reader"}, authInitialized: true,
		ordered: &orderedControl{id: "mesh-c", statusFile: mirror, mesh: client}}
	vote := orderedWriteVote{Writer: "mesh-a", Roster: group.fingerprint, Challenge: "one", Change: "x",
		Authority: orderedObservation{Node: "mesh-a", Writer: "mesh-a", Generation: 1, Writable: true}}
	if !hub.witnessOrderedWrite("mesh-a", vote) {
		t.Fatal("an idle member that has just joined must confirm the write")
	}

	hub.mu.Lock()
	released := time.AfterFunc(150*time.Millisecond, hub.mu.Unlock)
	defer released.Stop()
	if !hub.witnessOrderedWrite("mesh-a", vote) {
		t.Fatal("a lock held for a moment was taken for a refusal")
	}

	// What it finds after the wait still decides.
	hub.mu.Lock()
	time.AfterFunc(150*time.Millisecond, func() {
		hub.authState.Pending = true
		hub.mu.Unlock()
	})
	if hub.witnessOrderedWrite("mesh-a", vote) {
		t.Fatal("a member with an unfinished snapshot confirmed the write")
	}
	hub.mu.Lock()
	hub.authState.Pending = false
	started := time.Now()
	if hub.witnessOrderedWrite("mesh-a", vote) {
		t.Fatal("a member that never became free confirmed the write")
	}
	hub.mu.Unlock()
	if waited := time.Since(started); waited > orderedWitnessTimeout+time.Second {
		t.Fatalf("the vote took %s", waited)
	}

	// The role moved while it waited: the old writer gets no vote.
	hub.mu.Lock()
	moved := make(chan error, 1)
	time.AfterFunc(150*time.Millisecond, func() {
		moved <- os.WriteFile(mirror, []byte(`{"roles":{"coordinator":{"owner_node_id":"mesh-c"}},"candidates":{"mesh-a":{},"mesh-c":{}}}`), 0o600)
		// A look that began before the move must end on the held lock.
		time.Sleep(500 * time.Millisecond)
		hub.mu.Unlock()
	})
	if hub.witnessOrderedWrite("mesh-a", vote) {
		t.Fatal("a member voted for a writer that had lost the role")
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
}
