package hub

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Black-box checks at the /mcp boundary for generated passwords (spec B1-B4).

func generateOwner() string { return secretOwnerFingerprintValue("bearer:ctl") }

func generateCall(t *testing.T, s *Server, arguments string) (int, string) {
	t.Helper()
	resp := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"secret_request","arguments":`+arguments+`}}`)
	return resp.Code, resp.Body.String()
}

// callFailed reports a refused call: a non-200 status, or the tool's own
// "failed" status, which /mcp returns inside an HTTP 200 result.
func callFailed(code int, body string) bool {
	return code != http.StatusOK || strings.Contains(body, `"status":"failed"`)
}

func promoteCall(t *testing.T, s *Server, name string) (int, string) {
	t.Helper()
	return generateCall(t, s, `{"name":"`+name+`","promote":true}`)
}

func rememberedNamedForTest(t *testing.T, s *Server, name, value string) string {
	t.Helper()
	_, token, err := s.secretStore.createNamedRequest(generateOwner(), "Router", "ROUTER_SECRET", time.Minute, false, SecretRequestMeta{Name: name, Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.secretStore.ConsumeRequest(token, value)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Ref
}

// refByName returns the owner's single remembered secret with exactly this name.
func refByName(t *testing.T, s *Server, name string) string {
	t.Helper()
	found := s.secretStore.Find(generateOwner(), SecretQuery{Name: name})
	var refs []string
	for _, meta := range found {
		if strings.EqualFold(meta.Name, name) {
			refs = append(refs, meta.Ref)
		}
	}
	if len(refs) != 1 {
		t.Fatalf("secret %q: %d matches, want 1", name, len(refs))
	}
	return refs[0]
}

func valueOf(t *testing.T, s *Server, ref string) string {
	t.Helper()
	value, err := s.secretStore.Resolve(ref, generateOwner())
	if err != nil {
		t.Fatalf("resolve %s: %v", ref, err)
	}
	return value
}

func hasSecretName(t *testing.T, s *Server, name string) bool {
	t.Helper()
	for _, meta := range s.secretStore.Find(generateOwner(), SecretQuery{Name: name}) {
		if meta.Name == name {
			return true
		}
	}
	return false
}

// B1: generate creates a ready, remembered secret at once; the answer has no input link and no value.
func TestMCPSecretGenerateCreatesReadySecretWithoutInputURL(t *testing.T) {
	s := newSecretTestServer(t)
	code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`)
	if callFailed(code, body) {
		t.Fatalf("status %d: %s", code, body)
	}
	if strings.Contains(body, "input_url") || !strings.Contains(body, "ready") {
		t.Fatalf("generate must answer ready without input_url: %s", body)
	}
	ref := refByName(t, s, "router-admin")
	value := valueOf(t, s, ref)
	if len(value) != generatedSecretDefaultLength || strings.ContainsAny(value, " \"'\\$`<>&") {
		t.Fatalf("generated value has wrong shape (length %d)", len(value))
	}
	if strings.Contains(body, value) {
		t.Fatal("generated value leaked into the answer")
	}
}

func TestMCPSecretGenerateRejectsSingleUseAndCreatesNothing(t *testing.T) {
	s := newSecretTestServer(t)
	code, body := generateCall(t, s, `{"name":"router-admin","generate":true,"single_use":true}`)
	if !callFailed(code, body) || !strings.Contains(body, "single_use") {
		t.Fatalf("generate with single_use must fail: %d %s", code, body)
	}
	if hasSecretName(t, s, "router-admin") {
		t.Fatal("refused generate still saved a secret")
	}
}

