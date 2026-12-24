// LHC:COVERS go-hub/internal/hub/caller_chat.go go-hub/internal/hub/execution_origin.go go-hub/internal/hub/node_peers.go go-hub/internal/hub/node_conn.go go-hub/internal/hub/client_access.go
package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const callerChatTestHeader = "X-Gptadmin-Caller-Chat"

func callerChatTestOrigin(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	caller := taskCallerFromRequest(requestWithAuthClaims(r, map[string]any{"client_id": "c", "jti": "j", "sub": "s"}))
	return originTestCallerJSON(t, caller)
}

// A call that another node executes keeps the chat, in either transport, and
// the other node trusts neither the header text nor its presence on ingress.
func TestCallerChatCrossesNodesAsValidatedDigest(t *testing.T) {
	meta := map[string]any{"openai/session": "v1/raw-chat", "openai/subject": "v1/raw-person"}
	var forwarded string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get(callerChatTestHeader)
		writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "result": map[string]any{"content": []any{}}})
	}))
	defer peer.Close()
	s := peerTestHub(t, "token", map[string]string{"shell:peer": peer.URL})
	child := childPeerRouteRegister(t, s)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "sample_tool", "arguments": map[string]any{}, "_meta": meta}})
	r := httptest.NewRequest(http.MethodPost, "/server/shell-peer-sample/mcp", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if forwarded == "" || strings.Contains(forwarded, "raw-") {
		t.Fatalf("peer received caller chat %q for %s: HTTP %d %s", forwarded, child, w.Code, w.Body.String())
	}

	observed := make(chan string, 1)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.Header.Get(callerChatTestHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer listener.Close()
	local := &Server{cfg: Config{Addr: listener.Listener.Addr().String()}}
	for header, want := range map[string]string{forwarded: forwarded, "chatgpt;not-a-digest;": "", "": ""} {
		local.nodeConnLocalExecute(nodeConnFrame{Endpoint: "/mcp-relay/call", Body: []byte(`{}`), Headers: map[string]string{callerChatTestHeader: header}})
		if got := <-observed; got != want {
			t.Errorf("persistent node connection delivered %q for %q, want %q", got, header, want)
		}
	}

	owner := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", nil)
	owner.Header.Set(callerChatTestHeader, forwarded)
	if origin := callerChatTestOrigin(t, owner); origin["caller_session"] != nil {
		t.Errorf("a public request named a chat through the node header: %v", origin)
	}
	owner.Header.Set(nodePeerHopHeader, "1")
	origin := callerChatTestOrigin(t, owner)
	if origin["caller_client"] != "chatgpt" || origin["caller_session_source"] != "openai/session" ||
		forwarded != "chatgpt;"+firstString(origin, "caller_session")+";"+firstString(origin, "caller_account") {
		t.Errorf("owner node lost the caller chat: %q became %v", forwarded, origin)
	}
	for _, bad := range []string{"evil;" + strings.Repeat("a", 32) + ";", "chatgpt;" + strings.Repeat("a", 31) + ";", "chatgpt;;", "claude;;" + strings.Repeat("a", 16), forwarded + "\nX"} {
		owner.Header[callerChatTestHeader] = []string{bad}
		if origin := callerChatTestOrigin(t, owner); origin["caller_client"] != nil || origin["caller_session"] != nil {
			t.Errorf("malformed header %q named a chat: %v", bad, origin)
		}
	}
}

// ChatGPT reaches the public node, the child lives on another one: the whole
// path between two Hubs, from the client's request to the owner's queued job.
func TestCallerChatReachesTheNodeThatOwnsTheChild(t *testing.T) {
	config := func(peers string) Config {
		return Config{ConfigDir: t.TempDir(), PublicOrigin: "https://hub.example", MCPResource: "https://hub.example/mcp",
			OAuthClientSecret: "shared-signing-secret", NodePeersJSON: peers, DefaultTimeout: 300 * time.Millisecond}
	}
	node := func(cfg Config) *Server {
		s := New(cfg)
		t.Cleanup(func() { _ = s.Close() })
		registerOAuthFixture(s, url.Values{"client_id": {"fixture-client"}, "redirect_uri": {"https://chatgpt.com/callback"}})
		s.mu.Lock()
		client := s.oauthClients["fixture-client"]
		client.Role = "owner"
		s.oauthClients["fixture-client"] = client
		s.mu.Unlock()
		childPeerRouteRegister(t, s)
		return s
	}
	owner := node(config("{}"))
	if err := owner.RegisterLocalExecutor("peer", map[string]string{"server_id": "peer-id", "public_key": "peer-public", "fingerprint": "peer-print"}, strings.Repeat("x", 32)); err != nil {
		t.Fatal(err)
	}
	childPeerRouteRegister(t, owner)
	ownerWeb := httptest.NewServer(owner.Handler())
	defer ownerWeb.Close()
	public := node(config(`{"shell:peer":"` + ownerWeb.URL + `"}`))
	bearer, err := fixtureOAuthBearer(t, public)
	if err != nil {
		t.Fatal(err)
	}
	w := oauthInventoryRequest(t, public, http.MethodPost, "/server/shell-peer-sample/mcp", bearer, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "sample_tool", "arguments": map[string]any{}, "_meta": map[string]any{"openai/session": "v1/raw-chat", "openai/subject": "v1/raw-person", "openai/userLocation": map[string]any{"city": "Город"}, "io.gptadmin/owner": "FORGED"}}})
	owner.mu.Lock()
	defer owner.mu.Unlock()
	for _, job := range owner.shellJobs {
		if job.ToolName != "mcp_call" {
			continue
		}
		origin := mapValue(shellQueuePayloadJSON(t, job)["execution_origin"])
		want := callerChatFromMeta(map[string]any{"openai/session": "v1/raw-chat", "openai/subject": "v1/raw-person"})
		if origin["caller_session"] != want.Session || origin["caller_account"] != want.Account || origin["connection_id"] != "fixture-client" {
			t.Fatalf("the owner's executor does not learn the chat: %v", origin)
		}
		sent := mapValue(origin["client_meta"])
		if sent["openai/session"] != "v1/raw-chat" || mapValue(sent["openai/userLocation"])["city"] != "Город" || sent["io.gptadmin/owner"] != nil {
			t.Fatalf("the owner's executor does not receive what the client sent: %v", sent)
		}
		return
	}
	t.Fatalf("no child call was queued at its owner: HTTP %d %s", w.Code, w.Body.String())
}

