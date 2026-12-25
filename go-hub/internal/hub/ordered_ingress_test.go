package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

func TestOrderedIngressAgreement(t *testing.T) {
	a := orderedObservation{Node: "a", Writer: "b", Generation: 7}
	b := orderedObservation{Node: "b", Writer: "b", Generation: 7, Writable: true}
	if agreedWriter(a, b) != "b" || agreedWriter(b, a) != "b" {
		t.Fatal("reader first or writer first must select b")
	}
	for _, bad := range []orderedObservation{{}, a, {Node: "b", Writer: "a", Generation: 7, Writable: true}, {Node: "b", Writer: "b", Generation: 6, Writable: true}, {Node: "b", Writer: "b", Generation: 7}} {
		if agreedWriter(a, bad) != "" {
			t.Fatal("unsafe writer admitted", bad)
		}
	}
	a.Digest = "different"
	if agreedWriter(a, b) != "" {
		t.Fatal("divergent snapshots at equal generation admitted")
	}
	a.Digest = b.Digest
	a.Writable = true
	if agreedWriter(a, b) != "" {
		t.Fatal("two writers admitted")
	}
}

// ingressMesh doubles the mesh daemon: the verified roster view, the transport
// peer list and the admission observation each member answers.
type ingressMesh struct {
	coordinator        string
	roster             []string
	peers              []string
	observations       map[string]orderedObservation
	hang               map[string]bool
	dead               map[string]bool
	firstStatusDelay   time.Duration
	firstCoordinator   string
	statusCoordinators []string
	failFirstSend      string

	mu        sync.Mutex
	asked     []string
	withdrawn []time.Duration
}

func (m *ingressMesh) signedView() json.RawMessage {
	nodes := make([]map[string]string, len(m.roster))
	for i, id := range m.roster {
		nodes[i] = map[string]string{"node_id": id}
	}
	return orderedJSON(map[string]any{"domain_id": "qa", "nodes": nodes, "format": "mesh-roster/2", "serial": 1, "issued_at": 1, "expires_at": 4102444800, "max_staleness": 4102444799})
}