// B2: an existing name stays current; the new value is NAME.new; a retry returns the same NAME.new.
func TestMCPSecretGenerateKeepsCurrentAndSavesNew(t *testing.T) {
	s := newSecretTestServer(t)
	current := rememberedNamedForTest(t, s, "router-admin", "old-current-value")
	code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`)
	if callFailed(code, body) || !strings.Contains(body, "next_step") || !strings.Contains(body, "promote") {
		t.Fatalf("generate status %d: %s", code, body)
	}
	newRef := refByName(t, s, "router-admin.new")
	if newRef == current {
		t.Fatal("replacement reused the current reference")
	}
	if got := valueOf(t, s, current); got != "old-current-value" {
		t.Fatalf("current secret changed: %q", got)
	}
	if strings.Contains(body, valueOf(t, s, newRef)) {
		t.Fatal("new value leaked into the answer")
	}
	code, retry := generateCall(t, s, `{"name":"router-admin","generate":true}`)
	if callFailed(code, retry) || !strings.Contains(retry, "created") || refByName(t, s, "router-admin.new") != newRef {
		t.Fatalf("retry must return the same NAME.new: %d %s", code, retry)
	}
	if !strings.Contains(retry, `"created":false`) && !strings.Contains(retry, `\"created\":false`) {
		t.Fatalf("retry must report created:false: %s", retry)
	}
}

// B2 with a failing state save: nothing is lost, and the retry then succeeds.
func TestMCPSecretGenerateFailedSaveKeepsCurrent(t *testing.T) {
	s := newSecretTestServer(t)
	current := rememberedNamedForTest(t, s, "router-admin", "old-current-value")
	s.secretStore.commitAuthority = func(any) error { return errors.New("commit refused") }
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); !callFailed(code, body) {
		t.Fatalf("failed save reported success: %s", body)
	}
	s.secretStore.commitAuthority = nil
	if got := valueOf(t, s, current); got != "old-current-value" {
		t.Fatalf("current secret lost after failed save: %q", got)
	}
	if hasSecretName(t, s, "router-admin.new") {
		t.Fatal("failed save left a NAME.new behind in memory")
	}
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("retry after failed save: %d %s", code, body)
	}
	if got := valueOf(t, s, current); got != "old-current-value" {
		t.Fatalf("current secret changed on retry: %q", got)
	}
}

// B3: promote makes NAME.new current, keeps the previous one as NAME.old, and removes only an older NAME.old.
func TestMCPSecretPromoteKeepsOldAsNameOld(t *testing.T) {
	s := newSecretTestServer(t)
	first := rememberedNamedForTest(t, s, "router-admin", "old-1")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	newRef := refByName(t, s, "router-admin.new")
	newValue := valueOf(t, s, newRef)
	code, body := promoteCall(t, s, "router-admin")
	if callFailed(code, body) || strings.Contains(body, newValue) || strings.Contains(body, "old-1") {
		t.Fatalf("promote: %d %s", code, body)
	}
	if refByName(t, s, "router-admin") != newRef || refByName(t, s, "router-admin.old") != first {
		t.Fatal("promote did not move the refs as specified")
	}
	if hasSecretName(t, s, "router-admin.new") {
		t.Fatal("NAME.new still present after promote")
	}
	if valueOf(t, s, first) != "old-1" || valueOf(t, s, newRef) != newValue {
		t.Fatal("promote changed a value")
	}
	if code, body := promoteCall(t, s, "router-admin"); !callFailed(code, body) || !strings.Contains(body, "router-admin.new") {
		t.Fatalf("promote without NAME.new must fail clearly: %d %s", code, body)
	}

	// Second rotation: the earlier NAME.old is the only secret that disappears.
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("second generate: %d %s", code, body)
	}
	secondRef := refByName(t, s, "router-admin.new")
	if code, body := promoteCall(t, s, "router-admin"); callFailed(code, body) {
		t.Fatalf("second promote: %d %s", code, body)
	}
	if refByName(t, s, "router-admin.old") != newRef {
		t.Fatal("NAME.old must be the previous current")
	}
	if _, err := s.secretStore.Resolve(first, generateOwner()); err == nil {
		t.Fatal("the earlier NAME.old should be removed")
	}
	if valueOf(t, s, newRef) != newValue || refByName(t, s, "router-admin") != secondRef {
		t.Fatal("second promote lost data")
	}
}

