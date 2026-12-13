package node

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedNativeSecretOutput(t *testing.T) {
	web, name, dir := transferUXHarness(t)
	save := func(label, value string) string {
		result, _ := transferUXMCP(t, web, "tools/call", map[string]any{"name": "secret_request", "arguments": map[string]any{"label": label, "env_name": "FIXTURE", "single_use": label == "retired"}})
		content := mapValue(mapValue(result)["structuredContent"])
		ref, _ := content["secret_ref"].(string)
		link, _ := content["input_url"].(string)
		u, err := url.Parse(link)
		if err != nil || !strings.HasPrefix(u.Path, "/secret-input/") || ref == "" {
			t.Fatal("no native input form")
		}
		response, err := http.PostForm(web.URL+u.Path, url.Values{"value": {value}})
		if err != nil {
			t.Fatal("input failed")
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatal("input rejected")
		}
		return ref
	}
	a := save("first", "fixture-attached")
	b := save("second", "fixture-unbound\nline")
	retired := save("retired", "fixture-single-use")
	args, _ := json.Marshal(map[string]any{"cmd": `printf '%s %s' "$FIXTURE" "$ONCE"; printf 'fixture-un' >&2; sleep .1; printf 'bound\nline' >&2`, "secret_env": map[string]string{"FIXTURE": a, "ONCE": retired}})
	code := fmt.Sprintf(`return await mcp.call(%q,"shell_exec",%s);`, "shell:"+name, args)
	result, raw := transferUXMCP(t, web, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"code": code, "timeout_ms": 30000, "max_output_bytes": 65536}})
	payload := mapValue(mapValue(mapValue(result)["structuredContent"])["result"])
	if payload["stdout"] != "<redacted:secret:"+a+"> <redacted:secret:hidden>" || payload["stderr"] != "<redacted:secret:"+b+">" || bytes.Contains(raw, []byte("fixture-")) {
		t.Errorf("masked MCP result missing: stdout=%T stderr=%T", payload["stdout"], payload["stderr"])
	}
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if bytes.Contains(data, []byte("fixture-attached")) || bytes.Contains(data, []byte("fixture-unbound")) || bytes.Contains(data, []byte("fixture-single-use")) {
			t.Errorf("raw output on disk: %s", filepath.Ext(path))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
