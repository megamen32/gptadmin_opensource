package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// slowDisk is longer than the second a peer's question about admission may take.
const slowDisk = 1300 * time.Millisecond

// commitOnSlowDisk starts the coordinator's next authority commit and keeps its
// first file from being written until release. It returns once admission closed.
func commitOnSlowDisk(t *testing.T, s *Server) (release func(), done chan error) {
	t.Helper()
	bundle := authSnapshot{Version: 1, WriterID: s.authLocalID, Generation: s.authState.Generation + 1,
		Tokens: &managedMCPTokenState{Tokens: map[string]managedMCPToken{}}, Clients: &oauthClientsState{Clients: map[string]oauthClientMetadata{}}}
	locked := filepath.Join(s.authSlotDir(1-s.authState.Slot), "mcp_tokens_state.json.lock")
	if err := ensureAuthDir(s.authBaseDir()); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuthDir(filepath.Dir(locked)); err != nil {
		t.Fatal(err)
	}
	disk := flock.New(locked)
	if held, err := disk.TryLock(); err != nil || !held {
		t.Fatal("test could not hold the disk", err)
	}
	done = make(chan error, 1)
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		done <- s.writeAuthSnapshotLocked(bundle, false)
	}()
	for deadline := time.Now().Add(time.Second); s.admissionState.Load() != nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the commit did not start")
		}
	}
	return func() { _ = disk.Unlock() }, done
}

func coordinatorServer(t *testing.T) *Server {
	t.Helper()
	s, _ := coordinatorMesh(t)
	return s
}

func coordinatorMesh(t *testing.T) (*Server, *ingressMesh) {
	t.Helper()
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{
		"a": ingressReader, "c": {Node: "c", Writer: "b", Generation: 7, Digest: "digest", Receipts: "receipts"}}}
	return ingressServer(t, mesh, "b", 7), mesh
}

// A coordinator writing new rights to a loaded disk is still the coordinator:
// its peers must keep sending requests to it.
func TestCoordinatorAnswersPeersDuringCommit(t *testing.T) {
	s := coordinatorServer(t)
	release, done := commitOnSlowDisk(t, s)
	answer := s.orderedAdmission()
	local := admit(s, "/oauth/authorize")
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if answer.Node != "b" || !answer.Writable || answer.Generation != 7 {
		t.Fatalf("peers lost the coordinator during its commit: %+v", answer)
	}
	if local.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("the coordinator's own entry closed during its commit: %d %v", local.Code, local.Header())
	}
	if after := s.orderedAdmission(); after.Generation != 8 || !after.Writable {
		t.Fatalf("the finished commit was not published: %+v", after)
	}
}

// The request itself runs only on finished rights, however long they take.
func TestRoutedRequestWaitsForCommit(t *testing.T) {
	s := coordinatorServer(t)
	release, done := commitOnSlowDisk(t, s)
	time.AfterFunc(slowDisk, release)
	var generation uint64
	handler := s.withLocalIngressReadiness(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		generation = s.admissionState.Load().Generation
		w.WriteHeader(http.StatusOK)
	}))
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
	r.Header.Set("X-GPTAdmin-Expected-Writer", "b")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || generation != 8 {
		t.Fatalf("routed request: HTTP %d on generation %d, %s", w.Code, generation, w.Body)
	}
}

// A commit that failed leaves the authority unknown. Nothing is routed by the
// old one, and nothing runs here.
func TestFailedCommitClosesAdmission(t *testing.T) {
	s := coordinatorServer(t)
	ended := s.beginAuthCommitLocked()
	if !s.orderedAdmission().Writable {
		t.Fatal("a running commit must stay routable")
	}
	ended()
	if answer := s.orderedAdmission(); answer != (orderedObservation{}) {
		t.Fatalf("a failed commit is still routed: %+v", answer)
	}
	again := s.beginAuthCommitLocked()
	if answer := s.orderedAdmission(); answer != (orderedObservation{}) {
		t.Fatalf("the retry of a failed commit is routed by old rights: %+v", answer)
	}
	again()
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
	r.Header.Set("X-GPTAdmin-Expected-Writer", "b")
	w := httptest.NewRecorder()
	s.withLocalIngressReadiness(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a request ran on unknown rights: HTTP %d", w.Code)
	}
}

// One unanswered question is not a missing coordinator while there is time to ask again.
func TestIngressAsksSilentCoordinatorAgain(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader}}
	time.AfterFunc(slowDisk, func() {
		mesh.mu.Lock()
		defer mesh.mu.Unlock()
		mesh.observations["b"] = ingressWriter
	})
	w := admit(ingressServer(t, mesh, "c", 7), "/oauth/authorize")
	if w.Header().Get("X-GPTAdmin-Writer") != "b" {
		t.Fatalf("entry closed after the first unanswered question: %d %v", w.Code, w.Header())
	}
}

// Without a coordinator any node still describes the login, and only that.
func TestLoginDescriptionNeedsNoCoordinator(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader}}
	s := ingressServer(t, mesh, "c", 7)
	for path, want := range map[string]string{oauthServerMetadataPath: "independent", oauthResourceMetadataPath + "?x=1": "independent", "/oauth/authorize": "", "/oauth/token": "", "/register": ""} {
		if got := admit(s, path).Header().Get("X-GPTAdmin-Writer"); got != want {
			t.Errorf("%s: writer %q, want %q", path, got, want)
		}
	}
	handler := s.withLocalIngressReadiness(http.HandlerFunc(s.oauthAuthorizationServer))
	for method, want := range map[string]int{http.MethodGet: http.StatusOK, http.MethodPost: http.StatusServiceUnavailable} {
		r := httptest.NewRequest(method, "https://hub.example"+oauthServerMetadataPath, nil)
		r.Header.Set("X-GPTAdmin-Expected-Writer", "independent")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: HTTP %d, want %d", method, w.Code, want)
		}
	}
}
