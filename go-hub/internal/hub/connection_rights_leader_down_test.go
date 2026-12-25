package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

// The leading node is a source of signed decisions, not a party to each call.
// A reader that already holds them admits a live connection and refuses a
// revoked one while no request can reach the leader.
func leaderDownAdmission(member *Server, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	if member.mcpAuth(w, r) {
		w.WriteHeader(http.StatusOK)
	}
	return w
}

func stopLeader(member *Server) {
	member.mu.Lock()
	member.nodeIdentity.WriterURL = "http://127.0.0.1:1"
	member.mu.Unlock()
}

func revokeFixtureConnection(t *testing.T, writer *Server) {
	t.Helper()
	writer.mu.Lock()
	client := writer.oauthClients["fixture-oauth"]
	client.Revoked = true
	writer.oauthClients["fixture-oauth"] = client
	err := writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

func TestReaderAdmitsSignedConnectionWithLeaderDown(t *testing.T) {
	_, member, token, _ := signedConnectionNodes(t)
	stopLeader(member)
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("live connection refused with the leader down: %d %s", got.Code, got.Body.String())
	}
	if got := leaderDownAdmission(member, token+"x"); got.Code == http.StatusOK {
		t.Fatal("changed token admitted")
	}
}

func TestReaderRefusesRevokedConnectionWithLeaderDown(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	revokeFixtureConnection(t, writer)
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	stopLeader(member)
	if got := leaderDownAdmission(member, token); got.Code != http.StatusUnauthorized {
		t.Fatalf("revoked connection: %d %s", got.Code, got.Body.String())
	}
}

func TestReaderDoesNotAskLeaderPerCall(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	var asked atomic.Int32
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeBearerAdmissionPath {
			asked.Add(1)
		}
		writer.Handler().ServeHTTP(w, r)
	}))
	defer leader.Close()
	member.mu.Lock()
	member.nodeIdentity.WriterURL = leader.URL
	member.mu.Unlock()
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("live connection refused: %d %s", got.Code, got.Body.String())
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("an ordinary call asked the leader %d times", n)
	}
}

// A request holds the shared access gate. Fetching decisions for it must not
// wait for the exclusive gate, neither directly nor behind a queued writer.
func TestRequestDoesNotWaitForItsOwnAccessGate(t *testing.T) {
	writer, member, _, _ := signedConnectionNodes(t)
	revokeFixtureConnection(t, writer)
	if _, err := writer.currentWriterControlBundle(); err != nil {
		t.Fatal(err)
	}
	r, err := member.acquireAuthSnapshotAdmission(httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil), &authAdmissionGuard{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAuthAdmission(r)
	queued := make(chan struct{})
	go func() {
		member.authMu.Lock()
		defer member.authMu.Unlock()
		close(queued)
	}()
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		member.ensureConnectionRights(r, map[string]any{"jti": "not-listed-yet"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		releaseAuthAdmission(r) // Let the blocked goroutines finish.
		<-done
		t.Error("the request waited for the gate that it holds itself")
	}
	releaseAuthAdmission(r)
	<-queued
}

// Decisions newer than the access state must not admit anyone locally: the
// profile that belongs to them has not arrived.
func TestReaderDoesNotAdmitFromAccessStateOlderThanDecisions(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	var refuse atomic.Bool
	refuse.Store(true)
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/nodes/control-snapshot" && refuse.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		writer.Handler().ServeHTTP(w, r)
	}))
	defer leader.Close()
	tick := func() {
		member.mu.Lock()
		member.nodeIdentity.WriterURL = leader.URL
		member.mu.Unlock()
		member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	}
	if _, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profile := profiles["fixture"]
		profile.AllowedTools = []string{"file_read"} // The machines, and so the signed records, stay the same.
		profile.Version++
		profiles["fixture"] = profile
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tick()
	if _, decision := member.verifySignedConnection(token); decision != admissionUnknown {
		t.Fatalf("decision %v from an outdated access state", decision)
	}
	refuse.Store(false)
	tick()
	if _, decision := member.verifySignedConnection(token); decision != admissionGranted {
		t.Fatalf("decision %v after the access state arrived", decision)
	}
}

type drainedOffers struct{ payloads []json.RawMessage }

func (*drainedOffers) ActiveCallbacks() int { return 0 }
func (*drainedOffers) OutboxPending() int   { return 0 }
func (d *drainedOffers) StageLocalDrain(_, _ string, data []byte) error {
	d.payloads = append(d.payloads, data)
	return nil
}
func (*drainedOffers) LocalDrainRoutes(func(string, string, string, []byte)) {}
func (*drainedOffers) CancelLocalDrain(string) error                         { return nil }

