package hub

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNodeRuntimeStopsListenerOnCancellation(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "node-test-control", ShellToken: "node-test-shell"})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeContext(ctx, listener) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("node listener did not stop")
	}
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("listener remains open")
	}
}

func TestNodeShutdownReleasesOpenCatalogSubscription(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{ConfigDir: t.TempDir(), OutputDir: t.TempDir(), CtlToken: "fixture-owner", ShutdownGrace: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ServeContext(ctx, listener) }()
	payload := `{"jsonrpc":"2.0","id":42,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	r, err := http.NewRequest(http.MethodPost, "http://"+listener.Addr().String()+"/mcp", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer fixture-owner")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	r.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("subscription failed: %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("open subscription blocked graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener still draining")
	}
}

func TestNodeLocalQueueRejectsFleetCredential(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), ShellToken: "fleet-token"})
	defer s.Close()
	identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fingerprint"}
	if err := s.RegisterLocalExecutor("local", identity, strings.Repeat("t", 32)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/queue/local", "/queue/local/result", "/queue/%256cocal/result", "/queue/%20local%20/result"} {
		r := httptest.NewRequest("POST", path, nil)
		r.Header.Set("Authorization", "Bearer fleet-token")
		w := httptest.NewRecorder()
		called := false
		s.requireShell(func(http.ResponseWriter, *http.Request) { called = true })(w, r)
		if called || w.Code != http.StatusUnauthorized {
			t.Fatalf("fleet token reached local queue %s", path)
		}
	}
}

func TestNodeLocalEnrollmentRejectsReplacementIdentity(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	identity := map[string]string{"server_id": "local-id", "public_key": "local-key", "fingerprint": "local-fingerprint"}
	if err := s.RegisterLocalExecutor("local", identity, strings.Repeat("t", 32)); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/queue/local?public_key=other", nil)
	s.mu.Lock()
	accepted := s.touchShellPollLocked("local", request)
	gotKey := s.agents["shell:local"].Meta["public_key"]
	s.mu.Unlock()
	if accepted || gotKey != "local-key" {
		t.Fatal("remote poll replaced pinned local identity")
	}
	if err := s.RegisterLocalExecutor("local", identity, strings.Repeat("t", 32)); err != nil {
		t.Fatal(err)
	}
	identity["public_key"] = "different-key"
	if err := s.RegisterLocalExecutor("local", identity, strings.Repeat("t", 32)); err == nil {
		t.Fatal("silently replaced local identity")
	}
}

func TestNodeLocalResultCannotArriveThroughAnotherQueue(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	result := s.callShellTool("shell:local", "shell_exec", map[string]any{"cmd": "printf local"}, true, time.Second)
	id := firstString(result, "job_id")
	if id == "" {
		t.Fatalf("missing job id: %v", result)
	}
	r := httptest.NewRequest("POST", "/queue/other/result", strings.NewReader(`{"id":"`+id+`","result":{"return_code":0}}`))
	w := httptest.NewRecorder()
	s.shellQueueResult(w, r, "other")
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign result accepted: %d %s", w.Code, w.Body.String())
	}
}
