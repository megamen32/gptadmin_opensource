package hub

import (
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

func TestNativeOperationSequenceBindsVerifiedPrincipalAndExecutor(t *testing.T) {
	meta := map[string]any{
		"com.gptadmin/operationID":   "invocation",
		nativeOperationSequenceField: "9007199254740993",
		"stream":                     "must-not-contribute",
	}
	claims := map[string]any{"sub": "owner", "client_id": "client", "connection_id": "lineage"}
	target, machine := "shell:node", "enrolled-machine-pin"
	primary, err := nativeOperationSequence(meta, claims, true, target, machine)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := operationwire.Parse(primary.operation)
	if !ok || first.Sequence != 9007199254740993 || first.Stream == "must-not-contribute" {
		t.Fatalf("invalid trusted binding %#v", first)
	}
	for _, k := range []string{"sub", "client_id", "connection_id"} {
		sibling := cloneMap(claims)
		sibling[k] = "unrelated"
		other, err := nativeOperationSequence(meta, sibling, true, target, machine)
		got, ok := operationwire.Parse(other.operation)
		if err != nil || !ok || got.Stream == first.Stream {
			t.Fatalf("scope %s shared an authenticated stream", k)
		}
	}
	other, err := nativeOperationSequence(meta, claims, true, target, "other-enrolled-machine")
	got, ok := operationwire.Parse(other.operation)
	if err != nil || !ok || got.Stream == first.Stream {
		t.Fatal("different physical pins share operation lineage")
	}
	if _, err := nativeOperationSequence(meta, claims, false, target, machine); err == nil {
		t.Fatal("disabled route accepted sequenced metadata")
	}
	if _, err := nativeOperationSequence(meta, claims, true, target, ""); err == nil {
		t.Fatal("unverified executor accepted")
	}
	for _, bad := range []any{9., "01", " 1", "0", ""} {
		in := cloneMap(meta)
		in[nativeOperationSequenceField] = bad
		if _, err := nativeOperationSequence(in, claims, true, target, machine); err == nil {
			t.Errorf("accepted sequence %#v", bad)
		}
	}
}

func TestNativeSequencedArgumentsCannotExecuteOnLegacyBridge(t *testing.T) {
	meta := map[string]any{nativeOperationSequenceField: "7"}
	inner := map[string]any{"cmd": "printf harmless"}
	outer := map[string]any{nativeSequencedArgumentsField: inner}
	// Old Hubs validate the outer arguments, where cmd and argv are absent.
	if validateShellExecArguments(outer) == nil {
		t.Fatal("old argument shape could execute the sequenced request")
	}
	got, err := nativeSequencedArguments(meta, outer, true)
	if err != nil || got["cmd"] != "printf harmless" {
		t.Fatalf("enabled native admission did not unwrap arguments: %v", err)
	}
	if _, err := nativeSequencedArguments(meta, inner, true); err == nil {
		t.Fatal("sequenced metadata accepted executable legacy arguments")
	}
	if _, err := nativeSequencedArguments(nil, outer, true); err == nil {
		t.Fatal("wrapper accepted without sequence")
	}
	if _, err := nativeSequencedArguments(meta, outer, false); err == nil {
		t.Fatal("nonnative route accepted sequence")
	}
}

func TestNativeOperationSequenceExecutorPinConfig(t *testing.T) {
	full := "h" + strings.Repeat("a", 64)
	if got := parseSequenceExecutorPins(`{"shell:node":"` + full + `"}`); got["shell:node"] != full {
		t.Fatal("canonical enrolled pin rejected")
	}
	for _, raw := range []string{
		"", "{", `{"shell:node":"hshort"}`, `{"shell:":"` + full + `"}`,
		`{"file:node":"` + full + `"}`, `{"shell:server01":"` + full + `"}`,
		`{"shell:node":"` + strings.ToUpper(full) + `"}`,
		`{"shell:node":"` + full + `","shell:other":2}`,
		`{"shell:node":"hshort","shell:node":"` + full + `"}`,
	} {
		if got := parseSequenceExecutorPins(raw); len(got) != 0 {
			t.Error("malformed configuration opened an executor route")
		}
	}
}
