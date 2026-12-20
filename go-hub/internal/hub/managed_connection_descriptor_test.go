package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

func remotePersonalLeader(t *testing.T) (*Server, *nodeMember) {
	t.Helper()
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.quorumMode = quorum.OwnerLocal
	s.quorumPrivateTLS = &quorumPrivateTLS{peers: map[string]quorum.Peer{"remote": {ID: "remote", NodeKeyHash: "key"}}}
	m := &nodeMember{NodeID: "remote", Name: "shell:probe", KeyHash: "key", State: nodeStateReady, LocalID: "executor", LocalFingerprint: "fp", Capabilities: []string{"executor"}}
	s.membership = &nodeMembershipState{Nodes: map[string]*nodeMember{"remote": m}}
	p := s.agents[m.Name].Meta
	p["approved"], p["server_id"], p["fingerprint"] = true, m.LocalID, m.LocalFingerprint
	child := mapValue(sliceValue(p["mcp_agents"])[0])
	child["catalog_config_digest"], child["connection_mode"] = "digest", "stateless"
	return s, m
}

func personalDescriptor(t *testing.T, s *Server, owner string) (endpoint, binding string) {
	t.Helper()
	args := map[string]any{"query": "mcp:shell:probe:private", "detail": "full"}
	w := oauthInventoryRequest(t, s, "POST", "/mcp", owner, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "discover", "arguments": args}})
	var reply map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply["error"] != nil {
		t.Fatalf("discover failed HTTP %d", w.Code)
	}
	for _, row := range outputRows(mapValue(mapValue(reply["result"])["structuredContent"])["servers"]) {
		if d := mapValue(mapValue(row)["managed_connection"]); firstString(d, "endpoint") != "" {
			return firstString(d, "endpoint"), firstString(d, "binding_generation")
		}
	}
	return "", ""
}

func personalProbe(t *testing.T, s *Server, endpoint, binding string) int {
	t.Helper()
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": mcpProtocolVersion, "io.modelcontextprotocol/clientInfo": map[string]string{"name": "probe", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "server/discover", "params": map[string]any{"_meta": meta}})
	r := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	r.Header.Set("Mcp-Method", "server/discover")
	r.Header.Set("Authorization", "Bearer probe-owner")
	r.Header.Set("Gptadmin-Connection-Binding", binding)
	w := httptest.NewRecorder()
	s.connectionMCPEndpoint(w, r)
	var reply map[string]any
	if w.Code == 200 && (json.Unmarshal(w.Body.Bytes(), &reply) != nil || firstString(mapValue(reply["result"]), "cacheScope") != "private") {
		t.Fatal("no private discovery result")
	}
	return w.Code
}

func TestRemotePersonalDescriptorHTTP(t *testing.T) {
	s, m := remotePersonalLeader(t)
	endpoint, initial := personalDescriptor(t, s, "probe-owner")
	if initial == "" {
		t.Fatal("remote managed endpoint missing")
	}
	if got := personalProbe(t, s, endpoint, initial); got != http.StatusOK {
		t.Fatalf("remote probe HTTP %d", got)
	}
	if _, foreign := personalDescriptor(t, s, "other-owner"); foreign != "" {
		t.Fatal("foreign owner")
	}
	m.LocalFingerprint = "changed"
	if _, changed := personalDescriptor(t, s, "probe-owner"); changed != "" {
		t.Fatal("mismatched enrollment")
	}
	s.agents[m.Name].Meta["fingerprint"] = m.LocalFingerprint
	if _, replaced := personalDescriptor(t, s, "probe-owner"); replaced == "" || replaced == initial {
		t.Fatal("binding survived executor replacement")
	}
	if got := personalProbe(t, s, endpoint, initial); got != http.StatusForbidden {
		t.Fatalf("stale probe HTTP %d", got)
	}
	m.State = nodeStateDisabled
	if _, disabled := personalDescriptor(t, s, "probe-owner"); disabled != "" {
		t.Fatal("disabled executor")
	}
}

