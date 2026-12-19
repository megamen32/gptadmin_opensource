package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// Execute only when checking the outstanding opt-in contract. This is a
// serializer diagnostic with inert claims, not a second production admission
// test and not a proposal to forward bearer credentials.
func TestNativeQueueProjectionPreservesOriginalAdmissionLineage(t *testing.T) {
	if os.Getenv("GPTADMIN_TEST_NATIVE_QUEUE_PROJECTION_RED") != "1" {
		t.Skip("explicitly opt in to the currently red queue authority prerequisite")
	}
	project := func(grant string) []byte {
		t.Helper()
		r := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil),
			map[string]any{"sub": "fixture-owner", "client_id": "fixture-client", "connection_id": grant})
		caller := taskCallerFromRequest(r)
		if caller == nil || caller.ConnectionID != grant {
			t.Fatal("fixture did not model independently authenticated connection lineages")
		}
		job := &shellJob{ID: "same-fixture-receipt", Server: "fixture-node", ToolName: "shell_exec",
			Arguments: map[string]any{"cmd": "printf harmless"}, Caller: caller}
		encoded, err := json.Marshal(shellQueuePayload(job, nil))
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	// Isolate the provenance projection: keep the placeholder receipt and
	// inert command fixed. In production the sequenced opaque operation ID
	// can change across lineages; it does not let the executor verify one.
	first, second := project("grant-a"), project("grant-b")
	if bytes.Equal(first, second) {
		t.Fatal("native queue provenance projection collapsed two independent authorization lineages; no original authenticated command evidence is available on this seam")
	}
	t.Fatal("provenance projection changed; independently verify origin, exact target and canonical command before judging acceptance")
}
