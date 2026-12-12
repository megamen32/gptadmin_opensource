package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestStandaloneWorkflowRestart(t *testing.T) {
	s, cfg := bootstrapTestServer(t)
	_, path, _ := bootstrapCreate(t, s)
	cfg.InstructionContextRequired = true
	cfg.InstructionSessionReceipts = true
	s.cfg.InstructionContextRequired = true
	s.cfg.InstructionSessionReceipts = true
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer ctl")
	old := instructionDiscovery(t, s, r)
	if !strings.Contains(firstString(old, "instructions"), "LHC") {
		t.Fatal("default workflow missing")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPTADMIN_DISABLE_LHC", "1")
	cfg.DisableLHC = FromEnv().DisableLHC
	cfg.BootstrapLHCPath = ""
	s = New(cfg)
	defer s.Close()
	stale := requestWithInstructionContext(r, map[string]any{"context": old["context"]})
	if s.validInstructionContext(stale) {
		t.Fatal("old signed context or persisted receipt survived switch")
	}
	fresh := instructionDiscovery(t, s, stale)
	if fresh["shared_workflow_version"] == old["shared_workflow_version"] || fresh["instruction_version"] == old["instruction_version"] {
		t.Fatal("workflow versions unchanged")
	}
	if !s.validInstructionContext(requestWithInstructionContext(r, map[string]any{"context": fresh["context"]})) {
		t.Fatal("new context rejected")
	}
	check := func(text string) {
		t.Helper()
		for _, bad := range []string{" lhc", "\"lhc\"", "final_lhc_rule", "last human commit", "last-human-commit"} {
			if strings.Contains(strings.ToLower(text), bad) {
				t.Fatal("unexpected package reference", bad)
			}
		}
	}
	check(firstString(fresh, "instructions"))
	_, newPath, _ := bootstrapCreate(t, s)
	for _, link := range []string{path, newPath} {
		for _, suffix := range []string{"", "/instructions.md", "/manifest.json", "/config.json", "/client.py"} {
			w := bootstrapRequest(t, s, "GET", link+suffix, "", nil)
			if w.Code != 200 {
				t.Fatal(suffix, w.Code)
			}
			if suffix != "/config.json" {
				check(w.Body.String())
			}
			if suffix == "/manifest.json" {
				var m map[string]any
				if json.Unmarshal(w.Body.Bytes(), &m) != nil || m["instruction_version"] != fresh["instruction_version"] || m["client_sha256"] == nil {
					t.Fatal("incorrect standalone manifest")
				}
			}
			if suffix == "" || suffix == "/instructions.md" {
				for _, want := range []string{"Current profile instructions.", "pure functions", "black-box", "expiry marker", "rollback checks", "secret_request"} {
					if !strings.Contains(w.Body.String(), want) {
						t.Fatal("missing rule", want)
					}
				}
			}
		}
	}
}

func TestWorkflowProfileDownloadsHTTP(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("GPTADMIN_DISABLE_LHC", mode)
			seed, cfg := bootstrapTestServer(t)
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.DisableLHC = FromEnv().DisableLHC
			if mode == "1" {
				cfg.BootstrapLHCPath = ""
			}
			s := New(cfg)
			defer s.Close()
			if w := instructionSetRequest(t, s, "PUT", "/admin/api/instruction-sets/qa", []byte(`{"content":"Named profile rules."}`), "*"); w.Code != 200 {
				t.Fatal(w.Code)
			}
			if w := instructionSetRequest(t, s, "PUT", "/admin/api/access-profiles/named", []byte(`{"id":"named","name":"Named","instruction_set_id":"qa","access_mode":"full","approval_mode":"unrestricted","allowed_targets":["hub"],"allowed_tools":["discover","search","schema"]}`), "*"); w.Code != 200 {
				t.Fatal(w.Code)
			}
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			send := func(method, path, token, body string, want int) []byte {
				t.Helper()
				req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				req.Header.Set("Content-Type", "application/json")
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != want {
					t.Fatal("unexpected HTTP result", resp.StatusCode, err)
				}
				return data
			}
			decode := func(data []byte) map[string]any {
				t.Helper()
				var m map[string]any
				if err := json.Unmarshal(data, &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			for profile, marker := range map[string]string{"sandbox": "Current profile instructions.", "named": "Named profile rules."} {
				link := decode(send("POST", "/admin/api/bootstrap-links", "ctl", `{"profile_id":"`+profile+`","label":"QA"}`, 201))
				u, err := url.Parse(firstString(link, "url"))
				if err != nil {
					t.Fatal(err)
				}
				doc := string(send("GET", u.Path+"/instructions.md", "", "", 200))
				manifest := decode(send("GET", u.Path+"/manifest.json", "", "", 200))
				hash := sha256.Sum256(send("GET", u.Path+"/client.py", "", "", 200))
				token := firstString(decode(send("GET", u.Path+"/config.json", "", "", 200)), "access_token")
				rpc := decode(send("POST", "/mcp", token, `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"gptadmin://startup-instructions"}}`, 200))
				rows := outputRows(mapValue(rpc["result"])["contents"])
				if len(rows) != 1 {
					t.Fatal("missing startup resource", rpc["error"])
				}
				text, _ := mapValue(rows[0])["text"].(string)
				_, packagePresent := manifest["lhc"]
				if !strings.Contains(text, marker) || !strings.Contains(doc, text) || manifest["instruction_version"] != instructionSetVersion(text) || manifest["client_sha256"] != hex.EncodeToString(hash[:]) || packagePresent != (mode == "0") || strings.Contains(doc, bootstrapLHCFixture) != packagePresent || strings.Contains(text, "LHC") != packagePresent {
					t.Fatal("inconsistent consumer delivery", profile, mode)
				}
				send("POST", "/admin/api/bootstrap-links", token, `{"profile_id":"sandbox"}`, 403)
			}
		})
	}
}
