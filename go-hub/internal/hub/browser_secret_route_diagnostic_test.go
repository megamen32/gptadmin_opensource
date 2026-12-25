package hub

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Synthetic-only diagnostic: generic placeholder resolution has no member→writer
// authorization grant; shell_exec has a separate narrowly scoped protocol.
func TestDiagnosticBrowserSecretRemoteWriterBoundary(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	req := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if !member.mcpAuth(httptest.NewRecorder(), req) {
		t.Fatal("synthetic member auth rejected")
	}
	owner := secretOwnerFingerprint(req)
	ref, ingress, err := writer.secretStore.CreateRequest(owner, "synthetic fixture", "TEST_SECRET", time.Minute)
	if err != nil {
		t.Fatal("synthetic fixture creation failed")
	}
	if _, err := writer.secretStore.ConsumeRequest(ingress, "opaque-fixture-value"); err != nil {
		t.Fatal("synthetic fixture readiness failed")
	}
	args := map[string]any{"password": map[string]any{"$secret": ref.Ref}}
	if _, _, err := writer.substituteSecretArgsForRequest(req, args); err != nil {
		t.Fatal("same principal writer resolution unexpectedly rejected")
	}
	if _, _, err := member.substituteSecretArgsForRequest(req, args); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal("reader generic placeholder did not reject as expected")
	}
	if _, _, err := member.resolveSecretEnvForRequest(req, "shell:member-a", map[string]any{"secret_env": map[string]any{"TEST_SECRET": ref.Ref}}); err != nil {
		t.Fatal("existing narrow writer resolution not available")
	}
	if _, _, err := member.resolveSecretEnvForRequest(req, "shell:other", map[string]any{"secret_env": map[string]any{"TEST_SECRET": ref.Ref}}); err == nil {
		t.Fatal("wrong node unexpectedly accepted")
	}
	t.Log("same-owner writer generic available; reader generic rejects; authorized shell-only relay works; wrong-node relay denied")
}
