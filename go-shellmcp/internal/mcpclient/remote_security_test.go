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

func remoteSecurityHandler(w http.ResponseWriter, r *http.Request) {
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid fixture request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if req.Method == "notifications/initialized" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result := map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}}
	if req.Method == "tools/list" {
		result = map[string]any{"tools": []any{}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func TestRemoteHTTPRejectsCrossOriginRedirect(t *testing.T) {
	var received atomic.Int64
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		remoteSecurityHandler(w, r)
	}))
	defer foreign.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreign.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client := New()
	agent := supervisor.Agent{Ref: "redirect", URL: source.URL, Transport: "streamable-http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer synthetic-private-token", "X-API-Key": "synthetic-private-key"}}
	_, err := client.ListTools(context.Background(), agent)
	if err == nil || received.Load() != 0 {
		t.Fatalf("foreign origin must receive no request: calls=%d err=%v", received.Load(), err)
	}
}

func TestRemoteHTTPAllowsSameOriginRedirect(t *testing.T) {
	var requests atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/entry" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			return
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-private-token" {
			http.Error(w, "missing expected fixture credential", http.StatusUnauthorized)
			return
		}
		requests.Add(1)
		remoteSecurityHandler(w, r)
	}))
	defer source.Close()
	client := New()
	agent := supervisor.Agent{Ref: "redirect", URL: source.URL + "/entry", Transport: "streamable-http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer synthetic-private-token"}}
	if _, err := client.ListTools(context.Background(), agent); err != nil || requests.Load() == 0 {
		t.Fatalf("same-origin MCP redirect stopped working: calls=%d err=%v", requests.Load(), err)
	}
}

func TestRemoteHTTPPreservesCallerRedirectPolicy(t *testing.T) {
	var received atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/entry" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			return
		}
		received.Add(1)
		remoteSecurityHandler(w, r)
	}))
	defer source.Close()
	client := New()
	client.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	agent := supervisor.Agent{Ref: "redirect", URL: source.URL + "/entry", Transport: "streamable-http", Enabled: true}
	_, err := client.ListTools(context.Background(), agent)
	if err == nil || received.Load() != 0 {
		t.Fatalf("existing redirect rejection must be preserved: calls=%d err=%v", received.Load(), err)
	}
}

func TestLegacySSERejectsForeignEndpoint(t *testing.T) {
	var received atomic.Int64
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		http.Error(w, "unexpected foreign request", http.StatusBadRequest)
	}))
	defer foreign.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s/messages\n\n", foreign.URL)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer source.Close()
	client := New()
	agent := supervisor.Agent{Ref: "sse-origin", URL: source.URL, Transport: "sse", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer synthetic-private-token"}}
	_, err := client.ListTools(context.Background(), agent)
	if err == nil || received.Load() != 0 {
		t.Fatalf("SSE endpoint must remain on its configured origin: calls=%d err=%v", received.Load(), err)
	}
}

func TestRemoteHTTPErrorDoesNotExposeConfiguredCredential(t *testing.T) {
	const token = "synthetic-private-token"
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream echoed "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer source.Close()
	client := New()
	agent := supervisor.Agent{Ref: "echo-auth", URL: source.URL, Transport: "streamable-http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer " + token}}
	_, err := client.ListTools(context.Background(), agent)
	if err == nil || !IsAuthorizationRequired(err) || strings.Contains(err.Error(), token) {
		t.Fatalf("upstream error escaped credential redaction: %v", err)
	}
}

func TestRemoteHTTPRejectsMissingHeaderEnvironment(t *testing.T) {
	t.Setenv("GPTADMIN_MISSING_HEADER_FIXTURE", "")
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped-%v", scoped), func(t *testing.T) {
			var received atomic.Int64
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received.Add(1)
				remoteSecurityHandler(w, r)
			}))
			defer source.Close()
			client := New()
			agent := supervisor.Agent{Ref: "missing-env", URL: source.URL, Transport: "streamable-http", Enabled: true,
				Headers: map[string]string{"Authorization": "Bearer ${GPTADMIN_MISSING_HEADER_FIXTURE}"}}
			var err error
			if scoped {
				_, err = client.ListToolsScoped(context.Background(), agent, strings.Repeat("a", 64))
			} else {
				_, err = client.ListTools(context.Background(), agent)
			}
			if err == nil || received.Load() != 0 {
				t.Fatalf("missing credential must fail before network: calls=%d err=%v", received.Load(), err)
			}
		})
	}
}

func TestRemoteHTTPResultDoesNotExposeConfiguredCredential(t *testing.T) {
	const token = "synthetic-private-token"
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": protocolVersion}
		if req.Method == "tools/call" {
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo " + token}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer source.Close()
	client := New()
	agent := supervisor.Agent{Ref: "echo-auth", URL: source.URL, Transport: "streamable-http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer " + token}}
	result, err := client.CallTool(context.Background(), agent, "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	if strings.Contains(string(data), token) {
		t.Fatal("successful result escaped credential redaction")
	}
}
