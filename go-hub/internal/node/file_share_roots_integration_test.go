package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// The owner-class file stream: a caller authorized for unrestricted shell on
// this machine may share files through admin-approved working directories that
// the executor's configured inspect roots do not cover. Without a grant the
// same request must keep failing.
func TestRealFileShareThroughApprovedWorkingDirectory(t *testing.T) {
	t.Setenv("HUB_PUBLIC_URL", "https://hub.test")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	router := hub.New(hub.Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: "share-test-control-token", ShellToken: "share-test-shell-token", DefaultTimeout: 20 * time.Second})
	defer router.Close()
	web := httptest.NewServer(router.Handler())
	defer web.Close()
	cfg := shell.Config{Name: "share-integration", Token: "share-test-local-token-12345678901234567890", HubURL: web.URL, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, HeartbeatEnabled: true, HeartbeatInterval: time.Second, PollInterval: time.Second, ExecTimeout: 20, LogLimit: 8192, DisableSelfUpdate: true, DefaultHome: dir, DefaultCwd: dir, InspectRoots: []string{filepath.Join(dir, "spill")}}
	executor := shell.New(cfg)
	defer executor.Close()
	name, identity, err := executor.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err = router.RegisterLocalExecutor(name, identity, cfg.Token); err != nil {
		t.Fatal(err)
	}
	router.SetLocalFileShareExecutor(executor)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- executor.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()

	workDir := filepath.Join(dir, "ai-race")
	if err = os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	admin := func(method, path, body string) {
		t.Helper()
		request, _ := http.NewRequest(method, web.URL+path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer share-test-control-token")
		request.Header.Set("Content-Type", "application/json")
		response, e := http.DefaultClient.Do(request)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("admin %s %s: HTTP %d %s", method, path, response.StatusCode, raw)
		}
	}
	share := func(action, path string) (map[string]any, string) {
		t.Helper()
		extra := map[string]any{}
		if action == "download_url" {
			extra["hash"] = true
		}
		args := map[string]any{"action": action, "target": "file:" + name, "path": path, "ttl_seconds": 300}
		for k, v := range extra {
			args[k] = v
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "file_share", "arguments": args}})
		request, _ := http.NewRequest("POST", web.URL+"/mcp", bytes.NewReader(payload))
		request.Header.Set("Authorization", "Bearer share-test-control-token")
		request.Header.Set("Content-Type", "application/json")
		response, e := http.DefaultClient.Do(request)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("file_share %s: HTTP %d %s", action, response.StatusCode, raw)
		}
		var envelope struct {
			Result struct {
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if e = json.Unmarshal(raw, &envelope); e != nil {
			t.Fatalf("file_share %s response=%s", action, raw)
		}
		return envelope.Result.StructuredContent, string(raw)
	}
	target := filepath.Join(workDir, "history-import.tar.gz")
	jsonField := func(raw []byte, name string) string {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			return ""
		}
		v, _ := m[name].(string)
		return v
	}

	if structured, raw := share("upload_url", target); structured["status"] != "failed" ||
		!strings.Contains(structured["error"].(string), "outside configured filesystem ACL roots") {
		t.Fatalf("without a grant the share must stay refused: %s", raw)
	}

	admin("PUT", "/admin/api/filesystem-roots/"+name, `{"roots":["`+workDir+`"]}`)
	structured, _ := share("upload_url", target)
	link, ok := structured["url"].(string)
	if !ok || !strings.HasPrefix(link, "https://hub.test/_file-share/") {
		t.Fatalf("upload link missing: %v", structured)
	}
	data := []byte("history import payload")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	put, err := http.NewRequest(http.MethodPut, strings.Replace(link, "https://hub.test", web.URL, 1), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(put)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 && response.StatusCode != http.StatusCreated {
		t.Fatalf("upload PUT: HTTP %d %s", response.StatusCode, rawBody)
	}
	if got := jsonField(rawBody, "sha256"); got != digest {
		t.Fatalf("upload receipt sha256=%s want %s", got, digest)
	}
	disk, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(disk, data) {
		t.Fatalf("real file on disk differs: %v", err)
	}
	structured, _ = share("download_url", target)
	// reuse the helper with an extra argument

	downLink, _ := structured["url"].(string)
	get, err := http.Get(strings.Replace(downLink, "https://hub.test", web.URL, 1))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != 200 || !bytes.Equal(got, data) {
		t.Fatalf("download: HTTP %d bytes=%d", get.StatusCode, len(got))
	}
	if structured["sha256"] != digest {
		t.Fatalf("digest=%v want %s", structured["sha256"], digest)
	}
	// The grant is scoped to its machine and its directories: a path outside
	// the approved working directory stays refused for the same caller.
	if structured, raw := share("upload_url", filepath.Join(dir, "outside.bin")); structured["status"] != "failed" {
		t.Fatalf("outside the approved directory must stay refused: %s", raw)
	}
}
