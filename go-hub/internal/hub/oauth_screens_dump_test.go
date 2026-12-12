package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// TestOAuthRightsScreensDump writes the real rights screens to HTML files
// when GPTADMIN_SCREEN_DUMP_DIR is set, for a visual check in a browser:
//
//	GPTADMIN_SCREEN_DUMP_DIR=/tmp/screens go test -run TestOAuthRightsScreensDump
func TestOAuthRightsScreensDump(t *testing.T) {
	dir := os.Getenv("GPTADMIN_SCREEN_DUMP_DIR")
	if dir == "" {
		t.Skip("set GPTADMIN_SCREEN_DUMP_DIR to write the screens")
	}
	const origin = "https://hub.example"
	const redirect = "https://app.example/callback"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin})
	for target, agent := range treeMachines() {
		copied := agent
		if strings.HasPrefix(target, "shell:") {
			copied.Meta["os"] = map[string]string{"shell:node-44": "Ubuntu", "shell:node-100": "Ubuntu", "shell:mac": "macOS"}[target]
		}
		s.agents[target] = &copied
	}
	b := newOAuthBrowser(t, s.Handler(), origin)
	registration := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"role":"owner"}`))
	registration.Header.Set("Content-Type", "application/json")
	var registered map[string]any
	if answer := b.send(registration); answer.Code != http.StatusCreated || json.Unmarshal(answer.Body.Bytes(), &registered) != nil {
		t.Fatal("dynamic registration failed")
	}
	clientID := firstString(registered, "client_id")
	verifier := strings.Repeat("a", 43)
	authorize := "/oauth/authorize?" + url.Values{"client_id": {clientID}, "redirect_uri": {redirect}, "resource": {origin},
		"scope": {"gptadmin.read gptadmin.exec"}, "state": {"x"}, "code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"}}.Encode()
	if step := b.submit(b.get(authorize).Body.String(), map[string]string{"password": "pw"}); step.Code != http.StatusSeeOther {
		t.Fatalf("password screen: HTTP %d", step.Code)
	}
	write := func(name, page string) {
		if err := os.WriteFile(dir+"/"+name, []byte(page), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	connected := func(edits map[string]string) {
		answer := b.submit(b.get(authorize).Body.String(), edits)
		if answer.Code != http.StatusFound {
			t.Fatalf("the screen was not accepted: HTTP %d %s", answer.Code, firstLines(answer.Body.String(), 300))
		}
		location, _ := url.Parse(answer.Header().Get("Location"))
		if location.Query().Get("code") == "" {
			t.Fatalf("redirect without a code: %q", answer.Header().Get("Location"))
		}
		request := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID},
			"redirect_uri": {redirect}, "resource": {origin}, "code": {location.Query().Get("code")}, "code_verifier": {verifier}}.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if token := b.send(request); token.Code != http.StatusOK {
			t.Fatalf("token exchange: HTTP %d %s", token.Code, firstLines(token.Body.String(), 300))
		}
	}
	write("new-connection.html", b.get(authorize).Body.String())
	connected(nil)
	mac := oauthMachineIdentity("shell:mac", treeMachines())
	connected(map[string]string{"check:reconnect_choice": "custom", "rights_name": "Дерево", "check:rights_manage": "on", "check:own_" + mac: "on",
		"check:m_" + mac + "_commands": "off", "check:m_" + mac + "_files": oauthFilesRead, "check:m_" + mac + "_where": "folders", "m_" + mac + "_folders": "/Users/user/Documents"})
	write("reconnect.html", b.get(authorize).Body.String())
}