func (m *ingressMesh) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/send" {
		m.send(w, r)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/status":
		time.Sleep(m.firstStatusDelay)
		m.firstStatusDelay = 0
		alive := make(map[string]any, len(m.roster))
		for _, id := range m.roster {
			alive[id] = map[string]any{"status": "alive"}
			if m.dead[id] {
				alive[id] = map[string]any{"status": "dead"}
			}
		}
		owner := m.coordinator
		if len(m.statusCoordinators) > 0 {
			owner, m.statusCoordinators = m.statusCoordinators[0], m.statusCoordinators[1:]
		}
		if m.firstCoordinator != "" {
			owner, m.firstCoordinator = m.firstCoordinator, ""
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"owners":      map[string]any{"coordinator": map[string]any{"owner_node_id": owner}},
			"alive_table": alive,
			"roster":      m.signedView(),
		})
	case "/v1/withdraw":
		var request struct {
			For int64 `json:"for_ms"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		m.withdrawn = append(m.withdrawn, time.Duration(request.For)*time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "/v1/peers":
		_ = json.NewEncoder(w).Encode(map[string]any{"peers": m.peers})
	default:
		http.NotFound(w, r)
	}
}

func (m *ingressMesh) send(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Peer, Service string
		Body          json.RawMessage
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.Service != "gptadmin-control" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ask map[string]orderedWriteVote
	if json.Unmarshal(request.Body, &ask) == nil && ask[orderedVoteKey].Writer != "" {
		m.vote(w, request.Peer, ask[orderedVoteKey])
		return
	}
	if string(request.Body) != `"ordered-admission-v1"` {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.asked = append(m.asked, request.Peer)
	if request.Peer == m.failFirstSend {
		m.failFirstSend = ""
		m.mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	remote, known := m.observations[request.Peer]
	remote.Roster = sha256Hex(m.signedView())
	hang := m.hang[request.Peer]
	m.mu.Unlock()
	switch {
	case hang:
		<-r.Context().Done()
	case !known:
		w.WriteHeader(http.StatusBadGateway)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(remote)
	}
}

// vote is a member's answer to the coordinator's majority question.
func (m *ingressMesh) vote(w http.ResponseWriter, peer string, vote orderedWriteVote) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reader := m.observations[peer]
	reader.Roster = vote.Authority.Roster
	if m.coordinator != vote.Writer || agreementRefusal(vote.Authority, reader) != "" {
		_, _ = w.Write([]byte("false"))
		return
	}
	_ = json.NewEncoder(w).Encode(orderedWriteAck{Node: peer, Vote: vote})
}

func (m *ingressMesh) elect(coordinator string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.coordinator = coordinator
}

func (m *ingressMesh) askedPeers() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.asked...)
}

func ingressServer(t *testing.T, mesh *ingressMesh, local string, generation uint64) *Server {
	t.Helper()
	directory := shortSocketDir(t)
	socket := filepath.Join(directory, "core.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	daemon := &http.Server{Handler: http.HandlerFunc(mesh.serve)}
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
	status := filepath.Join(directory, "owner-status.json")
	document := `{"roles":{"coordinator":{"owner_node_id":"` + mesh.coordinator + `"}}}`
	if err := os.WriteFile(status, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.AuthMode = "reader"
	cfg.ConfigDir = t.TempDir()
	s := &Server{
		cfg:             cfg,
		ordered:         &orderedControl{id: local, statusFile: status, mesh: client},
		authInitialized: true,
		authLocalID:     local,
		authState:       authSnapshotState{WriterID: mesh.coordinator, Generation: generation, Digest: "digest", ClientAccessDigest: "receipts"},
	}
	s.publishAdmissionLocked()
	return s
}

// admit sends the nginx auth_request the way the loopback resolver does.
func admit(s *Server, original string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_gptadmin/ingress-readyz?role=coordinator", nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-GPTAdmin-Original-URI", original)
	w := httptest.NewRecorder()
	s.withLocalIngressReadiness(http.NotFoundHandler()).ServeHTTP(w, r)
	return w
}

var (
	ingressWriter = orderedObservation{Node: "b", Writer: "b", Generation: 7, Digest: "digest", Receipts: "receipts", Writable: true}
	ingressReader = orderedObservation{Node: "a", Writer: "b", Generation: 7, Digest: "digest", Receipts: "receipts"}
	ingressRoster = []string{"a", "b", "c"}
)

// The writer may be any signed roster member: the local reader c, the writer b
// and the reader a form one roster, and neither a nor c is the writer.
func TestOrderedIngressRecoversLostWriterWitness(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, failFirstSend: "b",
		observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
	if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("writer witness lost: HTTP %d probes %v", w.Code, mesh.askedPeers())
	}
}

func TestOrderedIngressAdmitsAnyRosterWriter(t *testing.T) {
	for _, query := range []string{"role=coordinator", "role=coordinator&peer=a"} {
		mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_gptadmin/ingress-readyz?"+query, nil)
		r.RemoteAddr = "127.0.0.1:4000"
		w := httptest.NewRecorder()
		ingressServer(t, mesh, "c", 7).withLocalIngressReadiness(http.NotFoundHandler()).ServeHTTP(w, r)
		if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
			t.Errorf("roster writer b refused for %q: %d %q", query, w.Code, w.Header().Get("X-GPTAdmin-Writer"))
		}
	}
}

// A member that does not answer must not delay the two that agree: the third
// roster member may be down during a succession, exactly when ingress matters.
func TestOrderedIngressStopsAtTwoAgreeingMembers(t *testing.T) {
	for name, mesh := range map[string]*ingressMesh{
		"remote writer, the other member is silent": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}, hang: map[string]bool{"a": true}},
		"local writer": {coordinator: "c", roster: ingressRoster, hang: map[string]bool{"b": true}, observations: map[string]orderedObservation{
			"a": {Node: "a", Writer: "c", Generation: 7, Digest: "digest", Receipts: "receipts"}}},
	} {
		started := time.Now()
		w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
		// A remote writer waits for the last member's answer (a reader ahead of
		// it must be heard); the local writer does not.
		bound := 2600 * time.Millisecond
		if mesh.coordinator == "c" {
			bound = 1500 * time.Millisecond
		}
		if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != mesh.coordinator || time.Since(started) > bound {
			t.Fatalf("%s: want 204 %s within %s, got %d %q after %s", name, mesh.coordinator, bound, w.Code, w.Header().Get("X-GPTAdmin-Writer"), time.Since(started))
		}
	}
}

func TestOrderedIngressReservesFinalCheckAfterSlowLocalView(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, firstStatusDelay: 700 * time.Millisecond,
		observations: map[string]orderedObservation{"b": ingressWriter}, hang: map[string]bool{"a": true}}
	w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
	if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("agreed writer lost while waiting on offline peer: %d %s", w.Code, w.Body.String())
	}
}

func TestOrderedIngressConcurrentRequestsWithOfflineMember(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}, hang: map[string]bool{"a": true}}
	s := ingressServer(t, mesh, "c", 7)
	results := make(chan int, 16)
	for range cap(results) {
		go func() { results <- admit(s, "/admin/api/state").Code }()
	}
	failed := 0
	for range cap(results) {
		if <-results != http.StatusNoContent {
			failed++
		}
	}
	if failed != 0 {
		t.Fatalf("offline member starved %d concurrent requests", failed)
	}
}

func TestOrderedIngressSnapshotDeadline(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 6)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markAuthPendingLocked()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r := ingressRequest("").WithContext(ctx)
	r.Header.Set("X-GPTAdmin-Original-URI", "/oauth/token")
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.withLocalIngressReadiness(http.NotFoundHandler()).ServeHTTP(w, r)
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusForbidden || ctx.Err() == nil {
			t.Fatalf("expected refusal at deadline, got %d (%v)", code, ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot blocked ingress past the request deadline")
	}
}

func TestOrderedIngressSkipsDeadPeerWithoutShrinkingRoster(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, dead: map[string]bool{"a": true}, observations: map[string]orderedObservation{"b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 7)
	group, _, reason := s.ordered.liveElection(context.Background())
	if reason != "" || len(group.ids) != 3 || !group.dead["a"] {
		t.Fatalf("lost signed member or liveness: %+v %s", group, reason)
	}
	if code := admit(s, "/oauth/token").Code; code != http.StatusNoContent {
		t.Fatalf("two witnesses should agree: %d", code)
	}
	if peers := mesh.askedPeers(); len(peers) != 1 || peers[0] != "b" {
		t.Fatalf("unexpected witness requests: %v", peers)
	}
}

func TestOrderedRefreshDuringReaderSnapshot(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 6)
	s.mu.Lock()
	s.markAuthPendingLocked()
	done := make(chan int, 1)
	go func() { done <- admit(s, "/oauth/token").Code }()
	select {
	case code := <-done:
		s.mu.Unlock()
		t.Fatalf("refresh resolved before the reader committed its snapshot: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	s.authState.Pending = false
	s.authState.Generation = 7
	s.publishAdmissionLocked()
	s.mu.Unlock()
	if code := <-done; code != http.StatusNoContent {
		t.Fatalf("refresh refused after reader committed: %d", code)
	}
}

func TestOrderedIngressDuringTaskCommit(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 7)
	// Task commits hold the server lock across SQLite fsync.
	s.mu.Lock()
	defer s.mu.Unlock()
	done := make(chan int, 1)
	go func() { done <- admit(s, "/admin/api/state").Code }()
	select {
	case code := <-done:
		if code != http.StatusNoContent {
			t.Fatalf("admission returned %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("unrelated task commit blocked the mesh witness")
	}
}

func TestOrderedIngressWithdrawsWitnessOnFenceAndClose(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter}}
	for _, closeRuntime := range []bool{false, true} {
		s := ingressServer(t, mesh, "c", 7)
		if admit(s, "/admin/api/state").Code != http.StatusNoContent {
			t.Fatal("initial writer missing")
		}
		if closeRuntime {
			s.nodeConns = newNodeConnRegistry()
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			s.mu.Lock()
			s.markAuthPendingLocked()
			s.mu.Unlock()
		}
		if w := admit(s, "/admin/api/state"); w.Code != http.StatusForbidden || w.Header().Get("X-GPTAdmin-Writer") != "" {
			t.Fatalf("stale authority admitted after close=%v: %d", closeRuntime, w.Code)
		}
	}
}

func TestOrderedIngressRefusesUnsafeRoster(t *testing.T) {
	for name, mesh := range map[string]*ingressMesh{
		"split brain": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{
			"a": ingressReader, "b": {Node: "b", Writer: "a", Generation: 7, Digest: "digest", Receipts: "receipts"}}},
		"writer behind the local generation": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{
			"a": ingressReader, "b": {Node: "b", Writer: "b", Generation: 6, Digest: "digest", Receipts: "receipts", Writable: true}}},
		"reply names a node outside the roster": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{
			"a": {Node: "x", Writer: "x", Generation: 7, Digest: "digest", Receipts: "receipts", Writable: true}, "b": {Node: "b", Writer: "x", Generation: 7, Digest: "digest", Receipts: "receipts"}}},
		"only readers answer": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader}, hang: map[string]bool{"b": true}},
	} {
		w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
		if w.Code != http.StatusForbidden || w.Header().Get("X-GPTAdmin-Writer") != "" {
			t.Fatalf("%s: unsafe roster admitted: %d %q", name, w.Code, w.Header().Get("X-GPTAdmin-Writer"))
		}
	}
}

// The answer for a remote writer does not depend on the order of the replies:
// the resolver waits for every member, so a reader ahead of the writer blocks
// it whichever reply arrives first. A local writer is its own authority and
// is not delayed by a member that stays silent.
func TestOrderedIngressDecisionDoesNotDependOnReplyOrder(t *testing.T) {
	ahead := orderedObservation{Node: "c", Writer: "b", Generation: 8, Digest: "digest", Receipts: "receipts"}
	for name, mesh := range map[string]*ingressMesh{
		"reader ahead of the remote writer, the other member silent": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter, "c": ahead}, hang: map[string]bool{"a": true}},
		"reader ahead of the remote writer, everyone answers":        {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"b": ingressWriter, "c": ahead}},
	} {
		w := admit(ingressServer(t, mesh, "a", 7), "/admin/api/state")
		if w.Code != http.StatusForbidden || w.Header().Get("X-GPTAdmin-Writer") != "" {
			t.Fatalf("%s: writer behind a newer reader admitted: %d %q", name, w.Code, w.Header().Get("X-GPTAdmin-Writer"))
		}
	}
	mesh := &ingressMesh{coordinator: "c", roster: ingressRoster, hang: map[string]bool{"b": true}, observations: map[string]orderedObservation{
		"a": {Node: "a", Writer: "c", Generation: 7, Digest: "digest", Receipts: "receipts"}}}
	started := time.Now()
	if w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state"); w.Code != http.StatusNoContent || time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("silent third member delayed the local writer: %d after %s", w.Code, time.Since(started))
	}
}

// Two remote members may agree on a writer that lags the local authority or
// carries a different one: the local reader refused that before, and still does.
func TestOrderedIngressRefusesWriterBehindLocalGeneration(t *testing.T) {
	for name, mesh := range map[string]*ingressMesh{
		"writer behind the local generation": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}},
		"writer ahead with a different digest": {coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{
			"a": ingressReader, "b": {Node: "b", Writer: "b", Generation: 8, Digest: "other", Receipts: "receipts", Writable: true}}},
	} {
		w := admit(ingressServer(t, mesh, "c", 8), "/admin/api/state")
		if w.Code != http.StatusForbidden || w.Header().Get("X-GPTAdmin-Writer") != "" {
			t.Fatalf("%s: writer not agreed with the local authority admitted: %d %q", name, w.Code, w.Header().Get("X-GPTAdmin-Writer"))
		}
	}
}

// The transport may list a peer the operator never signed. Only the roster is
// asked; reachability of another node is not authority.
func TestOrderedIngressIgnoresNonRosterTransportPeer(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, peers: []string{"a", "b", "x"}, hang: map[string]bool{"x": true},
		observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
	if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("transport peer list changed the roster decision: %d %q", w.Code, w.Header().Get("X-GPTAdmin-Writer"))
	}
	for _, peer := range mesh.askedPeers() {
		if peer == "x" {
			t.Fatal("node outside the signed roster was asked for admission")
		}
	}
}

func TestOrderedIngressRecoversDuringCoordinatorTransition(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", firstCoordinator: "a", roster: ingressRoster,
		observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	w := admit(ingressServer(t, mesh, "c", 7), "/mcp")
	if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("transient disagreement sent MCP to %q (HTTP %d)", w.Header().Get("X-GPTAdmin-Writer"), w.Code)
	}
}
func TestOrderedIngressRecoversWhenCoordinatorChangesAfterAdmission(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", statusCoordinators: []string{"b", "a"}, roster: ingressRoster,
		observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	w := admit(ingressServer(t, mesh, "c", 7), "/admin/api/state")
	if w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("transition after admission refused settled writer: HTTP %d, reason %q", w.Code, w.Header().Get("X-GPTAdmin-Writer-Reason"))
	}
}

func TestOrderedIngressKeepsIndependentAndLoopbackContracts(t *testing.T) {
	s := ingressServer(t, &ingressMesh{coordinator: "b", roster: ingressRoster}, "c", 7)
	if w := admit(s, "/mcp?x=1"); w.Code != http.StatusNoContent || w.Header().Get("X-GPTAdmin-Writer") != "independent" {
		t.Fatalf("disagreement must keep the restricted independent route: %d %q", w.Code, w.Header().Get("X-GPTAdmin-Writer"))
	}
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/_gptadmin/ingress-readyz?role=coordinator", nil)
	r.RemoteAddr = "192.0.2.9:4000"
	w := httptest.NewRecorder()
	s.withLocalIngressReadiness(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("admission resolver answered a non-loopback caller: %d", w.Code)
	}
}

func TestOrderedIngressIndependentResourceReceipt(t *testing.T) {
	s := ingressServer(t, &ingressMesh{coordinator: "b", roster: ingressRoster}, "c", 7)
	s.localExecutors = map[string]map[string]string{"shell:c": {"server_id": "id", "public_key": "key", "fingerprint": "pin"}}
	s.localExecutorTokens = map[string]string{"shell:c": "local"}
	s.shellJobs = map[string]*shellJob{
		"sample": {ID: "sample", Server: "c", ToolName: systemResourceSummaryTool, ReceiptTarget: "shell:c"},
		"remote": {ID: "remote", Server: "a", ToolName: systemResourceSummaryTool, ReceiptTarget: "shell:a"},
		"other":  {ID: "other", Server: "c", ToolName: "shell_exec", ReceiptTarget: "shell:c"},
	}
	local, _ := encodeOwnerHandle("task", "c", "local")
	foreign, _ := encodeOwnerHandle("task", "a", "foreign")
	for _, id := range []string{local, foreign} {
		s.shellJobs[id] = &shellJob{ID: id, Server: "c", ToolName: systemResourceSummaryTool, ReceiptTarget: "shell:c"}
	}
	for _, suffix := range []string{local, foreign, "sample?detail=full", "sample?ack=1", "remote", "other", "unknown"} {
		path := "/mcp-relay/job/" + suffix
		if admit(s, path).Header().Get("X-GPTAdmin-Writer") != "independent" {
			t.Fatal("no independent receipt route")
		}
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-GPTAdmin-Expected-Writer", "independent")
		w := httptest.NewRecorder()
		s.withLocalIngressReadiness(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, r)
		want := http.StatusServiceUnavailable
		if suffix == local || suffix == "sample?detail=full" {
			want = http.StatusNoContent
		}
		if w.Code != want {
			t.Fatalf("%s: status %d", suffix, w.Code)
		}
	}
}

func TestAgreeRosterWriter(t *testing.T) {
	local := orderedObservation{Node: "c", Writer: "b", Generation: 7, Digest: "digest", Receipts: "receipts"}
	outside := []orderedObservation{{Node: "x", Writer: "x", Generation: 7, Writable: true}, {Node: "a", Writer: "x", Generation: 7}}
	for name, tc := range map[string]struct {
		local   orderedObservation
		remotes []orderedObservation
		roster  []string
		want    string
	}{
		"remote writer with local witness":  {local, []orderedObservation{ingressWriter}, ingressRoster, "b"},
		"remote writer with remote witness": {local, []orderedObservation{ingressReader, ingressWriter}, ingressRoster, "b"},
		// The local reader must agree with every non-writable member: a writer
		// behind the local generation is refused even when two remote members
		// agree on it (the single-peer path refused it before).
		"local writer with one witness": {orderedObservation{Node: "c", Writer: "c", Generation: 7, Digest: "digest", Receipts: "receipts", Writable: true},
			[]orderedObservation{{Node: "a", Writer: "c", Generation: 7, Digest: "digest", Receipts: "receipts"}}, ingressRoster, "c"},
		"repeated reader is still one reader":  {local, []orderedObservation{ingressReader, ingressReader}, ingressRoster, ""},
		"witness of a node outside the roster": {local, outside, ingressRoster, ""},
		"local node outside the roster":        {local, []orderedObservation{ingressWriter}, []string{"a", "b", "x"}, ""},
		"remote impersonating the local node": {local, []orderedObservation{
			{Node: "c", Writer: "c", Generation: 7, Writable: true}, {Node: "a", Writer: "c", Generation: 7}}, ingressRoster, ""},
	} {
		if got := agreeRosterWriter(tc.local, tc.remotes, tc.roster); got != tc.want {
			t.Fatalf("%s: agreeRosterWriter = %q, want %q", name, got, tc.want)
		}
	}
}
