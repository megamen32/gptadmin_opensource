package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The connection uses what the tree granted through the facade tools a
// client really calls. Live on 2026-12-12 a tree profile listed the tools of
// every machine but not the Hub's "exec" facade, and no unit test saw it.
// This test goes the way a client does — consent, token exchange, facade —
// and talks to the Hub through HTTP only.
func TestOAuthRightsTreeConnectionUsesTheFacade(t *testing.T) {
	const origin = "https://hub.example"
	const redirect = "https://app.example/callback"
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "pw", OAuthClientSecret: "secret", PublicOrigin: origin, MCPResource: origin, DefaultTimeout: time.Second})
	for target, agent := range treeMachines() {
		copied := agent
		s.agents[target] = &copied
	}
	b := newOAuthBrowser(t, s.Handler(), origin)
	registration := httptest.NewRequest(http.MethodPost, origin+"/register", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"role":"owner"}`))
	registration.Header.Set("Content-Type", "application/json")
	var registered map[string]any
	if answer := b.send(registration); answer.Code != http.StatusCreated || json.Unmarshal(answer.Body.Bytes(), &registered) != nil {
		t.Fatal("dynamic registration failed")
	}
	authorize := "/oauth/authorize?" + url.Values{
		"client_id": {firstString(registered, "client_id")}, "redirect_uri": {redirect}, "resource": {origin}, "scope": {"gptadmin.read gptadmin.exec"},
		"state": {"facade"}, "code_challenge": {pkceChallenge("facade")}, "code_challenge_method": {"S256"},
	}.Encode()
	if step := b.submit(b.get(authorize).Body.String(), map[string]string{"password": "pw"}); step.Code != http.StatusSeeOther {
		t.Fatalf("password screen: HTTP %d", step.Code)
	}
	// connect consents with the tree edits and returns the access token.
	var connection string
	connect := func(edits map[string]string) string {
		t.Helper()
		answer := b.submit(b.get(authorize).Body.String(), edits)
		if answer.Code != http.StatusFound {
			t.Fatalf("the rights tree was not accepted: HTTP %d %s", answer.Code, firstLines(answer.Body.String(), 300))
		}
		exchange := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(url.Values{"grant_type": {"authorization_code"}, "client_id": {firstString(registered, "client_id")},
			"redirect_uri": {redirect}, "resource": {origin}, "code": {b.code(answer)}, "code_verifier": {"facade"}}.Encode()))
		exchange.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		answer = b.send(exchange)
		if answer.Code != http.StatusOK {
			t.Fatalf("token exchange: HTTP %d %s", answer.Code, firstLines(answer.Body.String(), 300))
		}
		token := firstString(decodeJSONObject(t, answer.Body.String()), "access_token")
		if connection == "" {
			connection = firstString(decodeJWTClaimsUnverified(token), "oauth_binding_id")
			authorize += "&connection_id=" + connection
		}
		return token
	}
	// facade runs code through the "exec" tool the way a client does and
	// reports whether the Hub refused it: the facade itself (a reading-only
	// connection has no "exec") or the nested call (a machine or tool outside
	// the tree). The facade asks for the instruction context once. A command
	// is started as a task: the machine is a test double and never answers.
	facade := func(token, code string) (outcome map[string]any, refused bool) {
		t.Helper()
		arguments := map[string]any{"code": code}
		payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": arguments}})
		if err != nil {
			t.Fatal(err)
		}
		send := func() map[string]any {
			request := httptest.NewRequest(http.MethodPost, origin+"/mcp", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+token)
			recorder := httptest.NewRecorder()
			s.Handler().ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("facade: HTTP %d %s", recorder.Code, firstLines(recorder.Body.String(), 300))
			}
			return decodeJSONObject(t, recorder.Body.String())
		}
		answer := send()
		if failure := mapValue(answer["error"]); firstString(failure, "message") == "access profile denies this facade" {
			return map[string]any{"facade": failure}, true
		}
		outcome = mapValue(mapValue(answer["result"])["structuredContent"])
		if firstString(mapValue(outcome["error"]), "code") == "instructions_required" {
			payload, err = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec",
				"arguments": map[string]any{"code": code, "context": outcome["context"]}}})
			if err != nil {
				t.Fatal(err)
			}
			outcome = mapValue(mapValue(send()["result"])["structuredContent"])
		}
		return outcome, firstString(mapValue(outcome["error"]), "code") == "forbidden"
	}
	command := "return await mcp.call('shell:node-44','shell_exec',{cmd:'printf facade'},{task:true});"

	// Without a restriction the connection runs commands.
	if _, refused := facade(connect(nil), command); refused {
		t.Fatal("an unrestricted connection was refused the command")
	}
	// The rule of the tree: commands on every machine.
	commands := connect(map[string]string{"check:reconnect_choice": "custom", "rights_name": "Команды"})
	outcome, refused := facade(commands, command)
	// The command left the Hub for the machine: the task is working there.
	if refused || firstString(outcome, "status") != "completed" || outcome["error"] != nil || firstString(mapValue(outcome["result"]), "status") != "working" {
		t.Fatalf("the tree granted commands, the facade did not start them: %v", outcome)
	}
	if _, refused := facade(commands, "return await mcp.call('shell:elsewhere','shell_exec',{cmd:'printf no'},{task:true});"); !refused {
		t.Fatal("a machine outside the tree ran a command")
	}
	// Reading only: the exec facade is not granted at all — the read goes
	// through the relay path the client uses, and it is allowed there.
	reading := connect(map[string]string{"check:reconnect_choice": "custom", "rights_name": "Чтение", "check:rights_commands": "off", "check:rights_files": oauthFilesRead})
	if outcome, refused := facade(reading, command); !refused {
		t.Fatalf("a reading-only tree granted the exec facade: %v", outcome)
	}
	profile, bound := s.boundOAuthProfile(connection)
	if !bound {
		t.Fatal("the reading-only connection lost its profile")
	}
	request := oauthRightsRequest(s.resolveAccessProfileTargets(profile), "gptadmin.read gptadmin.exec")
	if err := authorizeToolAction(request, "shell:node-44", "file_editor", map[string]any{"action": "view"}); err != nil {
		t.Fatalf("a reading-only tree refused its read: %v", err)
	}
	if err := authorizeToolAction(request, "shell:node-44", "system_inspect", map[string]any{"action": "read_file", "path": "/etc/hostname"}); err != nil {
		t.Fatalf("a reading-only tree refused a read through the ro facade: %v", err)
	}
	if err := authorizeToolAction(request, "shell:node-44", "shell_exec", nil); err == nil {
		t.Fatal("a reading-only tree allowed a command")
	}
	// Managing other connections needs the facade too.
	managing := connect(map[string]string{"check:reconnect_choice": "custom", "rights_name": "Управление", "check:rights_manage": "on"})
	if outcome, refused := facade(managing, "return await mcp.call('hub','access_clients',{action:'list'});"); refused || firstString(outcome, "status") != "completed" {
		t.Fatalf("the tree granted management, the facade did not deliver it: %v", outcome)
	}
}

// boundOAuthProfile is the profile a connection is bound to.
func (s *Server) boundOAuthProfile(clientID string) (AccessProfile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	client := s.oauthClients[clientID]
	profile, bound := s.accessProfiles[client.ProfileID]
	return profile, bound && client.ProfileID != ""
}

func decodeJSONObject(t *testing.T, body string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(body), &object); err != nil {
		t.Fatalf("not a JSON object: %v %s", err, firstLines(body, 200))
	}
	return object
}
