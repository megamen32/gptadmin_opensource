package mcpclient

import (
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestCallerContextSurvivesEveryChildProtocolAndCannotBeForged(t *testing.T) {
	params := map[string]any{"_meta": map[string]any{CallerContextField: "trusted", "openai/session": "chat"}}
	modern := supervisor.Agent{ProtocolVersion: modernProtocolVersion}
	for name, got := range map[string]any{
		"http-modern":  remoteRequestParams("tools/call", params, modern),
		"http-legacy":  remoteRequestParams("tools/call", params, supervisor.Agent{}),
		"stdio-modern": modernRequestParams("tools/call", params),
	} {
		meta := got.(map[string]any)["_meta"].(map[string]any)
		if meta[CallerContextField] != "trusted" || meta["openai/session"] != "chat" {
			t.Errorf("%s lost the caller context: %v", name, meta)
		}
	}
	clean := WithoutCallerContext(params)["_meta"].(map[string]any)
	if clean[CallerContextField] != nil || clean["openai/session"] != "chat" {
		t.Errorf("client parameters were not cleaned exactly: %v", clean)
	}
	if params["_meta"].(map[string]any)[CallerContextField] != "trusted" {
		t.Error("cleaning changed the caller's own map")
	}
	if got := WithoutCallerContext(nil); got != nil {
		t.Errorf("nil parameters became %v", got)
	}
}