// A command handed to the local executor before a planned stop is checked
// after the restart like any other, so it must carry its decision.
func TestPlannedStopKeepsDecisionWithCommand(t *testing.T) {
	_, member, _, _ := signedConnectionNodes(t)
	executor := &drainedOffers{}
	member.mu.Lock()
	member.localExecutors = map[string]map[string]string{"shell:member-a": {"server_id": "id", "fingerprint": "local-executor", "public_key": "key"}}
	member.localExecutorTokens = map[string]string{"shell:member-a": "fixture"}
	owner, err := member.ensureTaskOwnerLocked()
	if err != nil {
		member.mu.Unlock()
		t.Fatal(err)
	}
	member.shellJobs["drained"] = &shellJob{ID: "drained", Server: "member-a", ReceiptTarget: "shell:member-a", Status: "queued",
		ToolName: "shell_exec", RequestKey: "request", ClientOperation: true, OwnerID: owner, Arguments: map[string]any{"cmd": "true"},
		Caller: &taskCaller{ClientID: "fixture-oauth", CallerOrigin: &executionOrigin{Source: "authenticated_mcp", ConnectionID: "fixture-oauth"}}}
	member.mu.Unlock()
	member.stageLocalDrain(executor)
	if len(executor.payloads) != 1 {
		t.Fatalf("%d commands handed over", len(executor.payloads))
	}
	var offer map[string]json.RawMessage
	if err := json.Unmarshal(executor.payloads[0], &offer); err != nil {
		t.Fatal(err)
	}
	record, err := connectionrights.Decode(offer[connectionrights.Field])
	if err != nil || !connectionrights.AllowsMachine(record, "member-a") {
		t.Fatalf("no usable decision in the offer: %v", err)
	}
}

// A poll that finds nothing new must not make the leader ask its majority, and
// a decision made a moment ago must still arrive with the very next poll.
func TestUnchangedRightsNeedNoMajority(t *testing.T) {
	writer, member, token, nodeKey := signedConnectionNodes(t)
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(t.TempDir(), "ordered.json"), writer.authLocalID)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed atomic.Int32
	writer.ordered = &orderedControl{OrderedLwwStore: store, id: writer.authLocalID, sequencePromotion: func() error {
		confirmed.Add(1)
		return nil
	}}
	poll := func(known string) (connectionRightsBundle, int32) {
		before := confirmed.Load()
		got := membershipHTTP(writer, http.MethodGet, connectionRightsPath+"?known="+known, nodeKey, nil)
		var bundle connectionRightsBundle
		if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &bundle) != nil {
			t.Fatalf("poll: %d %s", got.Code, got.Body.String())
		}
		return bundle, confirmed.Load() - before
	}
	first, asked := poll("")
	if first.Unchanged || asked == 0 {
		t.Fatalf("a full answer must be confirmed: unchanged=%v confirmations=%d", first.Unchanged, asked)
	}
	if again, asked := poll(first.Revision); !again.Unchanged || asked != 0 {
		t.Fatalf("an idle poll: unchanged=%v confirmations=%d", again.Unchanged, asked)
	}
	revokeFixtureConnection(t, writer)
	if after, asked := poll(first.Revision); after.Unchanged || asked == 0 || after.Generation <= first.Generation {
		t.Fatalf("the poll after a revocation: unchanged=%v confirmations=%d generation=%d", after.Unchanged, asked, after.Generation)
	}
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	if _, decision := member.verifySignedConnection(token); decision == admissionGranted {
		t.Fatal("the revoked connection is still admitted")
	}
}

// The revocation arrived, the access state that belongs to it did not, and the
// leader is gone. An earlier confirmation by the leader must not outweigh it.
func TestKnownRevocationBeatsRecentConfirmation(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/nodes/control-snapshot" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		writer.Handler().ServeHTTP(w, r)
	}))
	defer leader.Close()
	member.mu.Lock()
	member.nodeIdentity.WriterURL = leader.URL
	member.mu.Unlock()
	r := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if _, err := member.verifyNodeWriterBearer(r, token); err != nil {
		t.Fatalf("the leader did not confirm a live token: %v", err)
	}
	revokeFixtureConnection(t, writer)
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	if _, decision := member.verifySignedConnection(token); decision != admissionRevoked {
		t.Fatalf("decision %v, the revocation has not arrived", decision)
	}
	stopLeader(member)
	if got := leaderDownAdmission(member, token); got.Code != http.StatusUnauthorized {
		t.Fatalf("revoked connection: %d %s", got.Code, got.Body.String())
	}
}
