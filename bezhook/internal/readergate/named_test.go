package readergate_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
)

func TestNamedReaderClaimAndConflict(t *testing.T) {
	h := readergate.New("1MB", bytes.NewReader(append(bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 96)...)))
	call := func(op string, content any) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"version": "0.1.0", "op": op, "content": content})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(body)))
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	key := strings.Repeat("01", 32)
	metas := map[string]string{"reader_key": key, "reader_name": "myapp", "reader_ttl": "72h0m0s"}
	login := call("Login", map[string]any{"metas": metas})
	content, ok := login["content"].(map[string]any)
	if !ok {
		t.Fatalf("named login rejected: %v", login)
	}
	run := content["run_id"].(string)
	proxy := map[string]any{"user": map[string]any{"run_id": run, "metas": metas}, "proxy_type": "http", "proxy_name": "reader-myapp", "subdomain": "myapp"}
	if got := call("NewProxy", proxy); got["reject"] == true {
		t.Fatalf("named proxy rejected: %v", got)
	}
	other := map[string]string{"reader_key": strings.Repeat("02", 32), "reader_name": "myapp", "reader_ttl": "72h0m0s"}
	otherLogin := call("Login", map[string]any{"metas": other})
	otherContent, ok := otherLogin["content"].(map[string]any)
	if !ok {
		t.Fatalf("conflicting login rejected: %v", otherLogin)
	}
	otherRun := otherContent["run_id"].(string)
	otherProxy := map[string]any{"user": map[string]any{"run_id": otherRun, "metas": other}, "proxy_type": "http", "proxy_name": "reader-myapp", "subdomain": "myapp"}
	if got := call("NewProxy", otherProxy); got["reject"] != true {
		t.Fatalf("conflicting claim accepted: %v", got)
	}
	user := map[string]any{"run_id": run, "metas": metas}
	if got := call("NewUserConn", map[string]any{"user": user, "proxy_name": "reader-myapp", "proxy_type": "http"}); got["reject"] == true {
		t.Fatalf("live user connection rejected: %v", got)
	} else if got["content"].(map[string]any)["user"].(map[string]any)["metas"].(map[string]any)["reader_expires"] == nil {
		t.Fatalf("missing expiry: %v", got)
	}
	call("CloseProxy", map[string]any{"user": map[string]any{"run_id": otherRun, "metas": other}, "proxy_name": "reader-myapp"})
	if got := call("NewProxy", otherProxy); got["reject"] != true {
		t.Fatalf("stale close released grant: %v", got)
	}
	call("CloseProxy", map[string]any{"user": user, "proxy_name": "reader-myapp"})
	if got := call("NewProxy", otherProxy); got["reject"] != true {
		t.Fatalf("rejected run retained: %v", got)
	}
	otherLogin = call("Login", map[string]any{"metas": other})
	otherRun = otherLogin["content"].(map[string]any)["run_id"].(string)
	otherProxy["user"] = map[string]any{"run_id": otherRun, "metas": other}
	if got := call("NewProxy", otherProxy); got["reject"] == true {
		t.Fatalf("fresh claim after close rejected: %v", got)
	}
	if got := call("NewUserConn", map[string]any{"user": user, "proxy_name": "reader-myapp", "proxy_type": "http"}); got["reject"] != true {
		t.Fatalf("stale run accepted: %v", got)
	}
}
