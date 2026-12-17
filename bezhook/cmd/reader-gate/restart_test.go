//go:build linux

package main_test

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessPreservesClaimsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "gate")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	port := strings.TrimPrefix(addr, "127.0.0.1:")
	l.Close()
	client := &http.Client{Timeout: time.Second}
	start := func() *exec.Cmd {
		cmd := exec.Command(bin, "-port", port, "-reserved", "existing")
		cmd.Env = append(os.Environ(), "STATE_DIRECTORY="+dir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err == nil {
				c.Close()
				return cmd
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("gate did not start")
		return nil
	}
	call := func(op string, content any) map[string]any {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"version": "0.1.0", "op": op, "content": content})
		resp, err := client.Post("http://"+addr+"/", "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	login := func(key string) map[string]any {
		metas := map[string]string{"reader_key": strings.Repeat(key, 32), "reader_name": "app", "reader_ttl": "1h"}
		result := call("Login", map[string]any{"metas": metas})
		return map[string]any{"run_id": result["content"].(map[string]any)["run_id"], "metas": metas}
	}
	proxy := func(user map[string]any) map[string]any {
		return map[string]any{"user": user, "proxy_name": "reader-app", "subdomain": "app", "proxy_type": "http"}
	}
	first := start()
	reservedMetas := map[string]string{"reader_key": strings.Repeat("03", 32), "reader_name": "existing", "reader_ttl": "1h"}
	reservedLogin := call("Login", map[string]any{"metas": reservedMetas})
	reservedUser := map[string]any{"run_id": reservedLogin["content"].(map[string]any)["run_id"], "metas": reservedMetas}
	if got := call("NewProxy", map[string]any{"user": reservedUser, "proxy_name": "reader-existing", "subdomain": "existing", "proxy_type": "http"}); got["reject"] != true {
		t.Fatal("configured reserved name accepted")
	}
	owner := login("01")
	if result := call("NewProxy", proxy(owner)); result["reject"] == true {
		t.Fatal(result)
	}
	before := call("NewUserConn", map[string]any{"user": owner, "proxy_name": "reader-app", "proxy_type": "http"})["content"].(map[string]any)["user"].(map[string]any)["metas"].(map[string]any)["reader_expires"]
	snapshot, err := os.ReadFile(filepath.Join(dir, "leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(snapshot, []byte(strings.Repeat("01", 32))) || bytes.Contains(snapshot, []byte(owner["run_id"].(string))) {
		t.Fatal("raw reader credential persisted")
	}
	info, err := os.Stat(filepath.Join(dir, "leases.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("snapshot is not private")
	}
	second := exec.Command(bin, "-port", "1")
	second.Env = append(os.Environ(), "STATE_DIRECTORY="+dir)
	if err := second.Run(); err == nil {
		t.Fatal("second writer accepted")
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()
	restarted := start()
	other := login("02")
	if result := call("NewProxy", proxy(other)); result["reject"] != true {
		t.Fatalf("competitor took live lease: %v", result)
	}
	result := call("NewUserConn", map[string]any{"user": owner, "proxy_name": "reader-app", "proxy_type": "http"})
	if result["reject"] == true {
		t.Fatalf("owner lost on restart: %v", result)
	}
	if got := result["content"].(map[string]any)["user"].(map[string]any)["metas"].(map[string]any)["reader_expires"]; got != before {
		t.Fatal("restart changed expiry")
	}
	if result := call("NewWorkConn", map[string]any{"user": owner}); result["reject"] == true {
		t.Fatal("owner work rejected")
	}
	if result := call("NewProxy", proxy(owner)); result["reject"] == true {
		t.Fatal("owner retry rejected")
	}
	if result := call("CloseProxy", map[string]any{"user": owner, "proxy_name": "reader-app"}); result["reject"] == true {
		t.Fatal("verified close rejected")
	}
	if err := restarted.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = restarted.Wait()
	restarted = start()
	replacement := login("02")
	if result := call("NewProxy", proxy(replacement)); result["reject"] == true {
		t.Fatal("replacement rejected")
	}
	call("CloseProxy", map[string]any{"user": owner, "proxy_name": "reader-app"})
	if result := call("NewUserConn", map[string]any{"user": replacement, "proxy_name": "reader-app", "proxy_type": "http"}); result["reject"] == true {
		t.Fatal("stale close removed replacement")
	}
	if err := restarted.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = restarted.Wait()
	if err := os.WriteFile(filepath.Join(dir, "leases.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	corrupt := exec.Command(bin, "-port", port)
	corrupt.Env = append(os.Environ(), "STATE_DIRECTORY="+dir)
	if err := corrupt.Run(); err == nil {
		t.Fatal("corrupt state accepted")
	}
}
