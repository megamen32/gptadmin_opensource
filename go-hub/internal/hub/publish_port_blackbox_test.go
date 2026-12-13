package hub_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func TestRegisteredPortDiscoveryThroughMCP(t *testing.T) {
	s := hub.New(hub.Config{CtlToken: "fixture-admin", RelayAgentToken: "fixture-relay", PublicOrigin: "https://hub.example"})
	h := s.Handler()
	request := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"publish_port"}}}`))
	request.Header.Set("Authorization", "Bearer fixture-admin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	response, _ := result["result"].(map[string]any)
	structured, _ := response["structuredContent"].(map[string]any)
	tools, _ := structured["results"].([]any)
	found := false
	for _, value := range tools {
		if tool, ok := value.(map[string]any); ok && tool["name"] == "publish_port" {
			found = true
		}
	}
	if w.Code != http.StatusOK || !found {
		t.Fatalf("registered-port discovery unavailable: HTTP %d %s", w.Code, w.Body.String())
	}
}

func TestRegisteredPortLookupThroughMCP(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("fixture response")) }))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(backendURL.Port())
	if err != nil {
		t.Fatal(err)
	}
	s := hub.New(hub.Config{CtlToken: "fixture-admin", RelayAgentToken: "fixture-relay", OAuthClientSecret: "fixture-secret", ConfigDir: dir, RegistryStateFile: filepath.Join(dir, "registry.json"), PublicOrigin: "https://hub.example", MCPResource: "https://hub.example", HTTPServiceHost: "fixture-alias"})
	h := s.Handler()
	call := func(method, path, token string, body any, match string) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		if match != "" {
			r.Header.Set("If-Match", match)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	registered := call("POST", "/mcp-relay/register", "fixture-relay", map[string]any{"agent_id": "fixture-app", "meta": map[string]any{"http_endpoints": []any{map[string]any{"name": "web", "local_url": backend.URL, "visibility": "public-capability", "launch_path": "fixture/launch/"}}}}, "")
	if registered.Code != 200 {
		t.Fatalf("register: %d %s", registered.Code, registered.Body.String())
	}
	lookup := func(token, requestedHost string) *httptest.ResponseRecorder {
		return call("POST", "/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "publish_port", "arguments": map[string]any{"host": requestedHost, "port": port}}}, "")
	}
	if _, err := os.Stat(filepath.Join(dir, "exposures.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected fixture exposure store: %v", err)
	}
	w := lookup("fixture-admin", host)
	want := "https://hub.example/_services/fixture-app/web/fixture/launch/"
	root := "https://hub.example/_services/fixture-app/web/"
	if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("authorized lookup: HTTP %d %s", w.Code, w.Body.String())
	}
	if w = lookup("fixture-admin", "fixture-alias"); !strings.Contains(w.Body.String(), want) { t.Fatalf("authorized host alias: %d %s", w.Code, w.Body.String()) }
	proxied := httptest.NewRecorder()
	h.ServeHTTP(proxied, httptest.NewRequest("GET", want, nil))
	if proxied.Code != 200 || proxied.Body.String() != "fixture response" {
		t.Fatalf("resolved URL: %d %s", proxied.Code, proxied.Body.String())
	}
	if w = lookup("fixture-admin", "foreign.invalid"); strings.Contains(w.Body.String(), root) {
		t.Fatalf("foreign host disclosed URL: %s", w.Body.String())
	}
	if w = lookup("invalid-token", host); strings.Contains(w.Body.String(), root) {
		t.Fatal("unauthorized lookup disclosed URL")
	}
	readerIssue := call("POST", "/admin/api/mcp/issue-token", "fixture-admin", map[string]any{"client_id": "reader-client", "ttl_days": 1}, "")
	var reader struct {
		ID     string `json:"token_id"`
		Access string `json:"access_token"`
	}
	if readerIssue.Code != 200 || json.Unmarshal(readerIssue.Body.Bytes(), &reader) != nil || reader.ID == "" {
		t.Fatalf("issue reader: %d %s", readerIssue.Code, readerIssue.Body.String())
	}
	w = call("PUT", "/admin/api/access-profiles/reader", "fixture-admin", map[string]any{"id": "reader", "access_mode": "readonly", "allowed_targets": []string{"hub", "fixture-app"}, "allowed_tools": []string{"publish_port"}}, "*")
	if w.Code != 200 {
		t.Fatalf("reader profile: %d %s", w.Code, w.Body.String())
	}
	w = call("PUT", "/admin/api/client-bindings/"+reader.ID, "fixture-admin", map[string]any{"profile_id": "reader", "profile_version": 1, "binding_revision": 0, "confirm": true}, "")
	if w.Code != 200 {
		t.Fatalf("reader binding: %d %s", w.Code, w.Body.String())
	}
	if w = lookup(reader.Access, host); !strings.Contains(w.Body.String(), root) || strings.Contains(w.Body.String(), "fixture/launch/") {
		t.Fatalf("reader lookup: %d %s", w.Code, w.Body.String())
	}
	discover := call("POST", "/mcp", "fixture-admin", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "discover", "arguments": map[string]any{"detail": "full"}}}, "")
	if strings.Contains(discover.Body.String(), "fixture/launch/") {
		t.Fatal("launch capability disclosed in discovery")
	}
	issued := call("POST", "/admin/api/mcp/issue-token", "fixture-admin", map[string]any{"client_id": "fixture-client", "ttl_days": 1}, "")
	var token struct {
		ID     string `json:"token_id"`
		Access string `json:"access_token"`
	}
	if issued.Code != 200 || json.Unmarshal(issued.Body.Bytes(), &token) != nil || token.ID == "" {
		t.Fatalf("issue token: %d %s", issued.Code, issued.Body.String())
	}
	profile := map[string]any{"id": "restricted", "access_mode": "full", "allowed_targets": []string{"hub"}, "allowed_tools": []string{"publish_port"}}
	w = call("PUT", "/admin/api/access-profiles/restricted", "fixture-admin", profile, "*")
	if w.Code != 200 {
		t.Fatalf("profile: %d %s", w.Code, w.Body.String())
	}
	w = call("PUT", "/admin/api/client-bindings/"+token.ID, "fixture-admin", map[string]any{"profile_id": "restricted", "profile_version": 1, "binding_revision": 0, "confirm": true}, "")
	if w.Code != 200 {
		t.Fatalf("binding: %d %s", w.Code, w.Body.String())
	}
	if w = lookup(token.Access, host); strings.Contains(w.Body.String(), root) {
		t.Fatalf("foreign target disclosed URL: %s", w.Body.String())
	}
	w = call("DELETE", "/admin/api/clients/"+token.ID, "fixture-admin", nil, "")
	if w.Code != 200 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	if w = lookup(token.Access, host); strings.Contains(w.Body.String(), root) {
		t.Fatalf("revoked token disclosed URL: %s", w.Body.String())
	}
	audit := call("GET", "/admin/api/audit?limit=500", "fixture-admin", nil, "")
	if audit.Code != 200 || strings.Contains(audit.Body.String(), "fixture/launch/") {
		t.Fatalf("audit leaked launch capability or was unavailable: %d", audit.Code)
	}
	other := call("POST", "/mcp-relay/register", "fixture-relay", map[string]any{"agent_id": "fixture-other", "meta": map[string]any{"http_endpoints": []any{map[string]any{"name": "other", "local_url": backend.URL, "visibility": "public-capability"}}}}, "")
	if other.Code != 200 {
		t.Fatalf("register duplicate: %d %s", other.Code, other.Body.String())
	}
	if w = lookup("fixture-admin", host); strings.Contains(w.Body.String(), root) || !strings.Contains(w.Body.String(), "multiple matching") {
		t.Fatalf("ambiguous lookup: %s", w.Body.String())
	}
	other = call("POST", "/mcp-relay/register", "fixture-relay", map[string]any{"agent_id": "fixture-other", "meta": map[string]any{"http_endpoints": []any{}}}, "")
	if other.Code != 200 {
		t.Fatalf("withdraw duplicate: %d %s", other.Code, other.Body.String())
	}
	registered = call("POST", "/mcp-relay/register", "fixture-relay", map[string]any{"agent_id": "fixture-app", "meta": map[string]any{"http_endpoints": []any{map[string]any{"name": "web", "local_url": backend.URL, "visibility": "private"}}}}, "")
	if registered.Code != 200 {
		t.Fatalf("withdraw endpoint: %d %s", registered.Code, registered.Body.String())
	}
	if w = lookup("fixture-admin", host); strings.Contains(w.Body.String(), root) {
		t.Fatalf("withdrawn endpoint disclosed URL: %s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "exposures.json")); !os.IsNotExist(err) {
		t.Fatalf("lookup created exposure store: %v", err)
	}
}
