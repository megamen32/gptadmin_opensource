package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// pendingIdentity posts a heartbeat for a shell agent and returns the Hub's
// pending listing entry for it.
func pendingIdentity(t *testing.T, s *Server, beat string) map[string]any {
	t.Helper()
	heartbeat := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(beat))
	heartbeat.Header.Set("Authorization", "Bearer shell")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, heartbeat)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	pending, status := s.callHubTool("pending", nil)
	if status != http.StatusOK {
		t.Fatalf("pending status=%d payload=%#v", status, pending)
	}
	items, _ := pending["pending"].([]map[string]any)
	for _, entry := range items {
		if entry["server_id"] == "shell:moy" {
			return entry
		}
	}
	t.Fatalf("shell:moy missing from pending listing: %#v", pending)
	return nil
}

func identityField(t *testing.T, payload map[string]any, key string) any {
	t.Helper()
	identity := mapValue(payload["identity"])
	if len(identity) == 0 {
		t.Fatalf("identity missing from %#v", payload)
	}
	value, ok := identity[key]
	if !ok {
		t.Fatalf("identity field %q missing from %#v", key, identity)
	}
	return value
}

func TestPendingApprovalExposesShellIdentity(t *testing.T) {
	tmp := t.TempDir()
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", RegistryStateFile: filepath.Join(tmp, "registry_state.json"), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	entry := pendingIdentity(t, s, `{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll","hostname":"moy.local","os":"linux amd64","arch":"amd64","cores":8,"mem_mb":16000,"build_version":1083,"git_commit":"abc123"}`)

	if got := identityField(t, entry, "hostname"); got != "moy.local" {
		t.Fatalf("pending hostname=%#v", got)
	}
	if got := identityField(t, entry, "os"); got != "linux amd64" {
		t.Fatalf("pending os=%#v", got)
	}
	if got := identityField(t, entry, "arch"); got != "amd64" {
		t.Fatalf("pending arch=%#v", got)
	}
	if got := identityField(t, entry, "cores"); got != 8 {
		t.Fatalf("pending cores=%#v", got)
	}
	if got := identityField(t, entry, "mem_mb"); got != 16000 {
		t.Fatalf("pending mem_mb=%#v", got)
	}
	if got := identityField(t, entry, "build_version"); got != 1083 {
		t.Fatalf("pending build_version=%#v", got)
	}
	if got := identityField(t, entry, "git_commit"); got != "abc123" {
		t.Fatalf("pending git_commit=%#v", got)
	}
	if got := identityField(t, entry, "identity_unknown"); got != false {
		t.Fatalf("pending identity_unknown=%#v", got)
	}

	approved, status := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:moy"})
	if status != http.StatusOK || approved["status"] != "approved" {
		t.Fatalf("approve=%#v status=%d", approved, status)
	}
	if got := identityField(t, approved, "hostname"); got != "moy.local" {
		t.Fatalf("approved hostname=%#v", got)
	}
	if got := identityField(t, approved, "identity_unknown"); got != false {
		t.Fatalf("approved identity_unknown=%#v", got)
	}

	// An approved host is no longer a pending host.
	pending, status := s.callHubTool("pending", nil)
	if status != http.StatusOK || pending["count"] != 0 {
		t.Fatalf("approved host still pending: %#v", pending)
	}

	diagnose, status := s.callHubTool("diagnose", nil)
	if status != http.StatusOK {
		t.Fatalf("diagnose status=%d", status)
	}
	stored := mapValue(mapValue(diagnose["shell_identity"])["shell:moy"])
	if stored["hostname"] != "moy.local" || stored["arch"] != "amd64" || stored["git_commit"] != "abc123" {
		t.Fatalf("diagnose identity=%#v", stored)
	}
	if stored["identity_unknown"] != false {
		t.Fatalf("diagnose identity_unknown=%#v", stored["identity_unknown"])
	}
}

func TestApprovePendingWithoutIdentityPersistsUnknownReason(t *testing.T) {
	tmp := t.TempDir()
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", RegistryStateFile: filepath.Join(tmp, "registry_state.json"), DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	// A legacy agent that never announced its identity.
	entry := pendingIdentity(t, s, `{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll"}`)

	if got := identityField(t, entry, "identity_unknown"); got != true {
		t.Fatalf("pending identity_unknown=%#v", got)
	}
	reason, _ := identityField(t, entry, "missing_reason").(string)
	if !strings.Contains(reason, "hostname") {
		t.Fatalf("pending missing_reason=%q", reason)
	}

	approved, status := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:moy"})
	if status != http.StatusOK || approved["status"] != "approved" {
		t.Fatalf("approve=%#v status=%d", approved, status)
	}
	if got := identityField(t, approved, "identity_unknown"); got != true {
		t.Fatalf("approved identity_unknown=%#v", got)
	}
	reason, _ = identityField(t, approved, "missing_reason").(string)
	if reason == "" {
		t.Fatalf("approved missing_reason empty: %#v", approved)
	}

	s.mu.Lock()
	agent := s.agents["shell:moy"]
	s.mu.Unlock()
	if agent == nil {
		t.Fatal("approved agent missing")
	}
	if agent.Meta["identity_unknown"] != true {
		t.Fatalf("persisted identity_unknown=%#v", agent.Meta["identity_unknown"])
	}
	if firstString(agent.Meta, "identity_missing_reason") == "" {
		t.Fatalf("persisted missing reason empty: %#v", agent.Meta)
	}

	// The approved state reaches disk with the identity record.
	raw, err := os.ReadFile(filepath.Join(tmp, "registry_state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Agents map[string]struct {
			Meta map[string]any `json:"meta"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.Agents["shell:moy"].Meta["identity_unknown"] != true {
		t.Fatalf("persisted state identity_unknown=%#v", state.Agents["shell:moy"].Meta)
	}

	diagnose, _ := s.callHubTool("diagnose", nil)
	stored := mapValue(mapValue(diagnose["shell_identity"])["shell:moy"])
	if stored["identity_unknown"] != true {
		t.Fatalf("diagnose identity_unknown=%#v", stored["identity_unknown"])
	}
}

func TestApprovePendingDoesNotDispatchWorkToPendingAgent(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	pendingIdentity(t, s, `{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll","hostname":"moy.local","os":"linux amd64","arch":"amd64","cores":8,"mem_mb":16000,"build_version":1083,"git_commit":"abc123"}`)
	if _, status := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:moy"}); status != http.StatusOK {
		t.Fatalf("approve status=%d", status)
	}
	s.mu.Lock()
	jobs := len(s.shellJobs)
	s.mu.Unlock()
	if jobs != 0 {
		t.Fatalf("approval dispatched %d shell jobs", jobs)
	}
}

func TestApprovePendingRetrievesIdentityFromSameAgent(t *testing.T) {
	agentToken := strings.Repeat("a1", 16)
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", RegistryStateFile: filepath.Join(t.TempDir(), "registry.json"), PollMaxTimeout: 4 * time.Second})
	handler := s.Handler()
	const pin = "server_id=device-1&public_key=pub-1&fingerprint=fp-1"
	poll := func(query, token string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/queue/refresh?"+pin+"&"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	if status, body := poll("timeout=0&hostname=initial", agentToken); status != 200 || body["status"] != "awaiting_approval" {
		t.Fatalf("enroll status=%d body=%#v", status, body)
	}
	pollReply := make(chan map[string]any, 1)
	go func() {
		_, body := poll("timeout=4&identity_refresh=1&hostname=connected", agentToken)
		pollReply <- body
	}()
	for deadline := time.Now().Add(time.Second); ; {
		s.mu.Lock()
		connected := firstString(s.agents["shell:refresh"].Meta, "hostname") == "connected"
		s.mu.Unlock()
		if connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent did not poll")
		}
		time.Sleep(time.Millisecond)
	}
	approval := make(chan map[string]any, 1)
	go func() {
		result, _ := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:refresh"})
		approval <- result
	}()
	var challenge string
	select {
	case body := <-pollReply:
		challenge = firstString(body, "identity_challenge")
		if challenge == "" || body["id"] != nil || body["tool_name"] != nil {
			t.Fatalf("pending poll must receive only an identity challenge: %#v", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("approval did not wake the connected agent")
	}
	beat := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(`{"name":"refresh","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","hostname":"fresh-heartbeat","executor_meta":{"backend":"local"}}`))
	beat.Header.Set("Authorization", "Bearer "+agentToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, beat)
	if rec.Code != 200 {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body)
	}
	fields := "&hostname=stale&arch=amd64&os=linux&cores=8&mem_mb=16000&build_version=1083&git_commit=abc123"
	if status, body := poll("identity_reply=wrong"+fields, agentToken); status != 200 || body["identity_accepted"] != false {
		t.Fatalf("wrong challenge: %d %#v", status, body)
	}
	if status, _ := poll("identity_reply="+url.QueryEscape(challenge)+fields, strings.Repeat("b2", 16)); status != http.StatusUnauthorized {
		t.Fatalf("foreign credential: %d", status)
	}
	if status, body := poll("identity_reply="+url.QueryEscape(challenge)+fields, agentToken); status != 200 || body["identity_accepted"] != true {
		t.Fatalf("identity reply: %d %#v", status, body)
	}
	approved := <-approval
	if status, body := poll("identity_reply="+url.QueryEscape(challenge)+fields, agentToken); status != 200 || body["identity_accepted"] != false || body["id"] != nil {
		t.Fatalf("replayed identity reply: %d %#v", status, body)
	}
	if approved["status"] != "approved" {
		t.Fatalf("approve=%#v", approved)
	}
	if got := identityField(t, approved, "hostname"); got != "fresh-heartbeat" {
		t.Fatalf("approved hostname=%#v", got)
	}
	if got := identityField(t, approved, "arch"); got != "amd64" {
		t.Fatalf("approved arch=%#v", got)
	}
	if got := identityField(t, approved, "build_version"); got != 1083 {
		t.Fatalf("approved build_version=%#v", got)
	}
	if got := identityField(t, approved, "git_commit"); got != "abc123" {
		t.Fatalf("approved git_commit=%#v", got)
	}
	if got := identityField(t, approved, "identity_unknown"); got != false {
		t.Fatalf("approved identity_unknown=%#v", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := mapValue(s.agents["shell:refresh"].Meta["executor_meta"])["backend"]; got != "local" {
		t.Fatalf("executor_meta lost: %v", got)
	}
}

func TestApprovePendingWithoutAgentCredentialKeepsUnknownReason(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	// The agent announced its address but the Hub holds no credential for it.
	entry := pendingIdentity(t, s, `{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll","base_url":"http://127.0.0.1:1"}`)
	if got := identityField(t, entry, "identity_unknown"); got != true {
		t.Fatalf("pending identity_unknown=%#v", got)
	}
	approved, status := s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:moy"})
	if status != http.StatusOK || approved["status"] != "approved" {
		t.Fatalf("approve=%#v status=%d", approved, status)
	}
	if got := identityField(t, approved, "identity_unknown"); got != true {
		t.Fatalf("approved identity_unknown=%#v", got)
	}
	reason, _ := identityField(t, approved, "missing_reason").(string)
	if !strings.Contains(reason, "hostname") {
		t.Fatalf("approved missing_reason=%q", reason)
	}
}

func TestShellIdentityMergeKeepsFreshValues(t *testing.T) {
	dst := map[string]any{"hostname": "fresh", "os": "linux amd64"}
	src := map[string]any{"hostname": "stale", "os": "windows", "arch": "amd64", "cores": 4}
	mergeShellIdentity(dst, src)
	if dst["hostname"] != "fresh" {
		t.Fatalf("fresh hostname overwritten: %#v", dst)
	}
	if dst["os"] != "linux amd64" {
		t.Fatalf("fresh os overwritten: %#v", dst)
	}
	if dst["arch"] != "amd64" || dst["cores"] != 4 {
		t.Fatalf("missing fields not filled: %#v", dst)
	}
}

func TestPendingApprovalConcurrentHeartbeatKeepsIdentity(t *testing.T) {
	s := New(Config{CtlToken: "ctl", ShellToken: "shell", DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	pendingIdentity(t, s, `{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll","hostname":"moy.local","os":"linux amd64","arch":"amd64","cores":8,"mem_mb":16000,"build_version":1083,"git_commit":"abc123"}`)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.callHubTool("approve_pending_server", map[string]any{"server_id": "shell:moy"})
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			heartbeat := httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(`{"name":"moy","server_id":"device-1","public_key":"pub-1","fingerprint":"fp-1","mode":"long_poll","hostname":"moy.local","os":"linux amd64","arch":"amd64","cores":8,"mem_mb":16000,"build_version":1083,"git_commit":"abc123"}`))
			heartbeat.Header.Set("Authorization", "Bearer shell")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, heartbeat)
		}()
	}
	wg.Wait()

	s.mu.Lock()
	agent := s.agents["shell:moy"]
	s.mu.Unlock()
	if agent == nil {
		t.Fatal("agent missing")
	}
	if got := identityField(t, map[string]any{"identity": shellIdentityView(agent.Meta)}, "hostname"); got != "moy.local" {
		t.Fatalf("hostname=%#v", got)
	}
}
