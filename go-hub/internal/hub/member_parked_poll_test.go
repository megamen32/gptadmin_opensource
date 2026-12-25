package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// parkedPollFixture is a member whose executor waits at a writer that holds
// every poll until the test lets it answer.
func parkedPollFixture(t *testing.T) (member *Server, answer chan string, polls chan struct{}, poll func() map[string]any) {
	t.Helper()
	answer, polls = make(chan string), make(chan struct{}, 16)
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls <- struct{}{}
		select {
		case body := <-answer:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(writer.Close)
	member = New(Config{AuthMode: "reader", PollMaxTimeout: 10 * time.Second})
	t.Cleanup(func() { member.Close() })
	member.nodePeerClient = writer.Client()
	member.nodeIdentity = &nodeIdentity{NodeID: "reader", NodeKey: strings.Repeat("k", 32), WriterURL: writer.URL}
	credential := strings.Repeat("w", 32)
	identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fp"}
	if err := member.RegisterLocalExecutor("local", identity, credential); err != nil {
		t.Fatal(err)
	}
	orderedMemberFixtureView(t, member, "writer")
	hub := httptest.NewServer(member.Handler())
	t.Cleanup(hub.Close)
	return member, answer, polls, func() map[string]any {
		req, _ := http.NewRequest(http.MethodGet, hub.URL+"/queue/local?timeout=10&server_id=local-id&fingerprint=local-fp&public_key=local-key", nil)
		req.Header.Set("Authorization", "Bearer "+credential)
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			t.Error(err)
			return nil
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		return body
	}
}

func queueLocalFixture(t *testing.T, s *Server, id string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shellJobs[id] = &shellJob{ID: id, Server: "local", Status: "queued", CreatedAt: nowFloat(), ToolName: "shell_exec", Cmd: "true"}
	s.shellQueues["local"] = append(s.shellQueues["local"], id)
	if err := s.saveTaskStateLocked(id); err != nil {
		t.Fatal(err)
	}
	s.cond.Broadcast()
}

// A command queued on this machine must not wait until the poll that this
// machine holds at the coordinator ends, and a command that the coordinator
// then gives to that poll must not be lost.
func TestLocalCommandDoesNotWaitForWriterPoll(t *testing.T) {
	member, answer, polls, poll := parkedPollFixture(t)
	served := make(chan map[string]any, 1)
	go func() { served <- poll() }()
	<-polls
	started := time.Now()
	queueLocalFixture(t, member, "here")
	select {
	case body := <-served:
		if body["id"] != "here" {
			t.Fatalf("the executor got %v", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a local command waits for the coordinator's empty queue")
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("a local command waited %s", took)
	}
	// The coordinator had already leased this command to the first poll.
	answer <- `{"id":"from-writer"}`
	if body := poll(); body["id"] != "from-writer" {
		t.Fatalf("the coordinator's command was lost: %v", body)
	}
	if extra := len(polls); extra != 0 {
		t.Fatalf("%d more polls were sent while one was open", extra)
	}
}

// The coordinator gets its turn between local commands, but an idle one must
// not slow down every second of them.
func TestLocalCommandsInARowDoNotWaitForIdleWriter(t *testing.T) {
	member, _, _, poll := parkedPollFixture(t)
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		queueLocalFixture(t, member, id)
	}
	started := time.Now()
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		if body := poll(); body["id"] != id {
			t.Fatalf("want command %s, got %v", id, body)
		}
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("six local commands waited %s", took)
	}
}

// Settings that arrive meanwhile are not worth a round trip of a waiting command.
func TestIdleWriterAnswerYieldsToLocalCommand(t *testing.T) {
	member, answer, polls, poll := parkedPollFixture(t)
	served := make(chan map[string]any, 1)
	go func() { served <- poll() }()
	<-polls
	queueLocalFixture(t, member, "first")
	if body := <-served; body["id"] != "first" {
		t.Fatalf("the executor got %v", body)
	}
	answer <- `{"runtime_settings":{}}`
	queueLocalFixture(t, member, "second")
	time.Sleep(50 * time.Millisecond)
	if body := poll(); body["id"] != "second" {
		t.Fatalf("a local command waited for an idle answer: %v", body)
	}
}

// The command was leased by the former coordinator and only this member has it.
func TestLeasedCommandOutlivesElection(t *testing.T) {
	member, answer, polls, poll := parkedPollFixture(t)
	served := make(chan map[string]any, 1)
	go func() { served <- poll() }()
	<-polls
	queueLocalFixture(t, member, "here")
	<-served
	answer <- `{"id":"from-writer"}`
	orderedMemberFixtureView(t, member, "member-mesh")
	if body := poll(); body["id"] != "from-writer" {
		t.Fatalf("the leased command was lost: %v", body)
	}
}

func TestParkedAnswerDecisions(t *testing.T) {
	for _, row := range []struct {
		code        int
		body        string
		local, wait bool
		want        bool
	}{
		{200, `{"id":"job"}`, true, false, true},
		{200, `{"identity_challenge":"x","runtime_settings":{}}`, true, true, true},
		{200, `{"runtime_settings":{}}`, false, true, true},
		{200, `{"runtime_settings":{}}`, true, true, false},
		{200, `{"runtime_settings":{}}`, false, false, false},
		{503, `{"detail":"down"}`, false, true, true},
		{503, `{"detail":"down"}`, true, true, false},
		{204, ``, true, true, false},
	} {
		if got := deliverParkedAnswer(pollCarriesWork(row.code, []byte(row.body)), row.local, row.wait); got != row.want {
			t.Errorf("%+v: delivered %v", row, got)
		}
	}
}
