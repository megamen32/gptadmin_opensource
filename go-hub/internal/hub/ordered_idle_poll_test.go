package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOrderedReaderRejectsUnverifiedLegacyProbe(t *testing.T) {
	for _, commit := range []string{"unknown", "54761033ad31906d1729491d31ff68e74897c7c1"} {
		t.Run(commit, func(t *testing.T) {
			writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/version" {
					writeJSON(w, http.StatusOK, map[string]string{"build_version": "1228", "git_commit": commit})
					return
				}
				w.Header().Set("X-GPTAdmin-Legacy-Ordered-Writer", "1228")
				w.WriteHeader(http.StatusForbidden)
			}))
			defer writer.Close()
			member := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader"})
			defer member.Close()
			member.nodePeerClient = writer.Client()
			member.nodeIdentity = &nodeIdentity{NodeID: "reader", NodeKey: strings.Repeat("k", 32), WriterURL: writer.URL}
			credential := strings.Repeat("w", 32)
			identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
			if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
				t.Fatal(err)
			}
			orderedMemberFixtureView(t, member, "writer")
			r := httptest.NewRequest(http.MethodGet, "/queue/local/durable-capability?server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
			r.Header.Set("Authorization", "Bearer "+credential)
			out := httptest.NewRecorder()
			member.Handler().ServeHTTP(out, r)
			if out.Code != http.StatusForbidden || (out.Header().Get("X-GPTAdmin-Legacy-Ordered-Writer") == "1228") != (commit != "unknown") {
				t.Fatalf("unexpected probe: %d %v", out.Code, out.Header())
			}
		})
	}
}

func TestOrderedIdlePollUsesCurrentCoordinator(t *testing.T) {
	for _, scenario := range []string{"promoted", "promoted-legacy-hubs", "promotion-during-poll", "demoted", "wrong-credential"} {
		t.Run(scenario, func(t *testing.T) {
			var forwarded atomic.Int32
			former := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded.Add(1)
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "former coordinator"})
			}))
			defer former.Close()
			member := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader", PollMaxTimeout: time.Second})
			defer member.Close()
			member.nodePeerClient = former.Client()
			member.nodeIdentity = &nodeIdentity{NodeID: "member-1", NodeKey: strings.Repeat("k", 32), WriterURL: former.URL}
			setOwner := orderedMemberFixtureView(t, member, "member-mesh")
			if scenario == "promoted-legacy-hubs" {
				member.memberQuorumHubs.Set([]string{former.URL})
			}
			credential := strings.Repeat("w", 32)
			identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
			if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
				t.Fatal(err)
			}
			if scenario == "promotion-during-poll" || scenario == "demoted" {
				setOwner("former-mesh")
			}
			r := httptest.NewRequest(http.MethodGet, "/queue/local?timeout=1&server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
			if scenario == "wrong-credential" {
				credential = strings.Repeat("z", 32)
			}
			r.Header.Set("Authorization", "Bearer "+credential)
			out := httptest.NewRecorder()
			if scenario == "promotion-during-poll" {
				member.mu.Lock()
				before := member.agents["shell:local"].LastSeen
				member.mu.Unlock()
				done := make(chan struct{})
				go func() { defer close(done); member.queue(out, r) }()
				deadline := time.Now().Add(time.Second)
				for {
					member.mu.Lock()
					started := member.agents["shell:local"].LastSeen > before
					member.mu.Unlock()
					if started {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("poll did not enter its local window")
					}
					time.Sleep(time.Millisecond)
				}
				setOwner("member-mesh")
				<-done
			} else {
				member.queue(out, r)
			}
			wantStatus, wantForwards := http.StatusOK, int32(0)
			if scenario == "demoted" {
				wantStatus, wantForwards = http.StatusServiceUnavailable, 1
			}
			if scenario == "wrong-credential" {
				wantStatus = http.StatusUnauthorized
			}
			if out.Code != wantStatus || forwarded.Load() != wantForwards {
				t.Fatalf("idle poll: status=%d forwards=%d, want status=%d forwards=%d; body=%s", out.Code, forwarded.Load(), wantStatus, wantForwards, out.Body.String())
			}
		})
	}
}
