package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

func TestManagedResourceCooldownBackoffResetAndCancellation(t *testing.T) {
	c := &managedResourceCooldown{}
	now := time.Now()
	first := c.failed("owner", now, 0)
	second := c.failed("owner", now, 0)
	if first != 100*time.Millisecond || second != 200*time.Millisecond {
		t.Fatalf("not exponential: %v %v", first, second)
	}
	for i := 0; i < 20; i++ {
		if delay := c.failed("owner", now, 255); delay > 5*time.Second {
			t.Fatalf("uncapped delay: %v", delay)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if err := c.wait(ctx, "owner", func() bool { called = true; return true }); err == nil || called {
		t.Fatal("cancelled admission opened a stream")
	}
	waitCtx, stop := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	go func() { waitDone <- c.wait(waitCtx, "owner", func() bool { return true }) }()
	stop()
	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("cancelled cooldown was admitted")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled cooldown retained a timer")
	}
	c.success("owner")
	if delay := c.failed("owner", now, 0); delay != first {
		t.Fatal("ack did not reset failures")
	}
	c.success("owner")
	err := c.wait(context.Background(), "owner", func() bool { return false })
	typed, ok := err.(*resourcewire.Error)
	if !ok || typed.Code != resourcewire.Auth {
		t.Fatal("binding was not revalidated before opening")
	}
	c.failed("expired", now.Add(-2*time.Minute), 0)
	c.wait(context.Background(), "other", func() bool { return true })
	if _, exists := c.entries["expired"]; exists {
		t.Fatal("idle cooldown was not expired")
	}
	for i := 0; i < resourceCooldownLimit; i++ {
		c.failed(fmt.Sprintf("key-%d", i), now, 0)
	}
	if err := c.wait(context.Background(), "new-key", func() bool { return true }); err == nil {
		t.Fatal("full cooldown registry admitted untracked retries")
	}
}

func TestManagedMixedTaskFilterRequiresTasksCapability(t *testing.T) {
	s := managedProbeFixture(t)
	r := connectionTestRequest("owner", "probe-owner", 1)
	r.Header.Set("Accept", "application/json, text/event-stream")
	body := map[string]any{"jsonrpc": "2.0", "id": "mixed", "method": "subscriptions/listen", "params": map[string]any{
		"_meta":         map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}},
		"notifications": map[string]any{"resourceSubscriptions": []any{"fixture://inbox"}, "taskIds": []any{"task"}},
	}}
	w := httptest.NewRecorder()
	s.serveManagedResourceSubscription(w, r, Agent{}, body, connectionScope{})
	if !strings.Contains(w.Body.String(), `"code":-32021`) {
		t.Fatalf("missing task capability not reported: %s", w.Body.String())
	}
}

func TestManagedResourceAcceptRequiresBothUsableMediaTypes(t *testing.T) {
	for _, value := range []string{"application/json, text/event-stream", "text/event-stream; q=1, application/json"} {
		if !managedResourceAccepts(value) {
			t.Fatalf("valid Accept rejected: %q", value)
		}
	}
	for _, value := range []string{"text/event-stream", "application/json", "application/json, text/event-stream;q=0", "application/json, not-text/event-stream"} {
		if managedResourceAccepts(value) {
			t.Fatalf("invalid Accept accepted: %q", value)
		}
	}
}

func TestManagedMixedTaskFilterRejectsUnknownTask(t *testing.T) {
	s := managedProbeFixture(t)
	r := connectionTestRequest("owner", "probe-owner", 1)
	r.Header.Set("Accept", "application/json, text/event-stream")
	body := map[string]any{"jsonrpc": "2.0", "id": "mixed", "method": "subscriptions/listen", "params": map[string]any{
		"_meta":         map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}},
		"notifications": map[string]any{"resourceSubscriptions": []any{"fixture://inbox"}, "taskIds": []any{"unknown-task"}},
	}}
	w := httptest.NewRecorder()
	s.serveManagedResourceSubscription(w, r, Agent{AgentID: "mcp:shell:probe:private"}, body, connectionScope{})
	if !strings.Contains(w.Body.String(), `"code":-32602`) {
		t.Fatalf("unknown task must be denied before stream: %s", w.Body.String())
	}
}

func TestManagedPortableResourcesNegotiateWithoutApps(t *testing.T) {
	r := httptest.NewRequest("POST", "/connection/example/mcp", nil)
	r.Header.Set("MCP-Protocol-Version", "2026-07-28")
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	for _, method := range []string{"server/discover", "resources/list", "resources/templates/list", "resources/read", "subscriptions/listen"} {
		body := map[string]any{"method": method, "params": map[string]any{"_meta": meta}}
		if !managedPortableResourceRequest(r, body) {
			t.Fatalf("resource-only %s rejected", method)
		}
	}
	if managedPortableResourceRequest(r, map[string]any{"method": "tools/call", "params": map[string]any{"_meta": meta}}) {
		t.Fatal("unrelated method opted into portable resource path")
	}
	delete(meta, "io.modelcontextprotocol/clientCapabilities")
	if managedPortableResourceRequest(r, map[string]any{"method": "server/discover", "params": map[string]any{"_meta": meta}}) {
		t.Fatal("incomplete metadata changed legacy negotiation")
	}
}

