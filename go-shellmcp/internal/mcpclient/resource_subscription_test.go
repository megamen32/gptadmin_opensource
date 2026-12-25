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
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestResourceSubscriptionFramesAreBoundedButStreamIsNot(t *testing.T) {
	const frame = "data: {\"uri\":\"fixture://inbox\"}\n\n"
	reader := newResourceEventReader(strings.NewReader(strings.Repeat(frame, 3000)))
	for i := 0; i < 3000; i++ {
		if _, err := reader.next(); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	oversized := newResourceEventReader(strings.NewReader(strings.Repeat("data: "+strings.Repeat("x", 1000)+"\n", 70) + "\n"))
	if _, err := oversized.next(); err == nil {
		t.Fatal("oversized multi-line event accepted")
	}
	line := newResourceEventReader(strings.NewReader("data: " + strings.Repeat("x", 70000) + "\n\n"))
	if _, err := line.next(); err == nil {
		t.Fatal("oversized line accepted")
	}
}

func TestResourceSubscriptionRejectsLegacyAndNonStream(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"error":"unsupported"}`)
	}))
	defer server.Close()
	agent := supervisor.Agent{Ref: "fixture", URL: server.URL, Transport: "streamable-http", ProtocolVersion: "legacy", Enabled: true}
	session := &streamableSession{httpClient: server.Client(), agent: agent}
	if _, _, err := session.openResourceSubscription(context.Background(), nil); err == nil || requests.Load() != 0 {
		t.Fatal("legacy child must be rejected before dispatch")
	}
	session.agent.ProtocolVersion = modernProtocolVersion
	session.protocolVersion.Store(modernProtocolVersion)
	if _, _, err := session.openResourceSubscription(context.Background(), nil); err == nil || requests.Load() != 1 {
		t.Fatal("non-streaming response accepted")
	}
}

func TestResourceSubscriptionOpensRealStreamWithoutToolCall(t *testing.T) {
	seen := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		seen <- payload
		if r.Header.Get("Mcp-Method") != "subscriptions/listen" || r.Header.Get("MCP-Protocol-Version") != modernProtocolVersion || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			http.Error(w, "bad headers", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"id\":%v}\n\n", payload["id"])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	agent := supervisor.Agent{Ref: "fixture", URL: server.URL, Transport: "streamable-http", ProtocolVersion: modernProtocolVersion, Enabled: true}
	session := &streamableSession{httpClient: &http.Client{Timeout: time.Millisecond}, agent: agent}
	session.protocolVersion.Store(modernProtocolVersion)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, id, err := session.openResourceSubscription(ctx, map[string]any{"notifications": map[string]any{"resourceSubscriptions": []string{"fixture://inbox"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	message, err := readSSEData(newSSEScanner(body))
	if err != nil || len(message) == 0 {
		t.Fatalf("stream unreadable: %s %v", message, err)
	}
	request := <-seen
	if request["method"] != "subscriptions/listen" || request["id"] != float64(id) {
		t.Fatalf("wrong request: %#v", request)
	}
	params := request["params"].(map[string]any)
	if params["_meta"] == nil {
		t.Fatal("missing modern metadata")
	}
}
