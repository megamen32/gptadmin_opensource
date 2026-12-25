package hub

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

// A Node of an earlier version drops the field it does not know before it
// checks the snapshot, so the choice must not take part in either checksum: a
// refused snapshot would also hold back revocations.
func TestToolSwitchReachesReadersAndKeepsOldReadersWorking(t *testing.T) {
	writer, member, _, nodeKey := bearerAdmissionNodes(t)
	client := &http.Client{Timeout: 5 * time.Second}
	read := func() controlSnapshot {
		t.Helper()
		response := membershipHTTP(writer, http.MethodGet, "/admin/api/nodes/control-snapshot", nodeKey, nil)
		var snapshot controlSnapshot
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); response.Code != http.StatusOK || err != nil {
			t.Fatalf("snapshot: %d %v", response.Code, err)
		}
		return snapshot
	}
	writer.mu.Lock()
	writer.oauthClients["app"] = oauthClientMetadata{CreatedAt: time.Now().Unix(), ProfileID: "fixture"}
	err := writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	before := read()
	for _, enabled := range []bool{false, true} {
		if _, status, err := writer.storeToolSwitch("app", exposeToolName, enabled); err != nil || status != http.StatusOK {
			t.Fatalf("switch: %d %v", status, err)
		}
		after := read()
		if after.Revision <= before.Revision {
			t.Fatalf("enabled=%v did not advance the snapshot, readers would never see it", enabled)
		}
		if again := read(); again.Revision != after.Revision {
			t.Fatal("an unchanged snapshot advanced")
		}
		old := after.Bundle
		old.Clients = &oauthClientsState{Clients: cloneAccessRecords(after.Bundle.Clients.Clients)}
		dropped := old.Clients.Clients["app"]
		dropped.DisabledTools = nil
		old.Clients.Clients["app"] = dropped
		inner, _ := json.Marshal(map[string]any{"bundle": old, "instruction_sets": after.InstructionSets})
		if hashNodeSecret(string(inner)) != after.SHA256 {
			t.Fatalf("enabled=%v: an earlier version refuses this snapshot and with it every later revocation", enabled)
		}
		if authSnapshotDigest(old) != authSnapshotDigest(after.Bundle) {
			t.Fatal("an earlier version refuses its own stored copy after a rollback")
		}
		member.membershipMemberTick(client, true)
		member.mu.Lock()
		off := slices.Contains(member.oauthClients["app"].DisabledTools, exposeToolName)
		revision := member.authState.Generation
		member.mu.Unlock()
		if off == enabled || revision != after.Revision {
			t.Fatalf("reader: off=%v at revision %d, want off=%v at %d", off, revision, !enabled, after.Revision)
		}
		before = after
	}

	// A reader that stored this revision while it ran an earlier version has no
	// choice in its copy. After its upgrade the same revision must restore it.
	if _, _, err := writer.storeToolSwitch("app", exposeToolName, false); err != nil {
		t.Fatal(err)
	}
	member.membershipMemberTick(client, true)
	member.authMu.Lock()
	member.mu.Lock()
	bundle, err := member.readAuthSlot(member.authState)
	if err == nil {
		err = member.commitAuthSnapshotLocked(withoutToolSwitches(bundle), true)
	}
	member.mu.Unlock()
	member.authMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	member.membershipMemberTick(client, true)
	member.mu.Lock()
	defer member.mu.Unlock()
	if !slices.Contains(member.oauthClients["app"].DisabledTools, exposeToolName) {
		t.Fatal("the upgraded reader kept the copy without the choice")
	}
}