// A new leader holding the same authority and enrollment keeps the owner's
// binding; withdrawing the owner's target there closes the endpoint at once.
func TestRemotePersonalDescriptorSurvivesLeaderChange(t *testing.T) {
	first, _ := remotePersonalLeader(t)
	endpoint, binding := personalDescriptor(t, first, "probe-owner")
	if binding == "" {
		t.Fatal("remote managed endpoint missing")
	}
	second, _ := remotePersonalLeader(t)
	if _, same := personalDescriptor(t, second, "probe-owner"); same != binding {
		t.Fatal("leader change replaced the owner binding")
	}
	if got := personalProbe(t, second, endpoint, binding); got != http.StatusOK {
		t.Fatalf("new leader probe HTTP %d", got)
	}
	profile := second.accessProfiles["probe-owner"]
	profile.AllowedTargets = []string{"mcp:shell:probe:other"}
	second.accessProfiles["probe-owner"] = profile
	if _, revoked := personalDescriptor(t, second, "probe-owner"); revoked != "" {
		t.Fatal("revoked owner kept discovery")
	}
	if got := personalProbe(t, second, endpoint, binding); got != http.StatusForbidden {
		t.Fatalf("revoked probe HTTP %d", got)
	}
}

func TestManagedConnectionDescriptorExactDiscovery(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential-digest"
	s.localExecutors = map[string]map[string]string{"shell:probe": {"fixture": "executor"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "fixture-executor-token"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer probe-owner")
	if !s.mcpAuth(httptest.NewRecorder(), r) {
		t.Fatal("fixture authentication failed")
	}
	target := "mcp:shell:probe:private"
	args := map[string]any{"query": target, "detail": "full"}
	result := mapValue(s.presentTokenOutput(r, "discover", args, s.appsSDKCallRawForRequest(r, "discover", args)))
	for _, item := range outputRows(result["servers"]) {
		row := mapValue(item)
		if len(mapValue(row["managed_connection"])) != 0 {
			descriptor := mapValue(row["managed_connection"])
			if firstString(descriptor, "target") != target || firstString(descriptor, "endpoint") == "" || firstString(descriptor, "binding_generation") == "" {
				t.Fatal("exact discovery omitted managed connection descriptor")
			}
			return
		}
	}
	t.Fatal("exact discovery omitted managed connection descriptor")
}

func TestManagedConnectionActiveStreamRejectsExecutorRebind(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential-digest"
	s.localExecutors = map[string]map[string]string{"shell:probe": {"fingerprint": "identity"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "original-token"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer probe-owner")
	if !s.mcpAuth(httptest.NewRecorder(), r) {
		t.Fatal("fixture authentication failed")
	}
	target := "mcp:shell:probe:private"
	binding, ok := s.managedConnectionBinding(r, target)
	if !ok {
		t.Fatal("fixture binding unavailable")
	}
	bound := r.WithContext(context.WithValue(r.Context(), managedConnectionBindingContextKey{}, binding))
	if !s.managedConnectionStreamAuthorized(bound, target) {
		t.Fatal("current binding rejected")
	}
	s.localExecutorTokens["shell:probe"] = "replacement-token"
	if s.managedConnectionStreamAuthorized(bound, target) {
		t.Fatal("active bound stream accepted replaced executor")
	}
	if !s.managedConnectionStreamAuthorized(r, target) {
		t.Fatal("legacy stream changed behavior")
	}
}

func TestManagedConnectionDescriptorRouteFences(t *testing.T) {
	s := managedProbeFixture(t)
	s.cfg.OAuthClientSecret = "fixture-signing-key"
	s.agents["shell:probe"].Meta["approved"] = true
	child := mapValue(sliceValue(s.agents["shell:probe"].Meta["mcp_agents"])[0])
	child["catalog_config_digest"] = "fixture-credential-digest"
	s.localExecutors = map[string]map[string]string{"shell:probe": {"fixture": "executor"}}
	s.localExecutorTokens = map[string]string{"shell:probe": "fixture-executor-token"}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer probe-owner")
	if !s.mcpAuth(httptest.NewRecorder(), r) {
		t.Fatal("fixture authentication failed")
	}
	target := "mcp:shell:probe:private"
	args := map[string]any{"query": target, "detail": "full"}
	result := mapValue(s.presentTokenOutput(r, "discover", args, s.appsSDKCallRawForRequest(r, "discover", args)))
	var descriptor map[string]any
	for _, entry := range outputRows(result["servers"]) {
		if d := mapValue(mapValue(entry)["managed_connection"]); len(d) != 0 {
			descriptor = d
		}
	}
	endpoint, binding := firstString(descriptor, "endpoint"), firstString(descriptor, "binding_generation")
	if endpoint != "/connection/bound."+base64.RawURLEncoding.EncodeToString([]byte(target))+"/mcp" || len(binding) != 64 || firstString(descriptor, "target") != target {
		t.Fatal("unexpected discovery descriptor")
	}
	probe := func(path, owner string, headers ...string) int {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "server/discover"})
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+owner)
		for _, header := range headers {
			req.Header.Add("Gptadmin-Connection-Binding", header)
		}
		w := httptest.NewRecorder()
		s.connectionMCPEndpoint(w, req)
		return w.Code
	}
	if got := probe(endpoint, "probe-owner", binding); got != http.StatusOK {
		t.Fatalf("valid bound route status %d", got)
	}
	for _, query := range []string{"private", strings.ToUpper(target)} {
		aliasArgs := map[string]any{"query": query, "detail": "full"}
		aliasResult := mapValue(s.presentTokenOutput(r, "discover", aliasArgs, s.appsSDKCallRawForRequest(r, "discover", aliasArgs)))
		for _, entry := range outputRows(aliasResult["servers"]) {
			if len(mapValue(mapValue(entry)["managed_connection"])) != 0 {
				t.Fatal("alias returned a managed descriptor")
			}
		}
	}
	for _, tc := range []struct {
		path, owner string
		headers     []string
	}{
		{endpoint, "other-owner", []string{binding}},
		{endpoint, "probe-owner", nil},
		{endpoint, "probe-owner", []string{binding, binding}},
		{endpoint, "probe-owner", []string{strings.ToUpper(binding)}},
		{endpoint + "?extra=1", "probe-owner", []string{binding}},
		{strings.Replace(endpoint, "/mcp", "."+binding+"/mcp", 1), "probe-owner", []string{binding}},
	} {
		if got := probe(tc.path, tc.owner, tc.headers...); got == http.StatusOK {
			t.Fatal("invalid bound request accepted")
		}
	}
	child["connection_instance"] = "replacement"
	if got := probe(endpoint, "probe-owner", binding); got != http.StatusForbidden {
		t.Fatalf("stale connector accepted: %d", got)
	}
	child["connection_instance"] = "generation"
	child["catalog_config_digest"] = "replaced-credential"
	if got := probe(endpoint, "probe-owner", binding); got != http.StatusForbidden {
		t.Fatalf("stale credential accepted: %d", got)
	}
	child["catalog_config_digest"] = "fixture-credential-digest"
	profile := s.accessProfiles["probe-owner"]
	profile.Version++
	s.accessProfiles["probe-owner"] = profile
	if got := probe(endpoint, "probe-owner", binding); got != http.StatusForbidden {
		t.Fatalf("stale profile accepted: %d", got)
	}
	// Rediscovery must authenticate a new request against the revised profile.
	rediscover := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rediscover.Header = r.Header.Clone()
	if !s.mcpAuth(httptest.NewRecorder(), rediscover) {
		t.Fatal("revised profile authentication failed")
	}
	fresh := s.managedConnectionDescriptor(rediscover, target)
	next := firstString(fresh, "binding_generation")
	if next == "" || next == binding {
		t.Fatal("profile revision did not issue a fresh binding")
	}
	if got := probe(firstString(fresh, "endpoint"), "probe-owner", next); got != http.StatusOK {
		t.Fatalf("fresh profile binding rejected: %d", got)
	}
	if got := ingressAuditPath(strings.Replace(endpoint, "/mcp", "."+binding+"/mcp", 1)); strings.Contains(got, binding) {
		t.Fatal("ingress audit leaked binding")
	}
}
