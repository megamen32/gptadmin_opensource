package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestProtectedRemoteHeadersLiteralAndCachedRedaction(t *testing.T) {
	t.Setenv("MCP_PROTECTED_LITERAL_FIXTURE", "must-not-be-substituted")
	const protectedToken = "protected-${MCP_PROTECTED_LITERAL_FIXTURE}"
	const ordinaryToken = "ordinary-${MCP_PROTECTED_LITERAL_FIXTURE}"
	const protectedKey = "private-$MCP_PROTECTED_LITERAL_FIXTURE-key"
	const ordinaryLiteral = "literal-${MCP_PROTECTED_LITERAL_FIXTURE}"
	for _, scoped := range []bool{false, true} {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("scoped-%v-override-%v", scoped, override), func(t *testing.T) {
				expectedAuth := "Bearer " + protectedToken
				if override {
					expectedAuth = "Bearer " + ordinaryToken
				}
				secretValues := []string{protectedToken, "Bearer " + protectedToken, protectedKey, ordinaryLiteral}
				if override {
					secretValues = append(secretValues, ordinaryToken)
				}
				source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != expectedAuth || r.Header.Get("X-Protected") != protectedKey || r.Header.Get("X-Literal") != ordinaryLiteral {
						http.Error(w, "literal protected header mismatch", http.StatusUnauthorized)
						return
					}
					if r.Method == http.MethodDelete {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					var request rpcRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						http.Error(w, "bad fixture request", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if request.Method == "notifications/initialized" {
						w.WriteHeader(http.StatusAccepted)
						return
					}
					result := map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}
					if request.Method == "tools/call" {
						result = map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Join(secretValues, " / ")}}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
				}))
				defer source.Close()
				client := New()
				defer client.Close("protected")
				resolverMap := map[string]string{"Authorization": "Bearer " + protectedToken, "X-Protected": protectedKey}
				client.SetProtectedHeaders(func(supervisor.Agent) (map[string]string, error) { return resolverMap, nil })
				headers := map[string]string{"X-Literal": ordinaryLiteral}
				if override {
					headers["authorization"] = expectedAuth
				}
				agent := supervisor.Agent{Ref: "protected", URL: source.URL, Transport: "streamable-http", Enabled: true, AdminAttached: true, HeaderCredential: "synthetic-reference", Headers: headers}
				for call := 0; call < 2; call++ {
					var result map[string]any
					var err error
					if scoped {
						result, err = client.CallToolScoped(context.Background(), agent, "echo", nil, strings.Repeat("d", 64))
					} else {
						result, err = client.CallTool(context.Background(), agent, "echo", nil)
					}
					if err != nil {
						t.Fatalf("literal request %d failed: %v", call, err)
					}
					encoded, _ := json.Marshal(result)
					for _, value := range secretValues {
						if strings.Contains(string(encoded), value) {
							t.Fatalf("cached call %d exposed a protected value", call)
						}
					}
				}
				if len(resolverMap) != 2 || resolverMap["Authorization"] != "Bearer "+protectedToken {
					t.Fatal("ordinary override mutated resolver-owned protected headers")
				}
			})
		}
	}
}

func TestProtectedRemoteKeepsFormNoRedirectPolicy(t *testing.T) {
	var forwarded atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/entry" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			return
		}
		forwarded.Add(1)
		remoteSecurityHandler(w, r)
	}))
	defer source.Close()
	client := New()
	client.SetProtectedHeaders(func(supervisor.Agent) (map[string]string, error) {
		return map[string]string{"Authorization": "Bearer synthetic-protected-no-redirect"}, nil
	})
	agent := supervisor.Agent{Ref: "protected", URL: source.URL + "/entry", Transport: "streamable-http", Enabled: true, AdminAttached: true, HeaderCredential: "synthetic-reference"}
	if _, err := client.ListTools(context.Background(), agent); err == nil || forwarded.Load() != 0 {
		t.Fatal("form's stricter no-redirect policy was weakened")
	}
}

func TestProtectedLegacySSEKeepsOriginAndLiteralHeaders(t *testing.T) {
	t.Setenv("MCP_PROTECTED_SSE_FIXTURE", "must-not-be-substituted")
	const token = "Bearer ${MCP_PROTECTED_SSE_FIXTURE}"
	var received atomic.Int64
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer foreign.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != token {
			http.Error(w, "protected SSE literal mismatch", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s/messages\n\n", foreign.URL)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer source.Close()
	client := New()
	client.SetProtectedHeaders(func(supervisor.Agent) (map[string]string, error) {
		return map[string]string{"Authorization": token}, nil
	})
	agent := supervisor.Agent{Ref: "protected-sse", URL: source.URL, Transport: "sse", Enabled: true, AdminAttached: true, HeaderCredential: "synthetic-reference"}
	if _, err := client.ListTools(context.Background(), agent); err == nil || received.Load() != 0 {
		t.Fatal("protected SSE credential reached a foreign origin")
	}
}

func TestProtectedAgentMemoryUsesLiteralHeadersAndRedactsResults(t *testing.T) {
	t.Setenv("MCP_PROTECTED_MEMORY_FIXTURE", "must-not-be-substituted")
	const token = "Bearer ${MCP_PROTECTED_MEMORY_FIXTURE}"
	var received atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != token {
			http.Error(w, "protected REST literal mismatch", http.StatusUnauthorized)
			return
		}
		received.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tools": []any{map[string]any{"name": "fixture", "description": token, "inputSchema": map[string]any{"type": "object"}}}})
	}))
	defer source.Close()
	client := New()
	defer client.Close("protected-memory")
	client.SetProtectedHeaders(func(supervisor.Agent) (map[string]string, error) {
		return map[string]string{"Authorization": token}, nil
	})
	agent := supervisor.Agent{Ref: "protected-memory", URL: source.URL, Transport: "streamable-http", ProtocolAdapter: "agentmemory-rest-v1", Enabled: true, AdminAttached: true, HeaderCredential: "synthetic-reference"}
	for call := 0; call < 2; call++ {
		result, err := client.ListTools(context.Background(), agent)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), "${MCP_PROTECTED_MEMORY_FIXTURE}") {
			t.Fatal("REST result escaped protected header redaction")
		}
	}
	if received.Load() != 2 {
		t.Fatal("REST fixture was not exercised through the cached client")
	}
}
