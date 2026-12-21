package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// An ordered coordinator with no Raft handle owns the member executor queue:
// a reader's embedded executor polls its own hub, the hub forwards the poll
// with the node credential, and the command runs once on the reader.
func TestOrderedCoordinatorServesMemberExecutorQueue(t *testing.T) {
	for _, field := range []string{"com.gptadmin/idempotencyKey", "com.gptadmin/operationID"} {
		t.Run(field, func(t *testing.T) { orderedCoordinatorQueueRetry(t, field, false, false) })
	}
	t.Run("sequence-v1", func(t *testing.T) { orderedCoordinatorQueueRetry(t, "com.gptadmin/operationID", true, false) })
	t.Run("sequence-v1-admission-binding", func(t *testing.T) { orderedCoordinatorQueueRetry(t, "com.gptadmin/operationID", true, true) })
}

func orderedCoordinatorQueueRetry(t *testing.T, operationField string, sequenced, bound bool, crossClient ...string) {
	dir := t.TempDir()
	owner := newOrderedStandaloneHub(t, dir, "owner")
	defer owner.Close()
	namedCoordinator(t, owner)
	owner.cfg.OperationSequenceV1 = sequenced

	localKey := strings.Repeat("m", 32)
	owner.membership = &nodeMembershipState{Nodes: map[string]*nodeMember{
		"mac":   {NodeID: "mac", Name: "shell:mac", State: nodeStateReady, Capabilities: []string{"executor"}},
		"old-1": {NodeID: "old-1", Name: "shell:mac", State: nodeStateDisabled},
		"old-2": {NodeID: "old-2", Name: "shell:mac", State: nodeStateDisabled},
	}}
	enrolled := owner.membership.Nodes["mac"]
	mux := http.NewServeMux()
	mux.HandleFunc(memberQueuePrefix, owner.memberExecutorQueue)
	wire := &crossAdmissionWire{}
	mux.HandleFunc("/server/", wire.wrap(owner.serverMCPEndpoint))
	cluster := httptest.NewUnstartedServer(mux)
	var fixtureCA []byte
	if len(crossClient) == 2 {
		cert, ca := crossAdmissionTLS(t)
		fixtureCA = ca.Raw
		cluster.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		cluster.StartTLS()
		cluster.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs.AddCert(ca)
	} else {
		cluster.StartTLS()
	}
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

	workerConfig := shell.Config{OperationSequenceV1: sequenced, Name: "mac", Token: strings.Repeat("w", 32), HubURL: local.URL,
		IdentityDir: filepath.Join(dir, "identity"), OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"),
		DefaultCwd: dir, DefaultHome: dir, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second,
		ExecTimeout: 10, LogLimit: 1024, DisableSelfUpdate: true}
	var author ed25519.PrivateKey
	if bound && len(crossClient) == 0 {
		author = orderedFixtureKey(t)
		workerConfig = orderedSignedWorker(t, dir, workerConfig, author.Public().(ed25519.PublicKey))
	}
	worker := shell.New(workerConfig)
	defer worker.Close()
	if author != nil && !worker.OriginalCommandReady() {
		t.Fatal("signed executor was not ready")
	}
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
	const clientID = "ordered-retry-fixture"
	var issuerTime atomic.Int64
	issuerTime.Store(time.Now().Add(-time.Minute).Unix())
	issuer := New(Config{
		ConfigDir: t.TempDir(), PublicOrigin: owner.cfg.PublicOrigin,
		MCPResource: owner.cfg.MCPResource, OAuthClientSecret: owner.cfg.OAuthClientSecret,
		Now: func() time.Time { return time.Unix(issuerTime.Load(), 0) },
	})
	defer issuer.Close()
	registerOAuthFixture(issuer, url.Values{"client_id": {clientID}, "redirect_uri": {"https://app.example/callback"}})
	refresh, grant, err := issuer.issueOAuthRefreshToken(clientID, owner.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	caller, err := issuer.issueOAuthConnectionToken(grant)
	if err != nil {
		t.Fatal(err)
	}
	fixtureTimeout := 20 * time.Second
	if len(crossClient) == 2 {
		fixtureTimeout = 105 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), fixtureTimeout)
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
	meta := map[string]any{operationField: "one-ordered-member"}
	if sequenced {
		meta["com.gptadmin/operationSequence"] = "9007199254740993"
	}
	const fixtureBindingField = "com.gptadmin/sequenceAdmissionBinding"
	fixtureBindingID := "fixture-reserved-route-01"
	var signedArgs map[string]any
	var proof *sequenceAdmissionSnapshot
	const originalCommand = "printf x >> invocations; printf done"
	if bound {
		meta[fixtureBindingField] = fixtureBindingID
	}
	useBoundWrapper := len(crossClient) == 2
	makeBody := func(context, cmd string) []byte {
		args := map[string]any{"cmd": cmd}
		if context != "" {
			args["context"] = context
		}
		if sequenced {
			wrapper := nativeSequencedArgumentsField
			if useBoundWrapper {
				wrapper = nativeBoundSequencedArgumentsField
				if signedArgs != nil {
					args = signedArgs
					if cmd != originalCommand {
						_, args = orderedSignedArgs(t, author, identity["server_id"], fixtureBindingID, cmd)
					}
					if cmd != originalCommand || meta[nativeOperationSequenceField] != "1" {
						args = orderedConflictArgs(t, author, args, meta)
					}
				}
			}
			args = map[string]any{wrapper: args}
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "shell_exec", "arguments": args, "_meta": meta}})
		return body
	}
	body := makeBody("", originalCommand)
	var instructionToken string

	call := func(payload []byte) (int, []byte) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, cluster.URL+"/server/"+slug+"/mcp", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+caller)
		r.Header.Set("Content-Type", "application/json")
		if instructionToken != "" {
			r.Header.Set(instructionContextHeader, instructionToken)
		}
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
	maybeLoadInstructions := func(status int, raw []byte) bool {
		return status == 200 && json.Unmarshal(raw, &refusal) == nil && len(refusal.Result.Content) == 1 &&
			json.Unmarshal([]byte(refusal.Result.Content[0].Text), &task) == nil && task.Context != ""
	}
	if maybeLoadInstructions(status, raw) {
		body = makeBody(task.Context, originalCommand)
		status, raw = call(body)
	}
	if sequenced && !bound {
		requireSequenceExecutorRefusal(t, raw)
		if _, err := os.Stat(filepath.Join(dir, "invocations")); !os.IsNotExist(err) {
			t.Fatalf("no configured pin must not execute a command: %v", err)
		}
		owner.mu.Lock()
		pin := owner.taskMachineIdentityLocked("shell:mac")
		owner.mu.Unlock()
		t.Setenv("GPTADMIN_OPERATION_SEQUENCE_V1", "1")
		t.Setenv("GPTADMIN_OPERATION_SEQUENCE_EXECUTOR_PINS", `{"shell:mac":`+mustJSONString(pin)+`}`)
		cfg := FromEnv()
		owner.mu.Lock()
		owner.cfg.OperationSequenceExecutorPins = cfg.OperationSequenceExecutorPins
		owner.mu.Unlock()
		status, raw = call(body)
	}
	if bound {
		if !bytes.Contains(raw, []byte(`"executed":false`)) {
			t.Fatal("unprovisioned sequence request was not refused")
		}
		installSequenceFixturePin(owner, "shell:mac")
		useBoundWrapper = true
		body = makeBody(task.Context, originalCommand)
		status, raw = call(body)
		if author != nil {
			if !bytes.Contains(raw, []byte(errNativeOriginal.Error())) || !bytes.Contains(raw, []byte(`"executed":false`)) {
				t.Fatalf("unsigned request not refused: %.600s", raw)
			}
			owner.mu.Lock()
			machine := owner.taskMachineIdentityLocked("shell:mac")
			owner.mu.Unlock()
			b := SequenceBinding{Subject: "admin", Client: clientID, Connection: stableManagedConnectionID(grant), Author: author.Public().(ed25519.PublicKey), Target: "shell:mac", Machine: machine}
			proof = orderedSignedProof(t, b, author)
			fixtureBindingID = b.Selector()
			meta, signedArgs = orderedSignedArgs(t, author, identity["server_id"], fixtureBindingID, originalCommand)
			body = makeBody(task.Context, originalCommand)
			status, raw = call(body)
		}
		if maybeLoadInstructions(status, raw) {
			instructionToken = task.Context
			body = makeBody(task.Context, originalCommand)
			status, raw = call(body)
		}
		requireSequenceExecutorRefusal(t, raw)
		if _, err := os.Stat(filepath.Join(dir, "invocations")); !os.IsNotExist(err) {
			t.Fatalf("caller-chosen selector without provisioning must not execute a command: %v", err)
		}
		owner.mu.Lock()
		if proof == nil {
			proof = &sequenceAdmissionSnapshot{byTarget: map[string]sequenceAdmissionRecord{
				"shell:mac": {Selector: fixtureBindingID, Target: "shell:mac", Machine: owner.taskMachineIdentityLocked("shell:mac"),
					Subject: "admin", Client: clientID, Connection: stableManagedConnectionID(grant)},
			}}
		}
		owner.sequenceAdmissionBindings = proof
		owner.mu.Unlock()
		if len(crossClient) == 2 {
			runBezHarnessNativeAdmissionFixture(t, crossClient[0], dir, owner, enrolled, cluster, fixtureCA, caller, slug, task.Context, fixtureBindingID, crossClient[1], wire)
			return
		}
		// Once provisioned, removing the selector and using the older
		// sequence wrapper cannot downgrade this route.
		delete(meta, fixtureBindingField)
		useBoundWrapper = false
		_, without := call(makeBody(task.Context, originalCommand))
		requireSequenceExecutorRefusal(t, without)
		useBoundWrapper = true
		meta[fixtureBindingField] = "unknown-provisioned-id"
		_, unknown := call(makeBody(task.Context, originalCommand))
		requireSequenceExecutorRefusal(t, unknown)
		meta[fixtureBindingField] = fixtureBindingID
		status, raw = call(body)
	}
	// The short command completes inside the call; the answer names the reader.
	if status != 200 || !bytes.Contains(raw, []byte(`"server":"mac"`)) || !bytes.Contains(raw, []byte(`"stdout":"done"`)) {
		t.Fatalf("ordered ingress did not run the command on the reader (HTTP %d): %.600s", status, strings.ReplaceAll(string(raw), "\n", " "))
	}
	// The transport refreshes its authorization between deliveries. The bearer
	// bytes change but the explicitly continued OAuth lineage and request do not.
	issuerTime.Add(10)
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID},
		"refresh_token": {refresh}, "resource": {owner.cfg.MCPResource}}
	refreshResponse := oauthInventoryRequestBody(t, issuer, http.MethodPost, "/oauth/token", "", form.Encode(), "application/x-www-form-urlencoded")
	reissued := firstString(decodeJSONObject(t, refreshResponse.Body.String()), "access_token")
	if refreshResponse.Code != http.StatusOK || reissued == "" || reissued == caller {
		t.Fatalf("fixture did not rotate bearer, HTTP %d", refreshResponse.Code)
	}
	caller = reissued
	code, again := call(body)
	if code != 200 || !bytes.Contains(again, []byte(`"server":"mac"`)) || !bytes.Contains(again, []byte(`"stdout":"done"`)) {
		t.Fatalf("retry at ordered ingress lost the reader's answer (HTTP %d): %.600s", code, again)
	}
	if bound {
		owner.mu.Lock()
		deliveries := 0
		for _, job := range owner.shellJobs {
			if job.sequenceAdmissionSelector == fixtureBindingID && job.Status == "completed" {
				deliveries++
			}
		}
		owner.mu.Unlock()
		if deliveries != 2 {
			t.Fatalf("expected independent executor deliveries, got %d", deliveries)
		}
	}
	_, conflict := call(makeBody(task.Context, "printf y >> invocations; printf changed"))
	if !bytes.Contains(conflict, []byte("idempotency_conflict")) {
		t.Fatalf("same request identity and different command must conflict: %.600s", conflict)
	}
	if !sequenced {
		// A client can still reach the previous writer after polls have moved.
		if err := writeOrderedStatus(owner.ordered.statusFile, []byte(`{"roles":{"coordinator":{"owner_node_id":"next"}}}`)); err != nil {
			t.Fatal(err)
		}
		meta[operationField] = "after-demotion"
		_, refused := call(makeBody(task.Context, "printf z >> invocations"))
		owner.mu.Lock()
		pending := len(owner.shellQueues["mac"])
		owner.mu.Unlock()
		if pending != 0 || !bytes.Contains(refused, []byte(`"executed":false`)) || !bytes.Contains(refused, []byte("ordered writer changed")) {
			t.Fatalf("former writer retained %d routes; missing pre-dispatch refusal=%t", pending, !bytes.Contains(refused, []byte(`"executed":false`)))
		}
	}
	if sequenced {
		initialSequence := meta[nativeOperationSequenceField]
		meta[nativeOperationSequenceField] = "9007199254740994"
		_, renumbered := call(makeBody(task.Context, originalCommand))
		meta[nativeOperationSequenceField] = initialSequence
		if !bytes.Contains(renumbered, []byte("idempotency_conflict")) {
			data, _ := os.ReadFile(filepath.Join(dir, "invocations"))
			t.Fatalf("renumbered operation was not rejected; physical effects: %q", data)
		}
		claims := map[string]any{"sub": "admin", "client_id": clientID, "connection_id": "admission-fence-fixture"}
		owner.mu.Lock()
		before := owner.taskMachineIdentityLocked("shell:mac")
		owner.mu.Unlock()
		if bound {
			claims["connection_id"] = stableManagedConnectionID(grant)
		}
		binding, err := nativeOperationSequence(meta, claims, true, "shell:mac", before)
		if err != nil {
			t.Fatal(err)
		}

		// Generate a distinct real ShellMCP identity, then model the trusted
		// owner's re-enrollment on the same logical target. It need not poll:
		// both refusals happen before any queue work is published.
		replacement := shell.New(shell.Config{Name: "mac", Token: strings.Repeat("z", 32), IdentityDir: filepath.Join(dir, "replacement"), DisableSelfUpdate: true})
		defer replacement.Close()
		_, identity, err := replacement.LocalIdentity()
		if err != nil {
			t.Fatal(err)
		}
		owner.mu.Lock()
		owner.membershipMu.Lock()
		enrolled.LocalID, enrolled.LocalFingerprint = identity["server_id"], identity["fingerprint"]
		owner.agents["shell:mac"].Meta["server_id"] = enrolled.LocalID
		owner.agents["shell:mac"].Meta["fingerprint"] = enrolled.LocalFingerprint
		owner.membershipMu.Unlock()
		after := owner.taskMachineIdentityLocked("shell:mac")
		jobs := len(owner.shellJobs)
		owner.mu.Unlock()
		if after == "" || after == before {
			t.Fatal("fixture did not change enrolled physical identity")
		}
		// Neither this request field nor a stable public URL proves the pin.
		meta["com.gptadmin/expectedExecutor"] = after
		_, repinned := call(makeBody(task.Context, originalCommand))
		requireSequenceExecutorRefusal(t, repinned)
		if bytes.Contains(repinned, []byte(before)) || bytes.Contains(repinned, []byte(after)) {
			t.Fatal("refusal exposed a private executor pin")
		}
		// Model an already-authorized request paused immediately before enqueue.
		// Even when the operator now allows the new pin, queued work bound to
		// the previous physical identity cannot cross the transition.
		installSequenceFixturePin(owner, "shell:mac")
		if bound {
			_, staleSelector := call(body)
			requireSequenceExecutorRefusal(t, staleSelector)
			if bytes.Contains(staleSelector, []byte(fixtureBindingID)) {
				t.Fatal("refusal exposed the deployment selector")
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), nativeOperationSequenceKey{}, binding))
		resp := owner.callShellToolWithFilesystemACLForRequest(req, "shell:mac", "shell_exec",
			map[string]any{"cmd": originalCommand}, true, time.Second, "", "", nil, nil, binding.operation)
		if firstString(mapValue(resp["error"]), "code") != sequenceExecutorUnverified || resp["executed"] != false {
			t.Fatalf("changed executor was not fenced at enqueue: %v", resp)
		}
		owner.mu.Lock()
		if len(owner.shellJobs) != jobs || len(owner.shellQueues["mac"]) != 0 {
			owner.mu.Unlock()
			t.Fatal("executor refusal left queued work")
		}
		owner.mu.Unlock()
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

func installSequenceFixturePin(s *Server, target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.OperationSequenceExecutorPins = map[string]string{target: s.taskMachineIdentityLocked(target)}
}

func requireSequenceExecutorRefusal(t *testing.T, raw []byte) {
	t.Helper()
	if !bytes.Contains(raw, []byte(`"code":"sequence_executor_unverified"`)) ||
		!bytes.Contains(raw, []byte(`"executed":false`)) {
		t.Fatalf("expected a safe executor admission refusal: %.600s", raw)
	}
}
