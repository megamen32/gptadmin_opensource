package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestRealExecutorOutputLimitOverride(t *testing.T) {
	t.Setenv("LOG_LIMIT_B", "100000")
	dir := t.TempDir()
	router := hub.New(hub.Config{ConfigDir: filepath.Join(dir, "hub"), CtlToken: "fixture-control", ShellToken: "fixture-shell", DefaultTimeout: 20 * time.Second})
	defer router.Close()
	web := httptest.NewServer(router.Handler())
	defer web.Close()
	cfg := shell.Config{Name: "output-override", Token: "fixture-executor-token-123456789", HubURL: web.URL, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, HeartbeatEnabled: true, HeartbeatInterval: time.Second, PollInterval: time.Second, ExecTimeout: 20, LogLimit: shell.FromEnv().LogLimit, DisableSelfUpdate: true, DefaultHome: dir, DefaultCwd: dir, InspectRoots: []string{dir}}
	cfg.OutputFilter = router.LocalOutputFilter
	executor := shell.New(cfg)
	defer executor.Close()
	executor.SetLocalReceiptHandler(router.Handler())
	name, identity, err := executor.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err = router.RegisterLocalExecutor(name, identity, cfg.Token); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- executor.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()
	code := fmt.Sprintf("const r=await mcp.shell(%q,['python3','-c',%q]);return {bytes:r.stdout.length,ok:r.ok,truncated:r.truncated};", "shell:"+name, "print('x'*80000,end='')")
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": map[string]any{"code": code, "max_output_bytes": 100000, "timeout_ms": 30000}}})
	req, _ := http.NewRequest("POST", web.URL+"/mcp", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer fixture-control")
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"bytes":80000`) || !strings.Contains(string(body), `"truncated":false`) || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("override lost output: %.1500s", body)
	}
}
