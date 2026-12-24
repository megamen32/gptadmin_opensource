package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestNativeVaultOutput(t *testing.T) {
	s := newSecretTestServer(t)
	value := "fixture-unbound\nline"
	ref := createReadySecretForTest(t, s, "ONE", value)
	_, token, err := s.secretStore.CreateRequest("other", "other", "OTHER", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.secretStore.ConsumeRequest(token, "fixture-foreign")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"code":"return {text:'fixture-unbound\\nline',other:'fixture-foreign'}"}}}`
	resp := callSecretMCP(t, s, body)
	var frame map[string]any
	if json.Unmarshal(resp.Body.Bytes(), &frame) != nil {
		t.Fatal("bad RPC")
	}
	text := firstString(mapValue(mapValue(frame["result"])["structuredContent"]), "text")
	if strings.Contains(resp.Body.String(), "fixture-") || strings.Contains(resp.Body.String(), other.Ref) || !strings.Contains(resp.Body.String(), "redacted:secret:hidden") || !strings.Contains(resp.Body.String(), "redacted:secret:"+ref.Ref) {
		t.Errorf("MCP masking failed: status=%d text length=%d", resp.Code, len(text))
	}
	s.mu.Lock()
	s.addAuditLocked("test", map[string]any{"error": value})
	s.mu.Unlock()
	b, err := os.ReadFile(s.auditStatePath())
	if err != nil || bytes.Contains(b, []byte("fixture-")) || !bytes.Contains(b, []byte("redacted:secret:hidden")) {
		t.Error("audit not masked")
	}
	var log bytes.Buffer
	if _, err := s.ProtectedLog(&log).Write([]byte("failed: " + value)); err != nil || log.String() != "failed: <redacted:secret:hidden>" {
		t.Error("operational log not masked")
	}
	ro := httptest.NewRequest("GET", "/mcp", nil)
	ro.Header.Set("Authorization", "Bearer ctl")
	ro = requestWithAuthClaims(ro, map[string]any{"scope": "gptadmin.read", "access_mode": accessModeReadonly})
	if s.maskOutput(ro, value, false) != "<redacted:secret:hidden>" {
		t.Error("read-only caller saw reference")
	}
	if err := os.Remove(s.secretStore.recordPath(ref.Ref)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LocalOutputFilter(""); err == nil {
		t.Error("missing encrypted record did not close capture")
	}
	if got := callSecretMCP(t, s, body).Body.String(); strings.Contains(got, "fixture-") || !strings.Contains(got, "withheld") {
		t.Error("unavailable protection leaked output")
	}
}

func TestNativeVaultChunkBoundaries(t *testing.T) {
	m := outputMask{patterns: map[byte][]outputPattern{'a': {{value: "abcdef", replacement: "LONG"}, {value: "abc", replacement: "SHORT"}}}}
	for _, tc := range []struct{ input, want string }{{"xxabcdefabc", "xxLONGSHORT"}, {"abcde", "SHORTde"}, {"abcxabcdef", "SHORTxLONG"}, {"a", "a"}} {
		for i := 0; i <= len(tc.input); i++ {
			a, n := m.chunk(tc.input[:i], false)
			b, _ := m.chunk(tc.input[n:], true)
			if a+b != tc.want {
				t.Errorf("wrong split %d", i)
			}
		}
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("abcdef"))
	out, err := m.value(map[string]any{"stdout_base64": encoded, "error": []string{"abcdef"}})
	if err != nil || mapValue(out)["stdout_base64"] != base64.StdEncoding.EncodeToString([]byte("LONG")) {
		t.Error("binary masking failed")
	}
}

func TestNativeVaultStream(t *testing.T) {
	s := newSecretTestServer(t)
	createReadySecretForTest(t, s, "ONE", "fixture-unbound\nline")
	createReadySecretForTest(t, s, "TWO", "fixture-attached")
	dir := t.TempDir()
	executor := shell.New(shell.Config{Name: "fixture", Token: "fixture-only", SpillDir: dir, IdentityDir: t.TempDir(), LogLimit: 8, ExecTimeout: 5, OutputFilter: s.LocalOutputFilter})
	defer executor.Close()
	web := httptest.NewServer(executor.Handler())
	defer web.Close()
	rpc, _ := http.NewRequest("POST", web.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"fixture-attached"}`))
	rpc.Header.Set("Authorization", "Bearer fixture-only")
	reply, err := web.Client().Do(rpc)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reply.Body)
	reply.Body.Close()
	if err != nil || reply.StatusCode != 200 || !bytes.Contains(raw, []byte("redacted:secret:hidden")) || bytes.Contains(raw, []byte("fixture-attached")) {
		t.Error("Shell MCP error leaked a value or was not exercised")
	}
	req, _ := http.NewRequest("POST", web.URL+"/exec/live", strings.NewReader(`{"cmd":"printf 'fixture-un'; printf 'fixture-at' >&2; sleep .1; printf 'bound\\nline'; printf 'tached' >&2"}`))
	req.Header.Set("Authorization", "Bearer fixture-only")
	res, err := web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	streams := map[string]string{}
	dec := json.NewDecoder(res.Body)
	var exit struct {
		StdoutPath string `json:"stdout_path"`
		StderrPath string `json:"stderr_path"`
	}
	for dec.More() {
		var event struct{ Type, Stream, Data string }
		if dec.Decode(&event) != nil {
			t.Fatal("bad NDJSON")
		}
		if strings.Contains(event.Data, "fixture-") {
			t.Error("raw stream fragment")
		}
		if event.Type == "chunk" {
			streams[event.Stream] += event.Data
		}
		if event.Type == "exit" {
			if json.Unmarshal([]byte(event.Data), &exit) != nil {
				t.Fatal("bad exit")
			}
		}
	}
	for name, path := range map[string]string{"stdout": exit.StdoutPath, "stderr": exit.StderrPath} {
		b, err := os.ReadFile(path)
		if err != nil || string(b) != "<redacted:secret:hidden>" || string(b) != streams[name] {
			t.Errorf("unsafe or missing %s spool/stream", name)
		}
	}
}

