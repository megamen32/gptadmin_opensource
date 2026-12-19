package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// This is an ordinary authenticated MCP call in standalone mode. It is not
// evidence of terminal execution, mesh Rights, or coordinator routing.
func TestOrdinaryAddressedMCPStandaloneAdmissionNoCoordinator(t *testing.T) {
	dir := t.TempDir()
	const origin = "https://standalone-addressed-fixture.invalid"
	hub := New(Config{ConfigDir: filepath.Join(dir, "hub"), PublicOrigin: origin, MCPResource: origin + "/mcp",
		OAuthClientSecret: "ordinary-addressed-fixture-secret", MeshMode: "standalone", DefaultTimeout: 6 * time.Second,
		PollMaxTimeout: time.Second, ActionSyncWait: 6 * time.Second})
	defer hub.Close()
	if hub.quorumNode != nil || hub.ordered != nil || hub.memberQuorumHubs.Current() != "" || hub.memberPollOriginFallback() != "" {
		t.Fatal("fixture is not standalone/no coordinator")
	}
	const name = "addressed-fixture"
	const exact = "shell:" + name
	_, err := hub.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		for id, target := range map[string]string{"qa-allowed": exact, "qa-denied": "shell:other-fixture"} {
			profiles[id] = AccessProfile{ID: id, AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted,
				AllowedTargets: []string{target}, AllowedTools: []string{"shell_exec"}, Version: 1, UpdatedAt: time.Now().UTC()}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	for _, id := range []string{"qa-allowed", "qa-denied"} {
		hub.oauthClients[id] = oauthClientMetadata{CreatedAt: time.Now().Unix(), ProfileID: id}
	}
	err = hub.saveOAuthClientsStateLocked()
	hub.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	issue := func(id string) string {
		t.Helper()
		token, e := hub.issueOAuthAccessToken(id, hub.cfg.MCPResource, "gptadmin.read gptadmin.exec")
		if e != nil {
			t.Fatal(e)
		}
		return token
	}
	allowed, denied := issue("qa-allowed"), issue("qa-denied")

	handler := hub.Handler()
	var acceptedByLocalExecutor atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/queue/"+name+"/accept" {
			handler.ServeHTTP(w, r)
			return
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, r)
		if rr.Code == http.StatusOK {
			acceptedByLocalExecutor.Add(1)
		}
		for key, values := range rr.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
	}))
	defer backend.Close()
	workerToken := strings.Repeat("a", 32)
	worker := shell.New(shell.Config{Name: name, Token: workerToken, HubURL: backend.URL, IdentityDir: filepath.Join(dir, "identity"),
		OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"), DefaultHome: dir, DefaultCwd: dir,
		QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second, ExecTimeout: 5, LogLimit: 1024, DisableSelfUpdate: true})
	defer worker.Close()
	_, identity, err := worker.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err = hub.RegisterLocalExecutor(name, identity, workerToken); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	done := make(chan error, 1)
	go func() { done <- worker.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()

	const marker = "standalone-class-a-fixture"
	const route = "/server/shell-addressed-fixture/mcp"
	const payload = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell_exec","arguments":{"argv":["printf","%s","standalone-class-a-fixture"]}}}`
	call := func(token string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, route, strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var body map[string]any
		if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
			t.Fatal(e)
		}
		return w.Code, body
	}
	status, answer := call(denied)
	if status != http.StatusForbidden && (status != http.StatusOK || firstString(mapValue(answer["error"]), "message") == "" || mapValue(answer["error"])["code"] != float64(-32003)) {
		t.Fatalf("unrelated constrained profile was not denied: HTTP %d", status)
	}
	status, answer = call(allowed)
	resultJSON, e := json.Marshal(answer["result"])
	if e != nil || status != http.StatusOK {
		t.Fatalf("allowed profile failed native HTTP admission: %d", status)
	}
	var receipt string
	if answer["error"] != nil {
		rpcErr := mapValue(answer["error"])
		if rpcErr["code"] != float64(-32001) {
			t.Fatalf("allowed profile did not receive normal running receipt: %v", rpcErr)
		}
		receipt = firstString(mapValue(rpcErr["data"]), "job_id", "task_id")
		if receipt == "" {
			t.Fatal("missing durable running receipt")
		}
	} else if !strings.Contains(string(resultJSON), marker) {
		t.Fatal("allowed profile received neither original running receipt nor literal terminal result")
	}

	deadline := time.Now().Add(2 * time.Second)
	for acceptedByLocalExecutor.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if acceptedByLocalExecutor.Load() == 0 {
		t.Fatal("no real local executor acceptance witnessed")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.shellJobs) != 1 {
		t.Fatalf("expected one local task and no foreign task, got %d", len(hub.shellJobs))
	}
	for id, job := range hub.shellJobs {
		if (receipt != "" && id != receipt) || job.Server != name || job.ToolName != "shell_exec" {
			t.Fatal("approved receipt does not identify the exact addressed executor")
		}
	}
}