func TestManagedResourceListenRequiresCompleteMetadata(t *testing.T) {
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	body := map[string]any{"jsonrpc": "2.0", "id": "listen", "method": "subscriptions/listen", "params": map[string]any{"_meta": meta, "notifications": map[string]any{"resourceSubscriptions": []any{"fixture://inbox"}}}}
	uris, _, err := managedResourceListenParameters(body)
	if err != nil || len(uris) != 1 || uris[0] != "fixture://inbox" {
		t.Fatalf("resource-only rejected: %#v %v", uris, err)
	}
	delete(meta, "io.modelcontextprotocol/clientInfo")
	if _, _, err := managedResourceListenParameters(body); err == nil {
		t.Fatal("missing clientInfo accepted")
	}
	meta["io.modelcontextprotocol/clientInfo"] = map[string]any{"name": "fixture", "version": "1"}
	delete(meta, "io.modelcontextprotocol/clientCapabilities")
	if _, _, err := managedResourceListenParameters(body); err == nil {
		t.Fatal("missing clientCapabilities accepted")
	}
}

func TestManagedResourceSessionRevocationAndRestart(t *testing.T) {
	s := managedProbeFixture(t)
	child, ok := s.resolveExposedAgent("private")
	if !ok {
		t.Fatal("fixture child missing")
	}
	_, sess, err := s.newConnection(child, "fixture-owner")
	if err != nil {
		t.Fatal(err)
	}
	if !s.managedResourceSessionValid(child.AgentID, sess.Scope, sess.Instance) {
		t.Fatal("valid owner session rejected")
	}
	s.connectionMu.Lock()
	for id, existing := range s.connectionSessions {
		existing.Closing = true
		s.connectionSessions[id] = existing
	}
	s.connectionMu.Unlock()
	if s.managedResourceSessionValid(child.AgentID, sess.Scope, sess.Instance) {
		t.Fatal("closed owner session accepted")
	}
}

func TestManagedResourceSubscriptionAcknowledgement(t *testing.T) {
	request := map[string]bool{"fixture://accepted": true, "fixture://denied": false}
	ack := map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged", "params": map[string]any{
		"_meta":         map[string]any{"io.modelcontextprotocol/subscriptionId": "upstream"},
		"notifications": map[string]any{"resourceSubscriptions": []any{"fixture://accepted", "fixture://denied", "fixture://unrequested"}, "resourcesListChanged": true},
	}}
	filter, ok := managedResourceAcknowledgement(ack, "upstream", "downstream", request, false)
	if !ok || len(filter.allowed) != 1 || !filter.allowed["fixture://accepted"] || filter.listChanged {
		t.Fatalf("ack was not intersected: %#v", filter)
	}
	if _, ok := managedResourceAcknowledgement(ack, "wrong", "downstream", request, true); ok {
		t.Fatal("accepted foreign ack")
	}
	mapValue(mapValue(ack["params"])["notifications"])["resourcesListChanged"] = []any{true}
	if got, ok := managedResourceAcknowledgement(ack, "upstream", "downstream", request, true); !ok || got.listChanged {
		t.Fatal("malformed list-change flag accepted")
	}
	ack["method"] = "notifications/resources/updated"
	if _, ok := managedResourceAcknowledgement(ack, "upstream", "downstream", request, true); ok {
		t.Fatal("accepted event as ack")
	}
}

func TestManagedResourceSubscriptionFiltersUpstreamEvents(t *testing.T) {
	filter := managedResourceFilter{upstreamID: "upstream", downstreamID: "downstream", allowed: map[string]bool{"fixture://accepted": true}, listChanged: true}
	message := func(method string, id, uri any) map[string]any {
		params := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}}
		if uri != nil {
			params["uri"] = uri
		}
		return map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	}
	for _, event := range []map[string]any{
		message("notifications/resources/updated", "other", "fixture://accepted"),
		message("notifications/resources/updated", "upstream", "fixture://denied"),
		message("notifications/resources/updated", "upstream", nil),
		message("notifications/tasks", "upstream", nil),
		{"jsonrpc": "1.0", "method": "notifications/resources/updated", "params": map[string]any{"uri": "fixture://accepted", "_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": "upstream"}}},
	} {
		if _, ok := filter.remap(event); ok {
			t.Fatalf("forwarded foreign event: %#v", event)
		}
	}
	for _, event := range []map[string]any{message("notifications/resources/updated", "upstream", "fixture://accepted"), message("notifications/resources/list_changed", "upstream", nil)} {
		mapped, ok := filter.remap(event)
		if !ok || mapValue(mapValue(mapped["params"])["_meta"])["io.modelcontextprotocol/subscriptionId"] != "downstream" {
			t.Fatalf("bad mapped event: %#v", mapped)
		}
		if mapValue(mapValue(event["params"])["_meta"])["io.modelcontextprotocol/subscriptionId"] != "upstream" {
			t.Fatal("mutated upstream event")
		}
	}
	filter.listChanged = false
	if _, ok := filter.remap(message("notifications/resources/list_changed", "upstream", nil)); ok {
		t.Fatal("unacknowledged list change forwarded")
	}
}

func TestManagedResourceSubscriptionNumericIDSurvivesJSONDecoding(t *testing.T) {
	var event map[string]any
	if err := json.Unmarshal([]byte(`{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"fixture://accepted","_meta":{"io.modelcontextprotocol/subscriptionId":1}}}`), &event); err != nil {
		t.Fatal(err)
	}
	filter := managedResourceFilter{upstreamID: int64(1), downstreamID: "listener", allowed: map[string]bool{"fixture://accepted": true}}
	if _, ok := filter.remap(event); !ok {
		t.Fatal("numeric ID rejected after JSON decoding")
	}
}
