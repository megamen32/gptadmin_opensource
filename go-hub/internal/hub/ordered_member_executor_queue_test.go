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

// An ordered coordinator with no Raft handle owns the member executor queue:
// a reader's embedded executor polls its own hub, the hub forwards the poll
// with the node credential, and the command runs once on the reader.
func TestOrderedCoordinatorServesMemberExecutorQueue(t *testing.T) {
	dir := t.TempDir()
	owner := newOrderedStandaloneHub(t, dir, "owner")
	defer owner.Close()
	namedCoordinator(t, owner)

	localKey := strings.Repeat("m", 32)
	owner.membership = &nodeMembershipState{Nodes: map[string]*nodeMember{
		"mac": {NodeID: "mac", Name: "shell:mac", State: nodeStateReady, Capabilities: []string{"executor"}},
	}}
	enrolled := owner.membership.Nodes["mac"]
	mux := http.NewServeMux()
	mux.HandleFunc(memberQueuePrefix, owner.memberExecutorQueue)
	mux.HandleFunc("/server/", owner.serverMCPEndpoint)
	cluster := httptest.NewTLSServer(mux)
	defer cluster.Close()

	reader := New(Config{ConfigDir: filepath.Join(dir, "reader"), RegistryStateFile: filepath.Join(dir, "reader", "registry_state.json"), PollMaxTimeout: time.Second})
	defer reader.Close()
	local := httptest.NewServer(reader.Handler())
	defer local.Close()
	reader.nodePeerClient = cluster.Client()
	reader.memberQuorumHubs.Set([]string{cluster.URL})
	reader.nodeIdentity = &nodeIdentity{NodeID: "mac", NodeKey: localKey}

	// Before the observer names a coordinator the same request must stay
	// unanswered: a reader never keeps a queue of its own.
	unnamed := newOrderedStandaloneHub(t, dir, "owner")
	defer unnamed.Close()
	response := httptest.NewRecorder()
	unnamed.memberExecutorQueue(response, httptest.NewRequest(http.MethodGet, memberQueuePrefix+"mac", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("ordered node without the coordinator role answered HTTP %d", response.Code)
	}
	if unnamed.remoteMemberExecutorLocked("shell:mac") {
		t.Fatal("ordered node without the coordinator role claims a remote executor")
	}

	worker := shell.New(shell.Config{Name: "mac", Token: strings.Repeat("w", 32), HubURL: local.URL,
		IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"),
		DefaultCwd: dir, DefaultHome: dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second,
		ExecTimeout: 10, LogLimit: 1024, DisableSelfUpdate: true})
	defer worker.Close()
	name, identity, err := worker.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.RegisterLocalExecutor(name, identity, strings.Repeat("w", 32)); err != nil {
		t.Fatal(err)
	}
	enrolled.LocalID, enrolled.LocalFingerprint = identity["server_id"], identity["fingerprint"]
	enrolled.KeyHash = hashNodeSecret(localKey)
	owner.cfg.PublicOrigin, owner.cfg.MCPResource = cluster.URL, cluster.URL+"/mcp"
	owner.cfg.OAuthClientSecret = strings.Repeat("c", 32)
	caller, err := owner.issueOAuthAccessToken("fixture-client", owner.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- worker.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()
	var slug string
	for ctx.Err() == nil && slug == "" {
		owner.mu.Lock()
		if a := owner.agents["shell:mac"]; a != nil && a.Status == "online" {
			slug = exposedAgentSlug(*a)
		}
		owner.mu.Unlock()
		if slug == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if slug == "" {
		t.Fatal("the reader's executor did not reach the ordered coordinator")
	}
	// The hub hands out its profile instructions once; the caller repeats the
	// unexecuted call with the returned context, as every installed client does.
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell_exec","arguments":{"cmd":"printf x >> invocations; printf done"},"_meta":{"com.gptadmin/idempotencyKey":"one-ordered-member"}},"jsonrpc":"2.0"}`)
	call := func(payload []byte) (int, []byte) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, cluster.URL+"/server/"+slug+"/mcp", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+caller)
		r.Header.Set("Content-Type", "application/json")
		resp, err := cluster.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	status, raw := call(body)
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
		body = []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell_exec","arguments":{"cmd":"printf x >> invocations; printf done","context":` +
			mustJSONString(task.Context) + `},"_meta":{"com.gptadmin/idempotencyKey":"one-ordered-member"}},"jsonrpc":"2.0"}`)
		status, raw = call(body)
	}
	// The short command completes inside the call; the answer names the reader.
	if status != 200 || !bytes.Contains(raw, []byte(`"server":"mac"`)) || !bytes.Contains(raw, []byte(`"stdout":"done"`)) {
		t.Fatalf("ordered ingress did not run the command on the reader (HTTP %d): %.600s", status, strings.ReplaceAll(string(raw), "\n", " "))
	}
	code, again := call(body)
	if code != 200 || !bytes.Contains(again, []byte(`"server":"mac"`)) {
		t.Fatalf("retry at ordered ingress lost the reader's answer (HTTP %d)", code)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "invocations")); err != nil || string(data) != "x" {
		t.Fatalf("expected one physical command on the reader, got %q (%v)", data, err)
	}
}

func newOrderedStandaloneHub(t *testing.T, dir, label string) *Server {
	t.Helper()
	// FromEnv pins every state file to the configured root; isolate the root
	// itself so nothing from this fixture reaches another test's files.
	t.Setenv("GPTADMIN_ROOT", filepath.Join(dir, "coordinator-"+label))
	t.Setenv("GPTADMIN_CONFIG_DIR", filepath.Join(dir, "coordinator-"+label, "config"))
	cfg := FromEnv()
	cfg.MeshMode = "ordered"
	cfg.OrderedConfigFile = filepath.Join(cfg.ConfigDir, "missing-ordered.json")
	cfg.QuorumConfigFile = filepath.Join(cfg.ConfigDir, "legacy-raft.json")
	s := New(cfg)
	if err := s.startOrdered(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.ordered == nil || s.quorumNode != nil {
		t.Fatal("fixture is not an ordered node without a Raft handle")
	}
	return s
}

// namedCoordinator publishes what the mesh observer writes when it names
// this node: the signed roster's coordinator role.
func namedCoordinator(t *testing.T, s *Server) {
	t.Helper()
	s.ordered.statusFile = filepath.Join(s.cfg.ConfigDir, "owner-status.json")
	view, err := json.Marshal(meshRoleView{Roles: map[string]struct {
		Owner string `json:"owner_node_id"`
	}{"coordinator": {Owner: s.ordered.id}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ordered.statusFile, view, 0o600); err != nil {
		t.Fatal(err)
	}
	if !s.servesExecutorQueues() {
		t.Fatal("named ordered coordinator does not own the executor queues")
	}
}

func mustJSONString(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func taskID(raw []byte) string {
	var rpc struct {
		Result struct {
			TaskID string `json:"taskId"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &rpc)
	return rpc.Result.TaskID
}
