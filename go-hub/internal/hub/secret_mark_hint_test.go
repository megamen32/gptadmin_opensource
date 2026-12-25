package hub

import (
	"reflect"
	"testing"
)

// Table test for the mark hint on MCP results (finding 7). The input is an
// already masked result; only results that show a visible mark change.
func TestSecretMarkHintForRPC(t *testing.T) {
	hint := map[string]any{"type": "text", "text": secretMarkHint}
	visible := map[string]any{"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}}}
	visibleStructured := map[string]any{"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}},
		"structuredContent": map[string]any{"stdout": "out <secret:router>"}}
	hiddenOnly := map[string]any{"content": []any{map[string]any{"type": "text", "text": "out <secret:hidden>"}}}
	cases := []struct {
		name   string
		method string
		tool   string
		in     any
		want   any
	}{
		{"visible mark gets one content item", "tools/call", "job", rpcWithResult(visible), rpcWithResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}, hint}})},
		{"structured object gets secret_hint", "tools/call", "execute", rpcWithResult(visibleStructured), rpcWithResult(map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": "out <secret:router>"}, hint},
			"structuredContent": map[string]any{"stdout": "out <secret:router>", "secret_hint": secretMarkHint}})},
		{"hidden only is unchanged", "tools/call", "job", rpcWithResult(hiddenOnly), rpcWithResult(hiddenOnly)},
		{"secret_request is excluded", "tools/call", "secret_request", rpcWithResult(visible), rpcWithResult(visible)},
		{"secret_status is excluded", "tools/call", "secret_status", rpcWithResult(visible), rpcWithResult(visible)},
		{"schema is excluded", "tools/call", "schema", rpcWithResult(visible), rpcWithResult(visible)},
		{"discover is excluded", "tools/call", "discover", rpcWithResult(visible), rpcWithResult(visible)},
		{"other methods are unchanged", "tools/list", "job", rpcWithResult(visible), rpcWithResult(visible)},
		{"error responses are unchanged", "tools/call", "job", map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -32000}}, map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -32000}}},
		{"already hinted is not hinted twice", "tools/call", "job", rpcWithResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}, hint}}), rpcWithResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}, hint}})},
		{"non-object structuredContent gets no field", "tools/call", "job", rpcWithResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}}, "structuredContent": "text"}), rpcWithResult(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}, hint}, "structuredContent": "text"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := secretMarkHintForRPC(tc.method, tc.tool, tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("secretMarkHintForRPC = %#v\nwant %#v", got, tc.want)
			}
		})
	}
}

// The hint is added once: applying the function to its own output changes nothing.
func TestSecretMarkHintForRPCIsIdempotent(t *testing.T) {
	once := secretMarkHintForRPC("tools/call", "job", rpcWithResult(map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "out <secret:router>"}}}))
	if twice := secretMarkHintForRPC("tools/call", "job", once); !reflect.DeepEqual(twice, once) {
		t.Fatalf("second application changed the result: %#v", twice)
	}
}

// Plain results (/mcp-relay/call) get a top-level secret_hint, with the same exclusions.
func TestSecretMarkHintForPlain(t *testing.T) {
	cases := []struct {
		name string
		tool string
		in   any
		want any
	}{
		{"visible mark gets secret_hint", "job", map[string]any{"stdout": "x <secret:router>"},
			map[string]any{"stdout": "x <secret:router>", "secret_hint": secretMarkHint}},
		{"hidden only is unchanged", "job", map[string]any{"stdout": "x <secret:hidden>"}, map[string]any{"stdout": "x <secret:hidden>"}},
		{"excluded tool is unchanged", "secret_status", map[string]any{"stdout": "x <secret:router>"}, map[string]any{"stdout": "x <secret:router>"}},
		{"existing hint is kept", "job", map[string]any{"stdout": "x <secret:router>", "secret_hint": "old"}, map[string]any{"stdout": "x <secret:router>", "secret_hint": "old"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := secretMarkHintForPlain(tc.tool, tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("secretMarkHintForPlain = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func rpcWithResult(result map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": 1, "result": result}
}

// The notes on a tool envelope reach the value a script reads, when the value is an object.
func TestWithCodeModeSecretNotes(t *testing.T) {
	notes := []string{"<secret:router> inside a here-document was left as text."}
	cases := []struct {
		name     string
		response map[string]any
		value    any
		want     any
	}{
		{"object value gets the notes", map[string]any{"secret_notes": notes}, map[string]any{"stdout": "x"},
			map[string]any{"stdout": "x", "secret_notes": notes}},
		{"no notes leaves the value", map[string]any{"response": 1}, map[string]any{"stdout": "x"}, map[string]any{"stdout": "x"}},
		{"non-object value is unchanged", map[string]any{"secret_notes": notes}, "text", "text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := withCodeModeSecretNotes(tc.response, tc.value); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("withCodeModeSecretNotes = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// Clients show content when it is not empty and structuredContent otherwise, so
// a hint placed alone in an empty content list would hide the real output.
func TestSecretMarkHintKeepsEmptyContentEmpty(t *testing.T) {
	out := secretMarkHintForRPC("tools/call", "exec", rpcWithResult(map[string]any{
		"content": []any{}, "structuredContent": map[string]any{"stdout": "<secret:router>"}}))
	result := mapValue(mapValue(out)["result"])
	if len(contentItems(result)) != 0 {
		t.Fatalf("empty content must stay empty: %v", result)
	}
	if mapValue(result["structuredContent"])["secret_hint"] != secretMarkHint {
		t.Fatalf("structuredContent must carry the hint: %v", result)
	}
}
