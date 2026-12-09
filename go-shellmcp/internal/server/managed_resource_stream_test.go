package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

func TestManagedResourceStreamExecutorAndConcurrentRequest(t *testing.T) {
	cancelled := make(chan struct{})
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil {
			t.Error("invalid request")
			return
		}
		if call.Method == "subscriptions/listen" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"method\":\"notifications/subscriptions/acknowledged\"}\n\ndata: {\"method\":\"notifications/resources/updated\"}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(cancelled)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"resources":[{"uri":"fixture://a"}]}}`, call.ID)
	}))
	defer child.Close()
	s := New(Config{Name: "test-node", MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
	defer s.Close()
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "child", "transport": "streamable-http", "protocol_version": "2026-07-28", "url": child.URL, "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	agent, err := s.supervisor.Agent("child")
	if err != nil {
		t.Fatal(err)
	}
	scope := strings.Repeat("a", 64)
	instance := s.mcpConnectionInstance("child")
	req := resourcewire.Request{Target: "mcp:shell:test-node:child", Ref: "child", Scope: scope, Instance: instance, PrincipalRef: mcpCatalogConfigDigest(agent), Correlation: "one", ResourceURIs: []string{"fixture://a"}}
	for _, mutation := range []func(*resourcewire.Request){
		func(r *resourcewire.Request) { r.Instance = strings.Repeat("b", 64) },
		func(r *resourcewire.Request) { r.PrincipalRef = strings.Repeat("c", 64) },
		func(r *resourcewire.Request) { r.Scope = "invalid" },
	} {
		bad := req
		mutation(&bad)
		err := s.StreamManagedResource(context.Background(), bad, func(resourcewire.Frame) error { t.Error("unauthorized frame"); return nil })
		if typed, ok := err.(*resourcewire.Error); !ok || typed.Code != resourcewire.Auth {
			t.Fatalf("invalid binding: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan resourcewire.Frame, 2)
	done := make(chan error, 1)
	go func() {
		done <- s.StreamManagedResource(ctx, req, func(frame resourcewire.Frame) error { frames <- frame; return nil })
	}()
	for _, kind := range []string{"ack", "event"} {
		select {
		case frame := <-frames:
			if frame.Kind != kind || frame.Correlation != req.Correlation || frame.UpstreamID == 0 {
				t.Fatalf("unexpected frame: %+v", frame)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("frame timeout")
		}
	}
	_, err = s.mcpChildRequest(ctx, map[string]any{"ref": "child", "method": "resources/list", "_connection_scope": scope, "_connection_instance": instance, "_connection_expires_at": time.Now().Add(time.Minute).UnixMilli()})
	if err != nil {
		t.Fatalf("concurrent short child call: %v", err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not cancel")
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not cancel")
	}
}

func TestManagedResourceStreamFailureClassification(t *testing.T) {
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "private upstream response", http.StatusForbidden)
	}))
	defer forbidden.Close()
	closedStream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer closedStream.Close()
	jsonReply := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil {
			t.Error("invalid request")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		code, id := -32601, string(call.ID)
		switch r.URL.Path {
		case "/other":
			code = -32602
		case "/wrong-id":
			id = "999999"
		case "/oversized":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":%q}}`, id, strings.Repeat("x", 9000))
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"private upstream response"}}`, id, code)
	}))
	defer jsonReply.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	offline := "http://" + listener.Addr().String()
	listener.Close()
	for _, tc := range []struct{ name, url, code string }{
		{"forbidden", forbidden.URL, resourcewire.Auth},
		{"offline", offline, resourcewire.Offline},
		{"stream_ended", closedStream.URL, resourcewire.Gap},
		{"method_not_found", jsonReply.URL, resourcewire.Unsupported},
		{"other_rpc_error", jsonReply.URL + "/other", resourcewire.Gap},
		{"wrong_rpc_id", jsonReply.URL + "/wrong-id", resourcewire.Gap},
		{"oversized_json", jsonReply.URL + "/oversized", resourcewire.Gap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Name: "test-node", MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
			defer s.Close()
			if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "child", "transport": "streamable-http", "protocol_version": "2026-07-28", "url": tc.url, "enabled": true}}); err != nil {
				t.Fatal(err)
			}
			agent, err := s.supervisor.Agent("child")
			if err != nil {
				t.Fatal(err)
			}
			req := resourcewire.Request{Target: "mcp:shell:test-node:child", Ref: "child", Scope: strings.Repeat("a", 64), Instance: s.mcpConnectionInstance("child"), PrincipalRef: mcpCatalogConfigDigest(agent), Correlation: "one", ResourceURIs: []string{"fixture://a"}}
			err = s.StreamManagedResource(context.Background(), req, func(resourcewire.Frame) error { t.Error("unexpected event"); return nil })
			typed, ok := err.(*resourcewire.Error)
			if !ok || typed.Code != tc.code || strings.Contains(err.Error(), "private upstream response") {
				t.Fatalf("got %v, want %s without response body", err, tc.code)
			}
		})
	}
}

func TestManagedResourceListChangedStream(t *testing.T) {
	requests := make(chan map[string]any, 1)
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Params map[string]any `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil {
			t.Error("invalid request")
			return
		}
		requests <- call.Params
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"method\":\"notifications/resources/list_changed\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer child.Close()
	s := New(Config{Name: "test-node", MCPConfig: filepath.Join(t.TempDir(), "mcp.json"), SpillDir: t.TempDir()})
	defer s.Close()
	if _, err := s.mcpManage(map[string]any{"action": "upsert", "config": map[string]any{"ref": "child", "transport": "streamable-http", "protocol_version": "2026-07-28", "url": child.URL, "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	agent, err := s.supervisor.Agent("child")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := resourcewire.Request{Target: "mcp:shell:test-node:child", Ref: "child", Scope: strings.Repeat("d", 64), Instance: s.mcpConnectionInstance("child"), PrincipalRef: mcpCatalogConfigDigest(agent), Correlation: "one", ResourceListChanged: true}
	empty := req
	empty.ResourceListChanged = false
	if err := s.StreamManagedResource(ctx, empty, func(resourcewire.Frame) error { return nil }); err == nil {
		t.Fatal("empty subscription must be rejected")
	}
	frames := make(chan resourcewire.Frame, 1)
	done := make(chan error, 1)
	go func() {
		done <- s.StreamManagedResource(ctx, req, func(frame resourcewire.Frame) error { frames <- frame; return nil })
	}()
	select {
	case params := <-requests:
		filter, _ := params["notifications"].(map[string]any)
		if filter["resourcesListChanged"] != true || filter["resourceSubscriptions"] != nil {
			t.Fatalf("wrong upstream filter: %#v", filter)
		}
	case err := <-done:
		t.Fatalf("stream ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request timeout")
	}
	select {
	case frame := <-frames:
		if !strings.Contains(string(frame.Data), "notifications/resources/list_changed") {
			t.Fatalf("wrong frame: %s", frame.Data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("frame timeout")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not cancel")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	req.ResourceURIs = []string{"fixture://a"}
	go func() {
		done <- s.StreamManagedResource(ctx2, req, func(frame resourcewire.Frame) error { frames <- frame; return nil })
	}()
	select {
	case params := <-requests:
		filter, _ := params["notifications"].(map[string]any)
		uris, _ := filter["resourceSubscriptions"].([]any)
		if filter["resourcesListChanged"] != true || len(uris) != 1 || uris[0] != "fixture://a" {
			t.Fatalf("wrong mixed upstream filter: %#v", filter)
		}
	case err := <-done:
		t.Fatalf("mixed stream ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("mixed upstream request timeout")
	}
	select {
	case <-frames:
	case <-time.After(5 * time.Second):
		t.Fatal("mixed frame timeout")
	}
	cancel2()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("mixed stream did not cancel")
	}
}
