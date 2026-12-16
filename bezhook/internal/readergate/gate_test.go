package readergate_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
)

func TestLoginAndProxyPolicy(t *testing.T) {
	h := readergate.New("1MB", bytes.NewReader(append(bytes.Repeat([]byte{42}, 32), bytes.Repeat([]byte{43}, 32)...)))
	call := func(op string, content any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"version": "0.1.0", "op": op, "content": content})
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("POST", "/", bytes.NewReader(b)))
		var v map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	key := strings.Repeat("01", 32)
	login := call("Login", map[string]any{"run_id": "attacker", "metas": map[string]string{"reader_key": key}})
	if login["reject"] == true || login["content"] == nil {
		t.Fatal(login)
	}
	c := login["content"].(map[string]any)
	run := c["run_id"].(string)
	if len(run) != 64 || run == "attacker" {
		t.Fatal("invalid capability")
	}
	reconnect := call("Login", map[string]any{"run_id": run, "metas": map[string]string{"reader_key": key}})
	if reconnect["content"].(map[string]any)["run_id"] == run {
		t.Fatal("reused capability on reconnect")
	}
	if call("Login", map[string]any{"metas": map[string]string{"reader_key": "bad"}})["reject"] != true {
		t.Fatal("invalid key accepted")
	}
	if call("NewProxy", map[string]any{"user": map[string]any{"run_id": run, "metas": map[string]string{"reader_key": key}}, "proxy_type": "tcp"})["reject"] != true {
		t.Fatal("tcp accepted")
	}
	data, _ := hex.DecodeString(key)
	sum := sha256.Sum256(data)
	label := "u-" + hex.EncodeToString(sum[:16])
	user := map[string]any{"run_id": run, "metas": map[string]string{"reader_key": key}}
	proxy := map[string]any{"user": user, "proxy_type": "http", "proxy_name": "reader-" + label, "subdomain": label}
	allowed := call("NewProxy", proxy)
	content, ok := allowed["content"].(map[string]any)
	if !ok || content["bandwidth_limit"] != "1MB" || content["bandwidth_limit_mode"] != "server" {
		t.Fatal(allowed)
	}
	proxy["subdomain"] = "u-" + strings.Repeat("a", 32)
	if call("NewProxy", proxy)["reject"] != true {
		t.Fatal("foreign label accepted")
	}
}
