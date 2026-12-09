package hub

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func TestModernAppsConnectionScopedAndMetadataFiltered(t *testing.T) {
	s := &Server{}
	agent := Agent{AgentID: "mcp:shell:a:app", Meta: map[string]any{"parent_server_id": "shell:a", "child_ref": "app", "connection_instance": "one"}}
	var wg sync.WaitGroup
	scopes := make(chan string, 20)
	for i := 0; i < cap(scopes); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := s.modernConnection(agent, "owner")
			if err != nil {
				t.Error(err)
				return
			}
			scopes <- sess.Scope
		}()
	}
	wg.Wait()
	close(scopes)
	first := ""
	for scope := range scopes {
		if first == "" {
			first = scope
		}
		if scope != first {
			t.Fatal("concurrent requests did not share the owner's scope")
		}
	}
	other, err := s.modernConnection(agent, "other")
	if err != nil || other.Scope == first {
		t.Fatal("different principal shares owner scope", err)
	}
	agent.Meta["connection_instance"] = "two"
	newInstance, err := s.modernConnection(agent, "owner")
	if err != nil || newInstance.Scope == first {
		t.Fatal("changed connector shares stale scope", err)
	}
	meta := connectionAppsMetadata(map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/clientInfo": map[string]any{"name": "host", "version": "1", "private": "do-not-forward"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{
			mcpAppsExtension: map[string]any{"mimeTypes": []any{"text/html;profile=mcp-app"}, "private": "do-not-forward"},
			"private":        "do-not-forward",
		}}, "private": "do-not-forward",
	}})
	b, _ := json.Marshal(meta)
	if strings.Contains(string(b), "do-not-forward") || !strings.Contains(string(b), "text/html;profile=mcp-app") {
		t.Fatalf("metadata was not filtered: %s", b)
	}
}
