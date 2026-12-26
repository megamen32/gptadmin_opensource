package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// refreshCoordinator is a coordinator whose two neighbours confirm control
// records and know nothing else. It reports every kind of request they got.
func refreshCoordinator(t *testing.T) (*Server, func() []string) {
	t.Helper()
	mesh := &ingressMesh{coordinator: "mesh-a", roster: []string{"mesh-a", "mesh-b", "mesh-c"}}
	directory := shortSocketDir(t)
	socket := filepath.Join(directory, "core.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []string
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/send" {
			mesh.serve(w, r)
			return
		}
		var request struct {
			Peer string
			Body map[string]json.RawMessage
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		mu.Lock()
		for kind := range request.Body {
			asked = append(asked, kind)
		}
		mu.Unlock()
		var vote orderedWriteVote
		if json.Unmarshal(request.Body[orderedVoteKey], &vote) != nil {
			_, _ = w.Write([]byte("false"))
			return
		}
		_, _ = w.Write(orderedJSON(orderedWriteAck{Node: request.Peer, Vote: vote}))
	})}
	served := make(chan struct{})
	go func() {
		_ = daemon.Serve(listener)
		close(served)
	}()
	t.Cleanup(func() {
		_ = daemon.Close()
		<-served
	})
	client, err := meshcore.New(socket)
	if err != nil {
		t.Fatal(err)
	}
	mirror := filepath.Join(directory, "status.json")
	if err := os.WriteFile(mirror, []byte(`{"roles":{"coordinator":{"owner_node_id":"mesh-a"}},"candidates":{"mesh-a":{},"mesh-b":{},"mesh-c":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://qa.test", MCPResource: "https://qa.test/mcp"})
	t.Cleanup(func() { _ = s.Close() })
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(s.cfg.ConfigDir, "ordered-control.json"), "mesh-a")
	if err != nil {
		t.Fatal(err)
	}
	s.ordered = &orderedControl{OrderedLwwStore: store, id: "mesh-a", statusFile: mirror, mesh: client}
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		slices.Sort(asked)
		return slices.Compact(slices.Clone(asked))
	}
}

// The refresh token is an ordinary control record: the coordinator writes it
// once under the majority check and asks the neighbours nothing about it.
func TestRefreshAsksNeighboursOnlyToConfirmTheWrite(t *testing.T) {
	s, asked := refreshCoordinator(t)
	const client = "qa"
	token, _, err := s.issueOAuthRefreshToken(client, s.cfg.MCPResource, "gptadmin.read")
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.lookupOAuthRefresh(token, client, s.cfg.MCPResource)
	if err != nil {
		t.Fatalf("a valid sign-in was refused: %v", err)
	}
	fresh, next, err := newOAuthRefreshToken(client, record.Audience, record.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.commitOAuthRefresh(token, record, &next); err != nil {
		t.Fatalf("the refresh was refused: %v", err)
	}
	if kinds := asked(); !slices.Equal(kinds, []string{orderedVoteKey}) {
		t.Fatalf("neighbours were asked %v, want only %s", kinds, orderedVoteKey)
	}

	// One refresh token still works once.
	if _, err := s.lookupOAuthRefresh(token, client, s.cfg.MCPResource); err == nil {
		t.Fatal("a spent refresh token was accepted")
	}
	again := next
	again.ID = newID()
	if err := s.commitOAuthRefresh(token, record, &again); err == nil {
		t.Fatal("a spent refresh token was exchanged a second time")
	}
	if _, err := s.lookupOAuthRefresh(fresh, client, s.cfg.MCPResource); err != nil {
		t.Fatalf("the new refresh token is not accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.ConfigDir, "oauth-rotation")); !os.IsNotExist(err) {
		t.Fatalf("the refresh left a separate agreement on disk: %v", err)
	}
}

// refreshOnce exchanges the token the way the token endpoint does.
func refreshOnce(t *testing.T, s *Server, client, token string) string {
	t.Helper()
	record, err := s.lookupOAuthRefresh(token, client, s.cfg.MCPResource)
	if err != nil {
		t.Fatalf("the sign-in was refused: %v", err)
	}
	fresh, next, err := newOAuthRefreshToken(client, record.Audience, record.Scope, s.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.commitOAuthRefresh(token, record, &next); err != nil {
		t.Fatalf("the refresh was refused: %v", err)
	}
	return fresh
}

// refreshPair is the enrolled writer and a Hub that leads while it is away.
// Both start with one sign-in from the writer's access snapshot.
func refreshPair(t *testing.T, client string) (writer, temporary *Server, token string) {
	t.Helper()
	writer, _ = refreshCoordinator(t)
	temporary, _ = refreshCoordinator(t)
	token, _, err := writer.issueOAuthRefreshToken(client, writer.cfg.MCPResource, "gptadmin.read")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(writer.managedMCPStatePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(temporary.managedMCPStatePath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return writer, temporary, token
}

func exchangeRecords(t *testing.T, a, b *Server) {
	t.Helper()
	if err := quorum.AntiEntropy(context.Background(), a.ordered.OrderedLwwStore, b.ordered.OrderedLwwStore); err != nil {
		t.Fatal(err)
	}
}

// The access snapshot never travels back to the enrolled writer. The sign-in
// refreshed while it was away must still work there, and only the last one.
func TestRefreshOnTemporaryCoordinatorWorksOnTheReturnedWriter(t *testing.T) {
	const client = "qa"
	writer, temporary, first := refreshPair(t, client)
	second := refreshOnce(t, temporary, client, first)
	third := refreshOnce(t, temporary, client, second)
	exchangeRecords(t, writer, temporary)
	for _, spent := range []string{first, second} {
		if _, err := writer.lookupOAuthRefresh(spent, client, writer.cfg.MCPResource); err == nil {
			t.Fatal("a token spent on the other Hub was accepted")
		}
	}
	here, err := writer.lookupOAuthRefresh(third, client, writer.cfg.MCPResource)
	if err != nil {
		t.Fatalf("the sign-in was lost with the role: %v", err)
	}
	there, err := temporary.lookupOAuthRefresh(third, client, writer.cfg.MCPResource)
	if err != nil || stableManagedConnectionID(here) != stableManagedConnectionID(there) || here.Scope != there.Scope {
		t.Fatalf("the connection changed with the role: %+v %+v %v", here, there, err)
	}
	fourth := refreshOnce(t, writer, client, third)
	exchangeRecords(t, writer, temporary)
	if _, err := temporary.lookupOAuthRefresh(fourth, client, writer.cfg.MCPResource); err != nil {
		t.Fatalf("the way back is missing: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(writer.cfg.ConfigDir, "ordered-control.json"))
	if err != nil || bytes.Contains(raw, []byte(fourth)) || bytes.Contains(raw, []byte(third)) {
		t.Fatalf("a shared record holds a token: %v", err)
	}
}

func TestSharedRefreshDoesNotRestoreARevokedConnection(t *testing.T) {
	const client = "qa"
	writer, temporary, first := refreshPair(t, client)
	second := refreshOnce(t, temporary, client, first)
	record, err := writer.lookupOAuthRefresh(first, client, writer.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	writer.mu.Lock()
	record.RevokedAt = writer.now().Unix()
	writer.managedMCP[record.ID] = record
	err = writer.saveManagedMCPStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	exchangeRecords(t, writer, temporary)
	if _, err := writer.lookupOAuthRefresh(second, client, writer.cfg.MCPResource); err == nil {
		t.Fatal("a refresh on another Hub brought a revoked connection back")
	}
}

// The previous version kept its agreement in files. Two refreshes in one
// second, read in any order, still end in the last one.
func TestRefreshAgreedByThePreviousVersionSurvivesTheUpdate(t *testing.T) {
	const client = "qa"
	writer, neighbour, first := refreshPair(t, client)
	record, err := writer.lookupOAuthRefresh(first, client, writer.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(neighbour.cfg.ConfigDir, "oauth-rotation")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	previous, last := record, ""
	for range 3 {
		token, next, err := newOAuthRefreshToken(client, record.Audience, record.Scope, time.Unix(record.IssuedAt, 0))
		if err != nil {
			t.Fatal(err)
		}
		step := refreshStep{previous.TokenDigest, next.ID, next.TokenDigest, next.IssuedAt, next.ExpiresAt}
		state := refreshState{Promise: "1", Commit: &refreshCertificate{Proposal: refreshProposal{Step: step}}}
		if err := os.WriteFile(filepath.Join(folder, step.Previous+".json"), orderedJSON(state), 0o600); err != nil {
			t.Fatal(err)
		}
		previous, last = next, token
	}
	if err := neighbour.loadManagedMCPState(); err != nil {
		t.Fatal(err)
	}
	neighbour.importPreviousRefreshFolder()
	neighbour.importPreviousRefreshFolder() // every start until the folder goes
	exchangeRecords(t, writer, neighbour)
	if _, err := writer.lookupOAuthRefresh(last, client, writer.cfg.MCPResource); err != nil {
		t.Fatalf("the update lost a sign-in: %v", err)
	}
}

// A coordinator of the previous version accepts these answers: it checks the
// proof of each phase and the vote with the shared secret.
func TestPreviousCoordinatorStillGetsItsAnswers(t *testing.T) {
	s, _ := refreshCoordinator(t)
	group, writer, reason := s.ordered.liveElection(context.Background())
	if reason != "" || writer != "mesh-a" {
		t.Fatal(writer, reason)
	}
	s.ordered = &orderedControl{id: "mesh-b", statusFile: s.ordered.statusFile, mesh: s.ordered.mesh} // a neighbour
	now := time.Now().Unix()
	proposal := refreshProposal{Roster: group.fingerprint, Writer: writer, Ballot: "1", Members: group.ids,
		Step: refreshStep{Previous: sha256Hex([]byte("old")), ID: "next", Digest: sha256Hex([]byte("new")), Issued: now, Expires: now + 100}}
	for _, phase := range []string{"read", "prepare", "accept"} {
		q := refreshRequest{Phase: phase, Challenge: "c", Proposal: proposal}
		reply, ok := s.answerPreviousRefresh(writer, q).(refreshReply)
		if !ok || !hmac.Equal(reply.Proof, s.refreshMAC("reply", "mesh-b", q, reply.State, reply.Vote)) || reply.State.Commit != nil {
			t.Fatalf("%s is not proved: %+v", phase, reply)
		}
		if voted := hmac.Equal(reply.Vote, s.refreshMAC("accepted", "mesh-b", proposal)); voted != (phase == "accept") {
			t.Fatalf("%s: vote %t", phase, voted)
		}
	}
	if s.answerPreviousRefresh(writer, refreshRequest{Phase: "commit", Proposal: proposal}) != true {
		t.Fatal("the commit was refused")
	}
	if s.answerPreviousRefresh("mesh-c", refreshRequest{Phase: "accept", Proposal: proposal}) != false {
		t.Fatal("a Hub that does not lead got a vote")
	}
}

// The enrolled writer can still run the previous version when it returns. It
// learns a refresh only from a certificate, which it checks field by field.
func TestPreviousWriterLearnsARefreshItMissed(t *testing.T) {
	const client = "qa"
	writer, temporary, first := refreshPair(t, client)
	missed, err := writer.lookupOAuthRefresh(first, client, writer.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	last := refreshOnce(t, temporary, client, refreshOnce(t, temporary, client, first))
	group, leader, reason := temporary.ordered.liveElection(context.Background())
	if reason != "" {
		t.Fatal(reason)
	}
	temporary.ordered.id = "mesh-b"
	read := func(previous string) *refreshCertificate {
		t.Helper()
		reply, ok := temporary.answerPreviousRefresh(leader, refreshRequest{Phase: "read", Challenge: "c",
			Proposal: refreshProposal{Roster: group.fingerprint, Writer: leader, Members: group.ids, Step: refreshStep{Previous: previous}}}).(refreshReply)
		if !ok {
			t.Fatal("no answer")
		}
		return reply.State.Commit
	}
	c := read(missed.TokenDigest)
	if c == nil || c.Proposal.Step.Previous != missed.TokenDigest || c.Proposal.Step.Digest != sha256Hex([]byte(last)) ||
		c.Proposal.Step.Expires <= c.Proposal.Step.Issued || c.Proposal.Ballot == "" || c.Proposal.Writer != leader || len(c.Votes) != len(group.ids) {
		t.Fatalf("the missed refresh is not named: %+v", c)
	}
	for id, vote := range c.Votes {
		if !hmac.Equal(vote, writer.refreshMAC("accepted", id, c.Proposal)) {
			t.Fatalf("the vote of %s does not hold", id)
		}
	}
	if c := read(sha256Hex([]byte(last))); c != nil {
		t.Fatalf("the last token has a successor: %+v", c)
	}
}

// The expiry of the first token says nothing about the later ones.
func TestSharedRefreshOutlivesTheFirstToken(t *testing.T) {
	const client = "qa"
	writer, temporary, first := refreshPair(t, client)
	last := refreshOnce(t, temporary, client, refreshOnce(t, temporary, client, first))
	writer.mu.Lock()
	for id, record := range writer.managedMCP {
		record.ExpiresAt = record.IssuedAt + 1
		writer.managedMCP[id] = record
	}
	err := writer.saveManagedMCPStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	exchangeRecords(t, writer, temporary)
	if _, err := writer.lookupOAuthRefresh(last, client, writer.cfg.MCPResource); err != nil {
		t.Fatalf("a valid sign-in was refused: %v", err)
	}
}
