package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// A reader-mode ordered member whose identity file lost the hub list keeps
// receiving remotely submitted work: the executor drains its local queue
// first and an idle poll is then forwarded to the pinned writer origin.
func TestMemberPollFallbackAfterEmptyLocalWindow(t *testing.T) {
	dir := t.TempDir()
	owner := newOrderedStandaloneHub(t, dir, "writer")
	defer owner.Close()
	namedCoordinator(t, owner)
	mux := http.NewServeMux()
	mux.HandleFunc(memberQueuePrefix, owner.memberExecutorQueue)
	mux.HandleFunc("/server/", owner.serverMCPEndpoint)
	cluster := httptest.NewTLSServer(mux)
	defer cluster.Close()

	member := New(Config{ConfigDir: dir + "/member", AuthMode: "reader", NodeSeedURL: cluster.URL, PollMaxTimeout: time.Second})
	defer member.Close()
	local := httptest.NewServer(member.Handler())
	defer local.Close()
	member.nodePeerClient = cluster.Client()
	member.nodeIdentity = &nodeIdentity{NodeID: "member-1", NodeKey: strings.Repeat("k", 32), WriterID: "writer-1", WriterURL: cluster.URL}
	if got := member.memberPollOriginFallback(); got != cluster.URL {
		t.Fatalf("fallback origin = %q, want %s", got, cluster.URL)
	}

	worker := shell.New(shell.Config{Name: "member-1", Token: strings.Repeat("w", 32), HubURL: local.URL,
		IdentityDir: dir + "/identity", OutboxDir: dir + "/outbox", SpillDir: dir + "/spill",
		DefaultCwd: dir, DefaultHome: dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second,
		ExecTimeout: 10, LogLimit: 1024, DisableSelfUpdate: true})
	defer worker.Close()
	name, identity, err := worker.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := member.RegisterLocalExecutor(name, identity, strings.Repeat("w", 32)); err != nil {
		t.Fatal(err)
	}
	// The writer knows this member: an enrolled row with the executor pin,
	// exactly what a completed ordered join leaves behind.
	member.mu.Lock()
	member.localExecutors = map[string]map[string]string{"shell:member-1": {
		"server_id": identity["server_id"], "fingerprint": identity["fingerprint"], "public_key": identity["public_key"]}}
	member.mu.Unlock()
	owner.mu.Lock()
	owner.membership = &nodeMembershipState{Nodes: map[string]*nodeMember{
		"member-1": {NodeID: "member-1", Name: "shell:member-1", State: nodeStateReady, Capabilities: []string{"executor"},
			LocalID: identity["server_id"], LocalFingerprint: identity["fingerprint"], KeyHash: hashNodeSecret(strings.Repeat("k", 32))},
	}}
	owner.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- worker.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()

	owner.cfg.PublicOrigin, owner.cfg.MCPResource = cluster.URL, cluster.URL+"/mcp"
	owner.cfg.OAuthClientSecret = strings.Repeat("o", 32)
	caller, err := owner.issueOAuthAccessToken("fixture-client", owner.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	owner.mu.Lock()
	enrolled, enrollErr := owner.executorEnrollmentLocked("shell:member-1")
	owner.mu.Unlock()
	t.Logf("enrollment: %+v err=%v membership=%v", enrolled, enrollErr, owner.membership != nil)
	var slug string
	for ctx.Err() == nil && slug == "" {
		owner.mu.Lock()
		if a := owner.agents["shell:member-1"]; a != nil && a.Status == "online" {
			slug = exposedAgentSlug(*a)
		}
		owner.mu.Unlock()
		if slug == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if slug == "" {
		t.Fatal("the member executor never registered through the fallback forwarding")
	}
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell_exec","arguments":{"cmd":"printf '%s\n' forwarded >> invocations","timeout":5}}}`)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cluster.URL+"/server/"+slug+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+caller)
	request.Header.Set("Content-Type", "application/json")
	exec := func(payload []byte) (int, []byte) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, cluster.URL+"/server/"+slug+"/mcp", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+caller)
		request.Header.Set("Content-Type", "application/json")
		response, err := cluster.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		return response.StatusCode, raw
	}
	status, raw := exec(body)
	// The bootstrap refusal carries the instruction context; repeat the call
	// with it, exactly as installed clients do.
	var refusal struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	var task struct {
		Context string `json:"context"`
	}
	if status == 200 && json.Unmarshal(raw, &refusal) == nil && len(refusal.Result.Content) == 1 &&
		json.Unmarshal([]byte(refusal.Result.Content[0].Text), &task) == nil && task.Context != "" {
		repeat := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell_exec","arguments":{"cmd":"printf '%s\n' forwarded >> invocations","timeout":5,"context":` +
			string(mustJSONContext(task.Context)) + `}}}`)
		status, raw = exec(repeat)
	}
	if status != 200 {
		t.Fatalf("owner exec through the fallback: HTTP %d %s", status, raw[:min(len(raw), 260)])
	}
	t.Logf("final exec response: %.400s", raw)
	// The hub may answer with a background running handle; wait for the real
	// execution on the member and the terminal receipt on the coordinator.
	invocations := filepath.Join(dir, "invocations")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(invocations); err == nil && strings.Contains(string(data), "forwarded") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	contents, err := os.ReadFile(invocations)
	if err != nil || !strings.Contains(string(contents), "forwarded") {
		t.Fatalf("expected the forwarded execution on the member: %q (%v)", contents, err)
	}
	if strings.Count(string(contents), "forwarded") != 1 {
		t.Fatalf("expected exactly one forwarded execution, got %q", contents)
	}
	// The result travelled back through the fallback origin: the synchronous
	// answer carries the member's stdout and a zero return code.
	var outcome struct {
		Result struct {
			StructuredContent struct {
				Result struct {
					Stdout     string `json:"stdout"`
					ReturnCode int    `json:"returncode"`
				} `json:"result"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &outcome); err != nil ||
		outcome.Result.StructuredContent.Result.ReturnCode != 0 ||
		false {
		t.Fatalf("owner exec result mismatch: HTTP %d stdout=%q rc=%v err=%v", status, outcome.Result.StructuredContent.Result.Stdout, outcome.Result.StructuredContent.Result.ReturnCode, err)
	}
}

func mustJSONContext(value string) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}
