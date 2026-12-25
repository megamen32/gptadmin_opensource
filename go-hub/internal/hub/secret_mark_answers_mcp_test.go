package hub

import (
	"strings"
	"testing"
)

// Black-box checks at /mcp for finding 6: every ready answer of secret_request
// and every entry of secret_status tells the caller its mark, as written in
// text, so the agent can write the mark back.

func TestMCPSecretRequestFoundCarriesMark(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router", "current-value")
	code, body := generateCall(t, s, `{"name":"router"}`)
	text := unescapeMarks(body)
	if callFailed(code, body) || !strings.Contains(text, `"mark":"<secret:router>"`) {
		t.Fatalf("found answer lacks the mark: %d %s", code, text)
	}
	if !strings.Contains(text, "Write <secret:router> as is in a shell command or a password field.") {
		t.Fatalf("found next_step must speak of the mark first: %s", text)
	}
}

func TestMCPSecretRequestGeneratedWithoutCurrentCarriesMark(t *testing.T) {
	s := newSecretTestServer(t)
	code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`)
	text := unescapeMarks(body)
	if callFailed(code, body) || !strings.Contains(text, `"mark":"<secret:router-admin>"`) {
		t.Fatalf("generated answer lacks the mark: %d %s", code, text)
	}
}

func TestMCPSecretRequestGeneratedWithCurrentCarriesBothMarks(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router", "old-current-value")
	code, body := generateCall(t, s, `{"name":"router","generate":true}`)
	text := unescapeMarks(body)
	if callFailed(code, body) || strings.Count(text, `"mark":"<secret:router`) < 2 {
		t.Fatalf("generated answer lacks the marks of new and current: %d %s", code, text)
	}
	want := `On the site enter <secret:router> as the current password and <secret:router.new> as the new one. Sign in with <secret:router.new>. Then call secret_request({\"name\":\"router\",\"promote\":true}).`
	if !strings.Contains(text, want) {
		t.Fatalf("next_step does not name the marks: %s", text)
	}
}

func TestMCPSecretRequestPromotedCarriesMarks(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router", "old-current-value")
	if code, body := generateCall(t, s, `{"name":"router","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	code, body := promoteCall(t, s, "router")
	text := unescapeMarks(body)
	if callFailed(code, body) || !strings.Contains(text, `"mark":"<secret:router>"`) || !strings.Contains(text, `"mark":"<secret:router.old>"`) {
		t.Fatalf("promoted answer lacks the marks of current and previous: %d %s", code, text)
	}
}

func TestMCPSecretRequestChoiceCandidatesCarryMarks(t *testing.T) {
	s := newSecretTestServer(t)
	siteSecretForTest(t, s, "router-admin", "first-value")
	siteSecretForTest(t, s, "router-backup", "second-value")
	body := scopeRequestForTest(t, s)
	text := unescapeMarks(body)
	if !strings.Contains(text, `"status":"choose"`) {
		t.Fatalf("two unrelated secrets must be a choice: %s", text)
	}
	for _, want := range []string{`"mark":"<secret:router-admin>"`, `"mark":"<secret:router-backup>"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("candidate lacks %s: %s", want, text)
		}
	}
}

func TestMCPSecretStatusListCarriesMarks(t *testing.T) {
	s := newSecretTestServer(t)
	rememberedNamedForTest(t, s, "router", "value")
	text := unescapeMarks(statusCallForTest(t, s, `{"name":"router"}`))
	if !strings.Contains(text, `"mark":"<secret:router>"`) {
		t.Fatalf("secret_status entry lacks the mark: %s", text)
	}
}