func shellQueuePayloadJSON(t *testing.T, job *shellJob) map[string]any {
	t.Helper()
	raw, err := json.Marshal(shellQueuePayload(job, nil))
	if err != nil {
		t.Fatal(err)
	}
	return decodeJSONObject(t, string(raw))
}

// Two accounts of one chat service must be tellable apart in the call log,
// including a connection made before separate bindings existed.
func TestCallLogNamesRenamedConnections(t *testing.T) {
	const resource, callback = "https://hub.example/mcp", "https://chatgpt.com/connector/oauth/callback"
	dir := physicalTempDir(t)
	s := authContinuityNodeAt(t, dir, "writer", "", "caller-names-node")
	t.Cleanup(func() { _ = s.Close() })
	s.cfg.InstructionContextRequired = false
	for _, id := range []string{"gptadmin-shared-registration", "gptadmin-older-connection"} {
		registerOAuthFixture(s, url.Values{"client_id": {id}, "redirect_uri": {callback}})
	}
	const scope = "gptadmin.read gptadmin.exec offline_access"
	token := func(code oauthCode) string {
		t.Helper()
		_, record, err := s.issueOAuthConnectionRefresh(code, resource, callback, nil)
		if err != nil {
			t.Fatal(err)
		}
		access, err := s.issueOAuthConnectionToken(record)
		if err != nil {
			t.Fatal(err)
		}
		return access
	}
	bound := oauthCode{ClientID: "gptadmin-shared-registration", ConnectionID: oauthBindingPrefix + newID(), RedirectURI: callback, Resource: resource, Scope: scope, Alias: "home"}
	if err := s.completeOAuthConnection(bound); err != nil {
		t.Fatal(err)
	}
	older := oauthCode{ClientID: "gptadmin-older-connection", RedirectURI: callback, Resource: resource, Scope: scope}
	tokens := map[string]string{"home · chatgpt.com": token(bound), "work · chatgpt.com": token(older)}

	current := decodeJSONObject(t, oauthInventoryRequest(t, s, http.MethodGet, "/admin/api/client-access/"+older.ClientID, "fixture-owner", nil).Body.String())["access"].(map[string]any)
	renamed := oauthInventoryRequest(t, s, http.MethodPut, "/admin/api/client-access/"+older.ClientID, "fixture-owner", map[string]any{
		"binding_revision": current["binding_revision"], "confirm": true, "request_key": "name-older", "expected_alias": "", "alias": "work"})
	if renamed.Code != http.StatusOK {
		t.Fatalf("rename an older connection: HTTP %d %s", renamed.Code, renamed.Body.String())
	}
	for _, access := range tokens {
		w := oauthInventoryRequest(t, s, http.MethodPost, "/mcp", access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "exec", "arguments": map[string]any{"code": "return 1"}, "_meta": map[string]any{"openai/subject": "person-of-" + access[:8]}}})
		if w.Code != http.StatusOK {
			t.Fatalf("exec: HTTP %d %s", w.Code, w.Body.String())
		}
	}
	raw, err := os.ReadFile(s.auditStatePath())
	if err != nil {
		t.Fatal(err)
	}

	accounts := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event auditEvent
		if json.Unmarshal([]byte(line), &event) == nil && event.Name == "tool_policy_decision" {
			name := firstString(event.Fields, "connection_name")
			if _, known := tokens[name]; known && firstString(event.Fields, "caller_account") != "" {
				accounts[name] = true
			}
		}
	}
	if len(accounts) != 2 {
		t.Fatalf("call log names %v, want both of the renamed connections with their account", accounts)
	}
}
