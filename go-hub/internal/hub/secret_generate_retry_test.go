package hub

import (
	"strings"
	"testing"
)

// A lost answer must not leave a second password behind: the same call with
// the same idempotency_key returns the secret that the first call saved.
func TestMCPSecretGenerateRetryWithKeyReturnsFirstSecret(t *testing.T) {
	for _, tc := range []struct{ name, call string }{
		{"name", `{"name":"router-admin","generate":true,"idempotency_key":"op-1"}`},
		{"scope only", `{"scope":"router.example.com","account":"alice","generate":true,"idempotency_key":"op-1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSecretTestServer(t)
			if code, body := generateCall(t, s, tc.call); callFailed(code, body) {
				t.Fatalf("first call: %d %s", code, body)
			}
			saved := s.secretStore.Find(generateOwner(), SecretQuery{})
			if len(saved) != 1 {
				t.Fatalf("first call saved %d secrets", len(saved))
			}
			code, body := generateCall(t, s, tc.call)
			if callFailed(code, body) || !strings.Contains(body, saved[0].Ref) || !strings.Contains(body, `created`) {
				t.Fatalf("retry: %d %s", code, body)
			}
			if after := s.secretStore.Find(generateOwner(), SecretQuery{}); len(after) != 1 {
				t.Fatalf("retry left %d secrets, want 1", len(after))
			}
		})
	}
}

func TestMCPSecretGenerateKeyIsBoundToItsCall(t *testing.T) {
	s := newSecretTestServer(t)
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true,"idempotency_key":"op-1"}`); callFailed(code, body) {
		t.Fatalf("first call: %d %s", code, body)
	}
	if code, body := generateCall(t, s, `{"name":"nas","generate":true,"idempotency_key":"op-1"}`); !callFailed(code, body) || !strings.Contains(body, "idempotency_key") {
		t.Fatalf("a key reused for another secret must be refused: %d %s", code, body)
	}
	if hasSecretName(t, s, "nas") {
		t.Fatal("refused call saved a secret")
	}
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true,"idempotency_key":"op-2"}`); callFailed(code, body) || !hasSecretName(t, s, "router-admin.new") {
		t.Fatalf("a new key must start a replacement: %d %s", code, body)
	}
	for _, bad := range []string{`5`, `""`, `"` + strings.Repeat("k", idempotencyKeyMax+1) + `"`} {
		if code, body := generateCall(t, s, `{"name":"tv","generate":true,"idempotency_key":`+bad+`}`); !callFailed(code, body) {
			t.Fatalf("invalid key %.12s accepted: %s", bad, body)
		}
	}
}

// The retry also works after promote, when the secret has its final name.
func TestMCPSecretGenerateRetryAfterPromote(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router-admin", "old-current-value")
	const call = `{"name":"router-admin","generate":true,"idempotency_key":"op-1"}`
	if code, body := generateCall(t, s, call); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	ref := refByName(t, s, "router-admin.new")
	if code, body := promoteCall(t, s, "router-admin"); callFailed(code, body) {
		t.Fatalf("promote: %d %s", code, body)
	}
	code, body := generateCall(t, s, call)
	if callFailed(code, body) || !strings.Contains(body, ref) || hasSecretName(t, s, "router-admin.new") {
		t.Fatalf("retry after promote: %d %s", code, body)
	}
}