// B3 with a failing state save: the promote is not applied and both values remain.
func TestMCPSecretPromoteFailedSaveKeepsCurrent(t *testing.T) {
	s := newSecretTestServer(t)
	current := rememberedNamedForTest(t, s, "router-admin", "old-1")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	replacement := refByName(t, s, "router-admin.new")
	s.secretStore.commitAuthority = func(any) error { return errors.New("commit refused") }
	if code, body := promoteCall(t, s, "router-admin"); !callFailed(code, body) {
		t.Fatalf("failed promote reported success: %s", body)
	}
	s.secretStore.commitAuthority = nil
	if refByName(t, s, "router-admin") != current || refByName(t, s, "router-admin.new") != replacement {
		t.Fatal("failed promote changed the names in memory")
	}
	if valueOf(t, s, current) != "old-1" {
		t.Fatal("current value lost after failed promote")
	}
	reopened := reopenSecretStoreForTest(t, s)
	if got, err := reopened.Resolve(current, generateOwner()); err != nil || got != "old-1" {
		t.Fatalf("after reopen, current value = %q, %v", got, err)
	}
	if _, err := reopened.Resolve(replacement, generateOwner()); err != nil {
		t.Fatalf("after reopen, replacement lost: %v", err)
	}
}

// B2 and B3 survive a reopen of the store from disk.
func TestMCPSecretGenerateAndPromoteSurviveReopen(t *testing.T) {
	s := newSecretTestServer(t)
	current := rememberedNamedForTest(t, s, "router-admin", "old-1")
	if code, body := generateCall(t, s, `{"name":"router-admin","generate":true}`); callFailed(code, body) {
		t.Fatalf("generate: %d %s", code, body)
	}
	replacement := refByName(t, s, "router-admin.new")
	newValue := valueOf(t, s, replacement)
	reopened := reopenSecretStoreForTest(t, s)
	if got, err := reopened.Resolve(current, generateOwner()); err != nil || got != "old-1" {
		t.Fatalf("current after reopen = %q, %v", got, err)
	}
	if got, err := reopened.Resolve(replacement, generateOwner()); err != nil || got != newValue {
		t.Fatalf("replacement after reopen = %v", err)
	}
	if code, body := promoteCall(t, s, "router-admin"); callFailed(code, body) {
		t.Fatalf("promote: %d %s", code, body)
	}
	reopenedAgain := reopenSecretStoreForTest(t, s)
	if got, err := reopenedAgain.Resolve(replacement, generateOwner()); err != nil || got != newValue {
		t.Fatalf("promoted value after reopen = %v", err)
	}
	if got, err := reopenedAgain.Resolve(current, generateOwner()); err != nil || got != "old-1" {
		t.Fatalf("NAME.old after reopen = %q, %v", got, err)
	}
}

func reopenSecretStoreForTest(t *testing.T, s *Server) *SecretStore {
	t.Helper()
	store := s.secretStore
	reopened, err := NewSecretStoreWithStateFile(store.configDir, store.storeDir, store.keyFile, store.stateFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	return reopened
}

// B4: the tool advertises generate and promote with short descriptions.
func TestSecretRequestSchemaAdvertisesGenerateAndPromote(t *testing.T) {
	var request map[string]any
	for _, tool := range secretHubTools() {
		if tool["name"] == "secret_request" {
			request = tool
		}
	}
	if request == nil {
		t.Fatal("secret_request is missing")
	}
	props := mapValue(mapValue(request["inputSchema"])["properties"])
	for _, key := range []string{"generate", "promote"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("schema lacks %q", key)
		}
	}
	description := firstString(request, "description")
	if len(description) > 240 || !strings.Contains(description, "generate") {
		t.Fatalf("description %d bytes or missing generate: %s", len(description), description)
	}
}
