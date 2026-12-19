package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// Real standalone writer + embedded executor with its own durable store.
// No upgrade, network peers, fallback store, or mocked receipt authority.
func TestDrainedWriterServesOnlyExactAuthorizedLocalReceipt(t *testing.T) {
	dir := t.TempDir()
	token := "fixture-only-drained-writer-control"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := func(work string) string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hc := hub.Config{Addr: l.Addr().String(), ConfigDir: work, CtlToken: token,
			ShellToken: "fixture-only-drained-writer-shell", AuthMode: "writer",
			AuthSnapshotBudget: 1 << 20, DefaultTimeout: 2 * time.Second, PollMaxTimeout: 5 * time.Second}
		ex := shell.Config{Name: "drained-receipt", IdentityDir: filepath.Join(work, "identity"),
			SpillDir: filepath.Join(work, "spool"), OutboxDir: filepath.Join(work, "outbox"),
			PollInterval: time.Second, HeartbeatInterval: time.Second, QueueTimeout: 1,
			SpoolRetention: time.Hour, DefaultHome: work, DefaultCwd: work, ExecTimeout: 10}
		done := make(chan error, 1)
		go func() { done <- Run(ctx, l, hc, ex) }()
		t.Cleanup(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Error("loopback Node did not shut down")
			}
		})
		return "http://" + l.Addr().String()
	}

	req := func(origin, method, path, auth, job string, body any) (int, map[string]any, error) {
		raw, _ := json.Marshal(body)
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(raw)
		}
		r, err := http.NewRequest(method, origin+path, reader)
		if err != nil {
			return 0, nil, err
		}
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if job != "" {
			r.Header.Set("MCP-Protocol-Version", "2026-07-28")
			r.Header.Set("Mcp-Method", "tasks/get")
			r.Header.Set("Mcp-Name", job)
		}
		response, err := (&http.Client{Timeout: 4 * time.Second}).Do(r)
		if err != nil {
			return 0, nil, err
		}
		defer response.Body.Close()
		var result map[string]any
		err = json.NewDecoder(response.Body).Decode(&result)
		return response.StatusCode, result, err
	}

	wait := func(within time.Duration, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("bounded fixture precondition not reached")
	}

	origin := start(dir)
	wait(20*time.Second, func() bool {
		status, _, _ := req(origin, "GET", "/version", "", "", nil)
		return status == 200
	})
	status, admission, err := req(origin, "POST", "/mcp-relay/call", token, "", map[string]any{
		"target": "shell:drained-receipt", "tool": "shell_exec", "background": true,
		"idempotency_key": "drained-exact-only", "arguments": map[string]any{"cmd": "printf one >> marker"},
	})
	id, _ := admission["job_id"].(string)
	if status != 200 || err != nil || id == "" {
		t.Fatalf("durable fixture admission failed: status=%d err=%v", status, err)
	}
	task := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tasks/get", "params": map[string]any{
		"taskId": id, "_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "drained-writer", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
		},
	}}
	get := func(url, auth string) map[string]any {
		_, result, _ := req(url, "POST", "/mcp", auth, id, task)
		row, _ := result["result"].(map[string]any)
		return row
	}
	var original map[string]any
	wait(25*time.Second, func() bool {
		original = get(origin, token)
		return original["taskId"] == id && original["status"] == "completed"
	})
	store := filepath.Join(dir, "outbox", "history", id+".result")
	if _, err := os.Stat(store); err != nil {
		t.Fatal("fixture Job must have an authoritative durable result")
	}
	status, _, err = req(origin, "POST", "/admin/api/node/drain", token, "", map[string]any{"action": "begin", "reason": "exact-read-fixture"})
	if status != 200 || err != nil {
		t.Fatalf("fixture drain refused: status=%d err=%v", status, err)
	}
	wait(20*time.Second, func() bool {
		status, proof, _ := req(origin, "GET", "/admin/api/node/drain", token, "", nil)
		return status == 200 && proof["ready_to_stop"] == true
	})
	if after := get(origin, token); !reflect.DeepEqual(after, original) {
		t.Fatalf("drained writer did not return exact original receipt (typed status=%v)", after["status"])
	}
	requireDenied := func(url, bearer, label string) {
		t.Helper()
		status, reply, err := req(url, "POST", "/mcp", bearer, id, task)
		if err != nil || reply["result"] != nil ||
			(status != http.StatusUnauthorized && status != http.StatusForbidden &&
				(status != http.StatusOK || reply["error"] == nil)) {
			t.Fatalf("%s did not get an explicit denial: status=%d err=%v", label, status, err)
		}
	}
	requireDenied(origin, "fixture-wrong-token", "wrong bearer")
	other := start(t.TempDir())
	wait(20*time.Second, func() bool {
		status, _, _ := req(other, "GET", "/version", "", "", nil)
		return status == 200
	})
	requireDenied(other, token, "different writer")
	if err = os.Remove(store); err != nil {
		t.Fatal(err)
	}
	requireDenied(origin, token, "deleted authoritative receipt")
	marker, err := os.ReadFile(filepath.Join(dir, "marker"))
	if err != nil || string(marker) != "one" {
		t.Fatal("fixture execution did not happen exactly once")
	}
}
