package hub

import (
	"encoding/json"
	"testing"
)

func TestQueueEnvironmentStrictStrings(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		ok          bool
	}{
		{"absent", "", true}, {"null-map", "null", true},
		{"strings", `{"fixture":"", "other":"line\\nword"}`, true},
		{"object-value", `{"fixture":{}}`, false},
		{"array-value", `{"fixture":[]}`, false},
		{"number-value", `{"fixture":1}`, false},
		{"null-value", `{"fixture":null}`, false},
		{"boolean-value", `{"fixture":true}`, false},
		{"wrong-container", `[]`, false},
		{"malformed", `{"fixture":`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := queueEnvironment(json.RawMessage(tc.value))
			if ok != tc.ok || (!ok && got != nil) {
				t.Fatalf("unexpected environment decision: %v", ok)
			}
		})
	}
}

func TestQueueDecodeRejectsNonEnvironmentCorruptionWithoutReceipt(t *testing.T) {
	for _, input := range []string{
		`{"id":"qa","env":{"X":1},"timeout":{}}`,
		`{"id":"qa","env":{"X":1},"original_command":"YQ=="}`,
		`{"env":{"X":1}}`,
	} {
		job, found, err := decodeQueueReply([]byte(input))
		if found || err == nil || job.ID != "" || job.Cmd != "" || job.ToolName != "" {
			t.Fatal("a malformed envelope must not become an execution or a result")
		}
	}
}
