package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSharedPersonalInstructionsHTTP(t *testing.T) {
	seed, cfg := bootstrapTestServer(t)
	seed.Close()
	cfg.AdminPassword = "fixture-password"
	cfg.OAuthPermissiveRedirects = true
	cfg.OAuthPermissiveResources = true
	var srv *httptest.Server
	var hub *Server
	start := func(disable string) {
		t.Setenv("GPTADMIN_DISABLE_LHC", disable)
		cfg.DisableLHC = FromEnv().DisableLHC
		hub = New(cfg)
		srv = httptest.NewServer(hub.Handler())
		srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	stop := func() {
		srv.Close()
		if err := hub.Close(); err != nil {
			t.Fatal(err)
		}
	}
	start("0")
	defer stop()
	call := func(method, path, token, body, match string, want int) (string, http.Header) {
		t.Helper()
		r, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if match != "" {
			r.Header.Set("If-Match", match)
		}
		r.Header.Set("Content-Type", "application/json")
		if path == "/authorize" || path == "/token" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s: %d want %d (%v)", method, strings.Split(path, "/")[1], res.StatusCode, want, err)
		}
		return string(data), res.Header
	}
	decode := func(raw string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	const set = "/admin/api/instruction-sets/personal"
	_, headers := call("PUT", set, "ctl", `{"content":"shared-one"}`, "*", 200)
	for name, rules := range map[string]string{
		"chat": `"instruction_set_id":"personal","access_mode":"full","allowed_tools":["discover","schema"]`,
		"code": `"instruction_set_id":"personal","access_mode":"readonly","allowed_tools":["discover"]`,
	} {
		call("PUT", "/admin/api/access-profiles/"+name, "ctl", `{"id":"`+name+`","allowed_targets":["hub"],`+rules+`}`, "*", 200)
	}
	bind := func(id, profile string) {
		call("PUT", "/admin/api/client-bindings/"+url.PathEscape(id), "ctl", `{"profile_id":"`+profile+`","profile_version":1,"binding_revision":0,"confirm":true}`, "", 200)
	}
	reg, _ := call("POST", "/register", "", `{"client_name":"Synthetic ChatGPT","redirect_uris":["https://client.example/callback"]}`, "", 201)
	id := firstString(decode(reg), "client_id")
	bind(id, "chat")
	const verifier = "synthetic-chatgpt-authorization-code-verifier-123456"
	form := url.Values{"client_id": {id}, "redirect_uri": {"https://client.example/callback"}, "resource": {cfg.MCPResource}, "scope": {"gptadmin.read gptadmin.exec"}, "password": {cfg.AdminPassword}, "code_challenge": {oauthInventoryPKCE(verifier)}, "code_challenge_method": {"S256"}, "state": {"qa"}}
	_, redirect := call("POST", "/authorize", "", form.Encode(), "", 302)
	exchange := url.Values{"client_id": {id}, "redirect_uri": form["redirect_uri"], "resource": form["resource"], "grant_type": {"authorization_code"}, "code_verifier": {verifier}, "code": {oauthInventoryRedirectCode(t, redirect.Get("Location"))}}
	grant, _ := call("POST", "/token", "", exchange.Encode(), "", 200)
	chat := firstString(decode(grant), "access_token")
	managed := func(label, profile string) string {
		raw, _ := call("POST", "/admin/api/mcp/issue-token", "ctl", `{"client_id":"`+label+`","ttl_days":1}`, "", 200)
		m := decode(raw)
		bind(firstString(m, "token_id"), profile)
		return firstString(m, "access_token")
	}
	code, sibling := managed("opencode", "code"), managed("opencode", "sandbox")
	if chat == "" || code == "" || sibling == "" || chat == code || code == sibling || chat == sibling {
		t.Fatal("identities not distinct")
	}
	resource := func(token string) string {
		raw, _ := call("POST", "/mcp", token, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"gptadmin://startup-instructions"}}`, "", 200)
		rows := outputRows(mapValue(decode(raw)["result"])["contents"])
		if len(rows) != 1 {
			t.Fatal("no startup resource")
		}
		return firstString(mapValue(rows[0]), "text")
	}
	link, _ := call("POST", "/admin/api/bootstrap-links", "ctl", `{"profile_id":"chat","label":"synthetic"}`, "", 201)
	u, err := url.Parse(firstString(decode(link), "url"))
	if err != nil {
		t.Fatal(err)
	}
	check := func(marker string, lhc bool) {
		t.Helper()
		doc := resource(chat)
		stored, _ := call("GET", set, "ctl", "", "", 200)
		if decode(stored)["content"] != marker || doc != resource(code) || !strings.HasPrefix(doc, marker+"\n") || strings.Contains(doc, "LHC") != lhc {
			t.Fatal("divergent instructions", marker)
		}
		other := resource(sibling)
		if strings.Contains(other, "shared-one") || strings.Contains(other, "shared-two") || !strings.Contains(other, "Current profile instructions.") {
			t.Fatal("sibling changed")
		}
		for _, token := range []string{chat, code, sibling} {
			raw, _ := call("POST", "/mcp", token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"schema","arguments":{"target":"hub"}}}`, "", 200)
			result := mapValue(decode(raw)["result"])
			if strings.Contains(raw, "access profile denies this facade") != (token == code) || (token != code && (len(result) == 0 || result["isError"] == true)) {
				t.Fatal("rights changed", token == code)
			}
		}
		text, _ := call("GET", u.Path+"/instructions.md", "", "", "", 200)
		manifest, _ := call("GET", u.Path+"/manifest.json", "", "", "", 200)
		if !strings.Contains(text, doc) || strings.Contains(text, bootstrapLHCFixture) != lhc || (decode(manifest)["lhc"] != nil) != lhc || (!lhc && (!strings.Contains(text, "pure functions") || strings.Contains(strings.ToLower(text), "last human commit"))) {
			t.Fatal("wrong bootstrap generation")
		}
	}
	check("shared-one", true)
	before := resource(sibling)
	call("PUT", set, "ctl", `{"content":"shared-two"}`, headers.Get("ETag"), 200)
	call("PUT", set, "ctl", `{"content":"stale"}`, headers.Get("ETag"), 412)
	check("shared-two", true)
	if resource(sibling) != before {
		t.Fatal("sibling edit leaked")
	}
	stop()
	start("1")
	check("shared-two", false)
	stop()
	start("0")
	check("shared-two", true)
}
