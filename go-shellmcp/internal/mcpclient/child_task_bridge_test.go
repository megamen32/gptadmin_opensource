package mcpclient

import (
	"context"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

func TestChildTasksNegotiatesOnlyOnBoundToolOrPoll(t *testing.T) {
	agent := supervisor.Agent{ProtocolVersion: modernProtocolVersion, TaskBridge: true}
	optedIn := context.WithValue(context.Background(), childTaskCapabilityKey{}, true)
	for _, tc := range []struct {
		method   string
		ctx      context.Context
		expected bool
	}{
		{"server/discover", optedIn, false},
		{"tools/call", context.Background(), false},
		{"tools/call", optedIn, true},
		{"tasks/get", optedIn, true},
		{"tasks/update", optedIn, false},
	} {
		in := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{
			"extensions": map[string]any{childTasksExtension: map[string]any{}},
		}}}
		params := withChildTaskCapability(tc.ctx, agent, tc.method, remoteRequestParams(tc.method, in, agent)).(map[string]any)
		meta := params["_meta"].(map[string]any)
		caps := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
		extensions := caps["extensions"].(map[string]any)
		_, has := extensions[childTasksExtension]
		if has != tc.expected {
			t.Fatalf("%s task capability got %v, want %v", tc.method, has, tc.expected)
		}
	}
}

func TestChildTasksRequireModernProviderDiscovery(t *testing.T) {
	result := map[string]any{
		"resultType":        "complete",
		"supportedVersions": []any{modernProtocolVersion},
		"capabilities":      map[string]any{"extensions": map[string]any{childTasksExtension: map[string]any{}}},
	}
	if !supportsChildTasks(result) {
		t.Fatal("provider's exact Tasks declaration not recognized")
	}
	result["supportedVersions"] = []any{protocolVersion}
	if supportsChildTasks(result) {
		t.Fatal("must not negotiate Tasks if provider only supports the old wire version")
	}
}

func TestChildTasksContinuationRejectsAChangedEffectiveCredential(t *testing.T) {
	t.Setenv("CHILD_TASK_FIXTURE_AUTH", "example-before")
	agent := supervisor.Agent{
		Ref: "task-fixture", Enabled: true, TaskBridge: true, ProtocolVersion: modernProtocolVersion,
		Transport: "streamable-http", URL: "https://example.test/mcp", ConnectionMode: "stateless",
		OwnerProfileID: "fixture-owner", Headers: map[string]string{"Authorization": "Bearer ${CHILD_TASK_FIXTURE_AUTH}"},
	}
	fingerprint, ok := childTaskRecoveryFingerprint(agent)
	if !ok {
		t.Fatal("stateless registered child should have an exact binding")
	}
	t.Setenv("CHILD_TASK_FIXTURE_AUTH", "example-after")
	changed, ok := childTaskRecoveryFingerprint(agent)
	if !ok || changed == fingerprint {
		t.Fatal("continuation must be fenced on credential change")
	}
	if _, err := New().ResumeChildTask(context.Background(), agent, strings.Repeat("a", 64),
		ChildTaskContinuation{TaskID: "fixture", Binding: fingerprint, PollMS: 250}); err == nil ||
		!strings.Contains(err.Error(), "binding cannot be verified") {
		t.Fatalf("changed credential should be rejected before the first poll: %v", err)
	}
	agent.ConnectionMode = "session"
	if _, ok := childTaskRecoveryFingerprint(agent); ok {
		t.Fatal("can't reuse a lost session-oriented child connection")
	}
}
