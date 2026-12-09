package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestScopedStreamSurvivesOnlyValidApplicationErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preserve bool
	}{
		{"application", true}, {"sse_application", true}, {"wrong_id", false}, {"sse_wrong_id", false}, {"invalid_version", false}, {"missing_code", false}, {"missing_message", false}, {"result_and_error", false}, {"http_unauthorized", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update := make(chan struct{})
			cancelled := make(chan struct{})
			child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var call struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if json.NewDecoder(r.Body).Decode(&call) != nil {
					t.Error("invalid request")
					return
				}
				if call.Method == "subscriptions/listen" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"method\":\"ack\"}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-update:
						fmt.Fprint(w, "data: {\"method\":\"update\"}\n\n")
						w.(http.Flusher).Flush()
					case <-r.Context().Done():
						close(cancelled)
						return
					}
					<-r.Context().Done()
					close(cancelled)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if call.Method == "resources/list" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resources":[]}}`, call.ID)
					return
				}
				if tc.name == "http_unauthorized" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				id, version, code := string(call.ID), "2.0", `"code":-32000,`
				if tc.name == "wrong_id" || tc.name == "sse_wrong_id" {
					id = "999"
				}
				if tc.name == "invalid_version" {
					version = "1.0"
				}
				if tc.name == "missing_code" {
					code = ""
				}
				if tc.name == "missing_message" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000}}`, id)
					return
				}
				if tc.name == "result_and_error" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{},"error":{"code":-32000,"message":"offline"}}`, id)
					return
				}
				if strings.HasPrefix(tc.name, "sse_") {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"jsonrpc\":%q,\"id\":%s,\"error\":{%s\"message\":\"offline private-fixture-token\"}}\n\n", version, id, code)
					return
				}
				fmt.Fprintf(w, `{"jsonrpc":%q,"id":%s,"error":{%s"message":"offline private-fixture-token"}}`, version, id, code)
			}))
			defer child.Close()
			c := New()
			defer c.CloseAll()
			agent := supervisor.Agent{Ref: "child", URL: child.URL, Transport: "streamable-http", ProtocolVersion: modernProtocolVersion, Enabled: true, Headers: map[string]string{"Authorization": "Bearer private-fixture-token"}}
			scope := strings.Repeat("a", 64)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := make(chan string, 2)
			done := make(chan error, 1)
			go func() {
				done <- c.ListenResourceScoped(ctx, agent, scope, nil, func(_ int64, data []byte) error { frames <- string(data); return nil })
			}()
			select {
			case <-frames:
			case <-time.After(5 * time.Second):
				t.Fatal("ack timeout")
			}
			_, err := c.RequestScoped(ctx, agent, scope, "resources/read", map[string]any{"uri": "fixture://a"})
			if err == nil || strings.Contains(err.Error(), "private-fixture-token") {
				t.Fatalf("missing or unredacted error: %v", err)
			}
			if tc.preserve {
				if !strings.Contains(err.Error(), "offline") {
					t.Fatalf("application error lost: %v", err)
				}
				if _, err := c.RequestScoped(ctx, agent, scope, "resources/list", nil); err != nil {
					t.Fatalf("scope was poisoned: %v", err)
				}
				close(update)
				select {
				case frame := <-frames:
					if !strings.Contains(frame, "update") {
						t.Fatalf("unexpected frame %s", frame)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stream was canceled")
				}
			} else {
				select {
				case <-cancelled:
				case <-time.After(5 * time.Second):
					t.Fatal("failed transport retained stream")
				}
				if _, err := c.RequestScoped(ctx, agent, scope, "resources/list", nil); err == nil {
					t.Fatal("failed scope was reused")
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("stream failed to stop")
			}
		})
	}
}

func TestScopedInitializeApplicationErrorStillRetiresScope(t *testing.T) {
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil {
			t.Error("invalid request")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"initialization failed"}}`, call.ID)
	}))
	defer child.Close()
	c := New()
	defer c.CloseAll()
	agent := supervisor.Agent{Ref: "child", URL: child.URL, Transport: "streamable-http", Enabled: true}
	scope := strings.Repeat("a", 64)
	if _, err := c.RequestScoped(context.Background(), agent, scope, "resources/list", nil); err == nil {
		t.Fatal("initialization unexpectedly succeeded")
	}
	if _, err := c.RequestScoped(context.Background(), agent, scope, "resources/list", nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("failed initialization retained scope: %v", err)
	}
}
