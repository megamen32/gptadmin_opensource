package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func waitingSince(s *Server, ago time.Duration) {
	started := time.Now().Add(-ago)
	s.stateLocks.since.Store(&started)
}

func routedTo(s *Server, writer, method, path string) (code int, took time.Duration) {
	r := httptest.NewRequest(method, "https://hub.example"+path, nil)
	r.Header.Set("X-GPTAdmin-Expected-Writer", writer)
	w := httptest.NewRecorder()
	started := time.Now()
	s.withLocalIngressReadiness(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })).ServeHTTP(w, r)
	return w.Code, time.Since(started)
}

// A coordinator whose disk stopped still answers its peers from memory. It must
// stop calling itself one, or every request is sent there to hang.
func TestCoordinatorOnStoppedDiskIsNotOffered(t *testing.T) {
	s := coordinatorServer(t)
	waitingSince(s, orderedStatePatience/2)
	if answer := s.orderedAdmission(); !answer.Writable {
		t.Fatalf("a slow commit already lost the coordinator: %+v", answer)
	}
	waitingSince(s, orderedStatePatience+time.Second)
	if answer := s.orderedAdmission(); answer.Writable || answer.Node != "b" {
		t.Fatalf("a stopped coordinator must say that it cannot serve: %+v", answer)
	}
	if got := admit(s, "/oauth/authorize").Header().Get("X-GPTAdmin-Writer"); got != "" {
		t.Fatalf("its own entry still routes to %q", got)
	}
	s.stateLocks.since.Store(nil)
	if answer := s.orderedAdmission(); !answer.Writable {
		t.Fatalf("the coordinator did not return with its disk: %+v", answer)
	}
}

// A member that does not coordinate states what it knows even on a stopped
// disk: it writes nothing for the request it routes.
func TestReaderOnStoppedDiskKeepsRouting(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader, "b": ingressWriter}}
	s := ingressServer(t, mesh, "c", 7)
	waitingSince(s, time.Minute)
	if got := admit(s, "/oauth/authorize").Header().Get("X-GPTAdmin-Writer"); got != "b" {
		t.Fatalf("entry closed with a healthy coordinator: %q", got)
	}
}

// Its answer ends the question: nobody waits out the resolver budget.
func TestEntryPassesStoppedCoordinatorQuickly(t *testing.T) {
	stopped := ingressWriter
	stopped.Writable = false
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster, observations: map[string]orderedObservation{"a": ingressReader, "b": stopped}}
	s := ingressServer(t, mesh, "c", 7)
	started := time.Now()
	for path, want := range map[string]string{"/mcp": "independent", "/oauth/token": ""} {
		if got := admit(s, path).Header().Get("X-GPTAdmin-Writer"); got != want {
			t.Errorf("%s: writer %q, want %q", path, got, want)
		}
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("the entry waited %s for a coordinator that had answered", took)
	}
}

// Requests already routed there are refused before they run, not held.
func TestStoppedCoordinatorRefusesRoutedRequest(t *testing.T) {
	s := coordinatorServer(t)
	waitingSince(s, orderedStatePatience-slowDisk)
	time.AfterFunc(slowDisk/2, func() { s.stateLocks.since.Store(nil) })
	if code, _ := routedTo(s, "b", http.MethodPost, "/oauth/token"); code != http.StatusOK {
		t.Fatalf("a request did not wait for a slow disk: HTTP %d", code)
	}
	waitingSince(s, stateLockGrace)
	code, took := routedTo(s, "b", http.MethodPost, "/oauth/token")
	if code != http.StatusServiceUnavailable || took > orderedStatePatience+time.Second {
		t.Fatalf("a stopped disk: HTTP %d after %s", code, took)
	}
}

func TestStallDecision(t *testing.T) {
	const grace, patience = 250 * time.Millisecond, 5 * time.Second
	for _, row := range []struct {
		name            string
		lockWait, spent time.Duration
		want            stallAnswer
	}{
		{"free locks", 0, 0, stallPass},
		{"an ordinary wait", grace, 0, stallPass},
		{"a slow commit", grace + 1, 0, stallHold},
		{"a disk stopped long ago still gets one wait", time.Minute, 0, stallHold},
		{"the last moment", time.Minute, patience - 1, stallHold},
		{"patience is over", grace + 1, patience, stallRefuse},
		{"the disk returned in time", 0, patience, stallPass},
	} {
		if got := stallDecision(row.lockWait, row.spent, grace, patience); got != row.want {
			t.Errorf("%s: %d, want %d", row.name, got, row.want)
		}
	}
}

func TestLockWatchMeasuresHeldLock(t *testing.T) {
	s := &Server{}
	s.mu.Lock()
	go s.stateLocks.watch(t.Context(), time.Millisecond, s.takeStateLocks)
	time.Sleep(50 * time.Millisecond)
	if waited := s.stateLocks.waited(time.Now()); waited < 30*time.Millisecond {
		t.Fatalf("a held lock was not noticed: %s", waited)
	}
	s.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	if waited := s.stateLocks.waited(time.Now()); waited > 15*time.Millisecond {
		t.Fatalf("a free lock still counts as held: %s", waited)
	}
}

// The login description touches no state, no peer and no coordinator.
func TestLoginDescriptionIgnoresStoppedDisk(t *testing.T) {
	mesh := &ingressMesh{coordinator: "b", roster: ingressRoster}
	s := ingressServer(t, mesh, "c", 7)
	handler := s.Handler()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, path := range []string{oauthServerMetadataPath, oauthResourceMetadataPath} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
			done := make(chan int, 1)
			go func() {
				if got := admit(s, path).Header().Get("X-GPTAdmin-Writer"); got != "independent" {
					done <- 0
					return
				}
				r := httptest.NewRequest(method, "https://hub.example"+path, nil)
				r.Header.Set("X-GPTAdmin-Expected-Writer", "independent")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				done <- w.Code
			}()
			select {
			case code := <-done:
				if code != http.StatusOK && code != http.StatusNoContent {
					t.Errorf("%s %s: HTTP %d", method, path, code)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s %s waits for the state", method, path)
			}
		}
	}
}
