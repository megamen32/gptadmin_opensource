package hub

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVaultAuditPublicReadbackAfterLeaderLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listeners := make([]net.Listener, 3)
	origins := make([]string, 3)
	for i := range listeners {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = listener
		origins[i] = "https://" + listener.Addr().String()
		defer listener.Close()
	}
	voters := authorityTestVoters(t, ctx, origins)
	servers := make([]*httptest.Server, len(voters))
	for i, voter := range voters {
		server := httptest.NewUnstartedServer(voter.Handler())
		server.Listener.Close()
		server.Listener = listeners[i]
		server.StartTLS()
		servers[i] = server
		voter.cfg.NodePublicURL = server.URL
		defer server.Close()
	}
	old := voters[0]
	old.cfg.AdminPassword = "synthetic"
	old.cfg.CtlToken = "fixture-owner"
	if err := old.ensureQuorumAuthorityMaterialized(ctx); err != nil {
		t.Fatal(err)
	}
	sequence, digest, _ := authorityTestHead(t, old)
	marker, err := json.Marshal(map[string]any{"cluster_id": old.quorumClusterID, "control_source_id": old.authLocalID, "authority_domains": quorumRequiredAuthorityDomains, "chain_sequence": sequence, "chain_digest": hex.EncodeToString(digest)})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.quorumNode.ApplyRecord(ctx, "cluster_meta", "task_baseline", quorum.Record{Revision: 2, Value: marker}); err != nil {
		t.Fatal(err)
	}
	web := servers[0]
	member, nodeID, nodeKey := membershipMemberNode(t, "audit-member", web.URL, old.authLocalID)
	member.nodePeerClient = web.Client()
	grant := membershipIssueGrant(t, old, "shell:audit-member")
	if got := membershipJoin(t, old, grant, nodeID, nodeKey, "shell:audit-member", "http://127.0.0.1:1"); got["__status"] != http.StatusOK {
		t.Fatal(got)
	}
	member.membershipMemberTick(web.Client(), true)
	member.membershipMemberTick(web.Client(), false)
	member.membershipMemberTick(web.Client(), true)
	added := vaultAdmin(t, old, map[string]any{"action": "add", "visibility": "shared", "name": "successor-fixture", "value": "synthetic", "confirm": true}, http.StatusOK)
	ref := firstString(mapValue(sliceValue(added["items"])[0]), "secret_ref")
	v := vaultUseRecord{Remote: true, IDs: []string{sha256Hex([]byte(ref))}, Actor: strings.Repeat("a", 64), Destination: sha256Hex([]byte("shell:audit-member")), Command: sha256Hex([]byte("shell_exec")), Method: "environment", Operation: strings.Repeat("b", 64), Started: float64(time.Now().Unix()), Outcome: "completed"}
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, nodeVaultUsePath, nil)
	r.Header.Set("Authorization", "Bearer "+nodeKey)
	if m := old.nodeMemberAuth(r); m != nil {
		t.Logf("fixture member name=%s state=%s capabilities=%v lease-valid=%t", m.Name, m.State, m.Capabilities, m.LeaseExpires.After(old.now()))
	}
	if w := membershipHTTP(old, http.MethodPost, nodeVaultUsePath, nodeKey, body); w.Code != http.StatusOK {
		t.Fatalf("first writer delivery: %d %s", w.Code, w.Body.String())
	}
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		if _, err := tx.tx.Exec(`CREATE TABLE IF NOT EXISTS vault_outbox(event_id TEXT PRIMARY KEY,created REAL NOT NULL,payload BLOB NOT NULL)`); err != nil {
			return err
		}
		_, err := tx.tx.Exec(`INSERT INTO vault_outbox VALUES(?,?,?)`, sha256Hex([]byte(v.Operation)), v.Started, body)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	member.flushVaultOutbox(web.Client(), web.URL, old.authLocalID)
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var n int
		if err := tx.tx.QueryRow(`SELECT count(*) FROM vault_delivery_receipts`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Fatal("first writer receipt missing")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	web.Close()
	if err := old.quorumNode.Close(); err != nil {
		t.Fatal(err)
	}
	var successor *Server
	successorIndex := -1
	authorityTestWait(t, "successor election after leader loss", func() bool {
		for i, candidate := range voters[1:] {
			if candidate.quorumNode.Status().LeaderID == candidate.quorumNode.Status().NodeID {
				successor = candidate
				successorIndex = i + 1
				return true
			}
		}
		return false
	})
	if err := successor.ensureQuorumAuthorityMaterialized(ctx); err != nil {
		t.Fatal(err)
	}
	successor.cfg.AdminPassword = "synthetic"
	nextWeb := servers[successorIndex]
	for i := 0; i < len(servers)+1; i++ {
		member.membershipMemberTick(nextWeb.Client(), true)
	}
	if m := successor.nodeMemberAuth(r); m != nil {
		t.Logf("successor member name=%s state=%s capabilities=%v lease-valid=%t", m.Name, m.State, m.Capabilities, m.LeaseExpires.After(successor.now()))
	} else {
		t.Log("successor cannot authenticate member")
	}
	history := vaultAdmin(t, successor, map[string]any{"action": "history", "ref": ref}, http.StatusOK)
	events := sliceValue(history["events"])
	if len(events) != 1 || firstString(mapValue(events[0]), "outcome") != "completed" {
		t.Fatalf("successor public history missing event: %v", history)
	}
	if firstString(history, "coverage") != "incomplete" {
		t.Fatal("unsupported coverage was presented as complete")
	}
	if w := membershipHTTP(successor, http.MethodPost, nodeVaultUsePath, nodeKey, body); w.Code != http.StatusOK {
		t.Fatalf("duplicate retry: %d", w.Code)
	}
	if n := len(sliceValue(vaultAdmin(t, successor, map[string]any{"action": "history", "ref": ref}, http.StatusOK)["events"])); n != 1 {
		t.Fatalf("duplicate retry created %d events", n)
	}
}