func TestNativeVaultRestart(t *testing.T) {
	s := newSecretTestServer(t)
	value := "synthetic-record-only"
	ref := createReadySecretForTest(t, s, "ONE", value)
	now := nowFloat()
	s.mu.Lock()
	s.shellJobs["masked-receipt"] = &shellJob{ID: "masked-receipt", Server: "test", ToolName: "shell_exec", Status: "failed", CreatedAt: now, DoneAt: now, Result: map[string]any{"stdout": value}, Error: map[string]any{"message": value}}
	err := s.saveTaskStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(s.cfg)
	defer restarted.Close()
	job := restarted.shellJobs["masked-receipt"]
	if job == nil {
		t.Fatal("missing task")
	}
	saved, _ := json.Marshal([]any{job.Result, job.Error})
	if bytes.Contains(saved, []byte(value)) {
		t.Fatal("raw receipt restored from disk")
	}
	req := httptest.NewRequest("GET", "/mcp-relay/job/masked-receipt", nil)
	req.Header.Set("Authorization", "Bearer ctl")
	w := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "redacted:secret:"+ref.Ref) || strings.Contains(w.Body.String(), value) {
		t.Errorf("masked readback missing, HTTP %d", w.Code)
	}
}

func TestNativeVaultUsesStatusPolicy(t *testing.T) {
	s := newSecretTestServer(t)
	values := []string{"synthetic-legacy-only", "synthetic-profile-only", "synthetic-common-only"}
	refs := make([]string, len(values))
	for i, owner := range []string{secretOwnerFingerprintValue("claim:alice"), "vault:profile:ops", "vault:shared"} {
		_, token, err := s.secretStore.CreateRequest(owner, "fixture", "TEST", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		record, err := s.secretStore.ConsumeRequest(token, values[i])
		if err != nil {
			t.Fatal(err)
		}
		refs[i] = record.Ref
	}
	persisted := s.maskOutput(nil, values, true)
	for _, tc := range []struct {
		subject, profile string
		allowed          bool
	}{{"alice", "ops", true}, {"bob", "ops", true}, {"carol", "other", true}, {"denied", "ops", false}} {
		r := requestWithAuthClaims(httptest.NewRequest("POST", "/mcp", nil), map[string]any{"sub": tc.subject, "scope": "gptadmin.read gptadmin.exec", "access_mode": "full"})
		tools := []string{"secret_status"}
		if !tc.allowed {
			tools = []string{"discover"}
		}
		r = requestWithAccessProfile(r, AccessProfile{ID: tc.profile, AccessMode: "full", AllowedTargets: []string{"hub"}, AllowedTools: tools})
		for _, input := range []any{values, persisted} {
			out, ok := s.maskOutput(r, input, false).([]any)
			if !ok || len(out) != len(values) {
				t.Fatal("missing masked output")
			}
			for i, ref := range refs {
				status := mapValue(s.secretToolForRequest(r, "secret_status", map[string]any{"secret_ref": ref}))
				visible := tc.allowed && status["status"] == "ready" && status["secret_ref"] == ref
				id := "hidden"
				if visible {
					id = ref
				}
				if out[i] != "<redacted:secret:"+id+">" {
					t.Fatalf("visibility mismatch for %s case %d", tc.subject, i)
				}
				if inputList, ok := input.([]string); ok && len(inputList) > 0 && visible {
					t.Logf("%s can see reference %d", tc.subject, i)
				}
			}
		}
	}
}
