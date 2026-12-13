package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestRealExecutorLongPollAbove55(t *testing.T) {
	dir := t.TempDir()
	router := hub.New(hub.Config{ConfigDir: dir, CtlToken: "fixture-control", ShellToken: "fixture-shell", DefaultTimeout: 10 * time.Second})
	defer router.Close()
	type event struct {
		start   bool
		timeout string
	}
	events := make(chan event, 20)
	handler := router.Handler()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/queue/poll-fixture" {
			events <- event{true, r.URL.Query().Get("timeout")}
			defer func() { events <- event{false, r.URL.Query().Get("timeout")} }()
		}
		handler.ServeHTTP(w, r)
	}))
	defer web.Close()
	req, _ := http.NewRequest(http.MethodPut, web.URL+"/admin/api/settings", bytes.NewBufferString(`{"shell_queue_long_poll_seconds":100}`))
	req.Header.Set("Authorization", "Bearer fixture-control")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("settings: %d", res.StatusCode)
	}
	cfg := shell.Config{Name: "poll-fixture", Token: "fixture-executor-token-1234567890", IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), HubURL: web.URL, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 100, PollInterval: time.Second, DisableSelfUpdate: true, DefaultHome: dir, DefaultCwd: dir, ExecTimeout: 10}
	executor := shell.New(cfg)
	defer executor.Close()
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
	select {
	case e := <-events:
		if !e.start || e.timeout != "100" {
			t.Fatalf("unexpected first poll: %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not poll")
	}
	select {
	case e := <-events:
		t.Fatalf("poll ended before 92 seconds: %+v", e)
	case <-time.After(92 * time.Second):
	}
	body := []byte(`{"target":"shell:poll-fixture","tool":"shell_exec","arguments":{"cmd":"printf poll-proof"},"background":true}`)
	req, _ = http.NewRequest(http.MethodPost, web.URL+"/mcp-relay/call", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer fixture-control")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var reply map[string]any
	_ = json.Unmarshal(raw, &reply)
	id, _ := reply["job_id"].(string)
	if res.StatusCode != 200 || id == "" {
		t.Fatalf("submit: %d %s", res.StatusCode, raw)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, web.URL+"/mcp-relay/job/"+id+"?detail=full", nil)
		req.Header.Set("Authorization", "Bearer fixture-control")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		var result map[string]any
		_ = json.Unmarshal(raw, &result)
		if result["status"] == "completed" {
			if !bytes.Contains(raw, []byte("poll-proof")) {
				t.Fatalf("missing output: %s", raw)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("executor did not finish job")
}
