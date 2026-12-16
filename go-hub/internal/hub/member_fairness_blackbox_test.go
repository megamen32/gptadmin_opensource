package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFairMemberPollServesWriterAmongLocalJobs(t *testing.T) {
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"writer-child"}`))
	}))
	defer remote.Close()
	member := New(Config{AuthMode: "reader", PollMaxTimeout: time.Second})
	defer member.Close()
	member.nodePeerClient = remote.Client()
	member.nodeIdentity = &nodeIdentity{NodeID: "reader", NodeKey: strings.Repeat("k", 32), WriterURL: remote.URL}
	credential := strings.Repeat("w", 32)
	identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
	if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
		t.Fatal(err)
	}
	orderedMemberFixtureView(t, member, "writer")
	member.mu.Lock()
	for _, id := range []string{"first", "second"} {
		member.shellJobs[id] = &shellJob{ID: id, Server: "local", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", Cmd: "true"}
		member.shellQueues["local"] = append(member.shellQueues["local"], id)
		if err := member.saveTaskStateLocked(id); err != nil {
			member.mu.Unlock()
			t.Fatal(err)
		}
	}
	member.mu.Unlock()
	server := httptest.NewServer(member.Handler())
	defer server.Close()
	for _, want := range []string{"first", "writer-child", "second"} {
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/queue/local?timeout=1&server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
		req.Header.Set("Authorization", "Bearer "+credential)
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || body["id"] != want {
			t.Fatalf("want %s: status=%d body=%v error=%v", want, resp.StatusCode, body, err)
		}
	}
}

func TestFairMemberPollDoesNotForwardWithoutWriterOrForStandalone(t *testing.T) {
	for _, scenario := range []string{"unknown writer", "standalone executor"} {
		t.Run(scenario, func(t *testing.T) {
			var forwarded atomic.Int32
			remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forwarded.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer remote.Close()
			member := New(Config{AuthMode: "reader", PollMaxTimeout: time.Second})
			defer member.Close()
			member.nodePeerClient = remote.Client()
			member.nodeIdentity = &nodeIdentity{NodeID: "reader", NodeKey: strings.Repeat("k", 32)}
			if scenario == "standalone executor" {
				member.nodeIdentity.WriterURL = remote.URL
			}
			credential := strings.Repeat("w", 32)
			identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
			if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
				t.Fatal(err)
			}
			orderedMemberFixtureView(t, member, "writer")
			member.mu.Lock()
			if scenario == "standalone executor" {
				delete(member.localExecutors, "shell:local")
			}
			for _, id := range []string{"first", "second"} {
				member.shellJobs[id] = &shellJob{ID: id, Server: "local", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", Cmd: "true"}
				member.shellQueues["local"] = append(member.shellQueues["local"], id)
				if err := member.saveTaskStateLocked(id); err != nil {
					member.mu.Unlock()
					t.Fatal(err)
				}
			}
			member.mu.Unlock()
			server := httptest.NewServer(member.Handler())
			defer server.Close()
			for _, want := range []string{"first", "second"} {
				req, _ := http.NewRequest(http.MethodGet, server.URL+"/queue/local?timeout=1&server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
				req.Header.Set("Authorization", "Bearer "+credential)
				resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var body map[string]any
				err = json.NewDecoder(resp.Body).Decode(&body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || body["id"] != want {
					t.Fatalf("want %s: status=%d body=%v error=%v", want, resp.StatusCode, body, err)
				}
			}
			if forwarded.Load() != 0 {
				t.Fatal("unexpected writer fallback")
			}
		})
	}
}

// Polls go through the public HTTP handler; the remote server is a disposable writer.
func TestFairMemberPollFailsClosedWhenWriterUnavailable(t *testing.T) {
	var stalled atomic.Bool
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stalled.Load() {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"detail":"writer unavailable"}`))
	}))
	defer remote.Close()
	member := New(Config{AuthMode: "reader", PollMaxTimeout: time.Second})
	defer member.Close()
	member.nodePeerClient = remote.Client()
	member.nodeIdentity = &nodeIdentity{NodeID: "reader", NodeKey: strings.Repeat("k", 32), WriterURL: remote.URL}
	credential := strings.Repeat("w", 32)
	identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
	if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
		t.Fatal(err)
	}
	orderedMemberFixtureView(t, member, "writer")
	member.mu.Lock()
	for _, id := range []string{"first", "second", "third", "fourth"} {
		job := &shellJob{ID: id, Server: "local", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", Cmd: "true"}
		member.shellJobs[id] = job
		member.shellQueues["local"] = append(member.shellQueues["local"], id)
		if err := member.saveTaskStateLocked(id); err != nil {
			member.mu.Unlock()
			t.Fatal(err)
		}
	}
	member.mu.Unlock()
	server := httptest.NewServer(member.Handler())
	defer server.Close()
	poll := func() (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/queue/local?timeout=1&server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
		req.Header.Set("Authorization", "Bearer "+credential)
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}
	code, first := poll()
	if code != http.StatusOK || first["id"] != "first" {
		t.Fatalf("first poll: %d %v", code, first)
	}
	code, refused := poll()
	if code != http.StatusServiceUnavailable || refused["id"] != nil {
		t.Fatalf("failed writer leased work: %d %v", code, refused)
	}
	code, second := poll()
	if code != http.StatusOK || second["id"] != "second" {
		t.Fatalf("local recovery: %d %v", code, second)
	}
	stalled.Store(true)
	started := time.Now()
	code, refused = poll()
	if code != http.StatusBadGateway || refused["id"] != nil || time.Since(started) > 3*time.Second {
		t.Fatalf("stalled writer poll: %d %v", code, refused)
	}
	code, third := poll()
	if code != http.StatusOK || third["id"] != "third" {
		t.Fatalf("local recovery after stall: %d %v", code, third)
	}
	remote.Close()
	started = time.Now()
	code, refused = poll()
	if code != http.StatusBadGateway || refused["id"] != nil || time.Since(started) > 3*time.Second {
		t.Fatalf("unreachable writer poll: %d %v", code, refused)
	}
	code, fourth := poll()
	if code != http.StatusOK || fourth["id"] != "fourth" {
		t.Fatalf("local recovery after unreachable writer: %d %v", code, fourth)
	}
}
