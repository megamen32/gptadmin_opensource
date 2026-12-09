package mcpclient

import (
	"reflect"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestModernAppsMetadataAllowlist(t *testing.T) {
	input := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion": modernProtocolVersion,
		"io.modelcontextprotocol/clientInfo":      map[string]any{"name": "host", "version": "2", "secret": "NO"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{
			"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []any{"text/html;profile=mcp-app"}, "private": "NO"},
			"private":                    map[string]any{"secret": "NO"},
		}},
		"private": "NO",
	}}
	got := remoteRequestParams("resources/read", input, supervisor.Agent{ProtocolVersion: modernProtocolVersion}).(map[string]any)["_meta"]
	want := map[string]any{
		"io.modelcontextprotocol/protocolVersion": modernProtocolVersion,
		"io.modelcontextprotocol/clientInfo":      map[string]any{"name": "host", "version": "2"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{
			"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []any{"text/html;profile=mcp-app"}},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata allowlist mismatch: got %#v", got)
	}
}
