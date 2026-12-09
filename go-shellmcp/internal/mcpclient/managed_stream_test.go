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

func TestScopedManagedStreamAndConcurrentRequest(t *testing.T) {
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
			fmt.Fprint(w, "data: {\"method\":\"ack\"}\n\ndata: {\"method\":\"updated\"}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(cancelled)
			return
		}
		if call.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"2025-03-26","tools":[]}}`, call.ID)
	}))
	defer child.Close()
	c := New()
	defer c.CloseAll()
	agent := supervisor.Agent{Ref: "child", URL: child.URL, Transport: "streamable-http", ProtocolVersion: modernProtocolVersion, Enabled: true}
	scope := strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan string, 2)
	done := make(chan error, 1)
	go func() {
		done <- c.ListenResourceScoped(ctx, agent, scope, map[string]any{}, func(_ int64, data []byte) error { events <- string(data); return nil })
	}()
	for _, want := range []string{"ack", "updated"} {
		select {
		case got := <-events:
			if !strings.Contains(got, want) {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stream frame timeout")
		}
	}
	if _, err := c.RequestScoped(ctx, agent, scope, "tools/list", nil); err != nil {
		t.Fatal(err)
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
		t.Fatal("child stream was not cancelled")
	}
}
