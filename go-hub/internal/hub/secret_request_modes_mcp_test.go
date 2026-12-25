package hub

import (
	"strings"
	"testing"
)

// Black-box checks at /mcp for finding 5: cheap models send every optional
// field, so false means absent and promote:true ignores the other arguments.

func TestMCPSecretRequestFalseFlagsMeanAbsent(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router", "current-value")

	code, body := generateCall(t, s, `{"name":"router","promote":false,"generate":false,"remember":true,"single_use":false}`)
	if code != 200 || !strings.Contains(body, `"found":true`) || !strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("false flags must act as absent and find the saved secret: %d %s", code, body)
	}
	if strings.Contains(body, "promote must be") || strings.Contains(body, `"promoted"`) {
		t.Fatalf("promote:false must not promote or refuse: %s", body)
	}
}

func TestMCPSecretRequestPromoteTrueIgnoresOtherArguments(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router-admin", "old-1")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	newRef := refByName(t, s, "router-admin.new")
	code, body := generateCall(t, s, `{"name":"router-admin","promote":true,"label":"Other","scope":"other.example","account":"x","env_name":"OTHER","remember":false,"single_use":false}`)
	if callFailed(code, body) || !strings.Contains(body, `"promoted":true`) {
		t.Fatalf("promote:true must ignore other known arguments: %d %s", code, body)
	}
	if refByName(t, s, "router-admin") != newRef {
		t.Fatal("promote:true with extra arguments did not make NAME.new current")
	}
}

func TestMCPSecretRequestPromoteWithGenerateIsAnError(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router-admin", "old-1")
	code, body := generateCall(t, s, `{"name":"router-admin","promote":true,"generate":true}`)
	if !callFailed(code, body) || !strings.Contains(body, "generate") {
		t.Fatalf("promote with generate must be a clear error: %d %s", code, body)
	}
	if hasSecretName(t, s, "router-admin.new") {
		t.Fatal("refused call still generated a secret")
	}
}

func TestMCPSecretGenerateIgnoresRememberFalse(t *testing.T) {
	s := newSecretTestServer(t)
	code, body := generateCall(t, s, `{"name":"router-admin","generate":true,"remember":false}`)
	if callFailed(code, body) || !strings.Contains(body, `"created":true`) {
		t.Fatalf("remember:false with generate must be ignored: %d %s", code, body)
	}
	if !hasSecretName(t, s, "router-admin") {
		t.Fatal("generated secret was not saved")
	}
}
