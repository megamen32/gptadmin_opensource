package hub

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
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
