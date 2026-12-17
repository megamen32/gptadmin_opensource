package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestNativeVaultLegacyPoll(t *testing.T) {
	s := newSecretTestServer(t)
	createReadySecretForTest(t, s, "OTHER", "synthetic-unused")
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := s.encodeShellQueueJobLocked(&shellJob{Server: "remote", ToolName: "shell_exec"}, httptest.NewRequest("GET", "/queue/remote?receipt_redaction=1", nil))
	if !errors.Is(err, errReceiptRedactionCapability) || len(data) != 0 {
		t.Fatal("legacy poll received protected job")
	}
}

func TestNativeVaultRemotePoll(t *testing.T) {
	s := newSecretTestServer(t)
	s.cfg.StandaloneAutoTrust = true
	s.cfg.DefaultTimeout = 15 * time.Second
	dir := t.TempDir()
	a := createReadySecretForTest(t, s, "BOUND", "alphaXomegaY")
	b := createReadySecretForTest(t, s, "OTHER", "bravoZdeltaQ")
	check := func(where string, data []byte) {
		for _, part := range []string{"alphaX", "omegaY", "bravoZ", "deltaQ", a.Ref, b.Ref} {
			if bytes.Contains(data, []byte(part)) {
				t.Errorf("disclosure in %s", where)
				return
			}
		}
	}
	var current atomic.Pointer[Server]
	current.Store(s)
	ready := make(chan struct{}, 1)
	receipts := make(chan string, 4)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/progress") || strings.HasSuffix(r.URL.Path, "/result") || strings.HasSuffix(r.URL.Path, "/history") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error("receipt read failed")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			check("queue event", raw)
			if strings.HasSuffix(r.URL.Path, "/result") {
				var event struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(raw, &event) != nil {
					t.Error("invalid receipt")
					return
				}
				data, err := os.ReadFile(filepath.Join(dir, "outbox", event.ID+".json"))
				if err != nil {
					t.Error("missing durable receipt")
				}
				check("outbox", data)
				receipts <- event.ID
			}
		}
		current.Load().Handler().ServeHTTP(w, r)
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/queue/") {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}))
	defer web.Close()
	ex := shell.New(shell.Config{Name: "remote", Token: s.cfg.ShellToken, HubURL: web.URL, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, PollInterval: time.Second, ExecTimeout: 10, LogLimit: 32, DisableSelfUpdate: true, DefaultHome: dir, DefaultCwd: dir})
	defer ex.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ex.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("no remote poll")
	}
	for _, rc := range []int{0, 7} {
		cmd := fmt.Sprintf(`printf '%%s' "${BOUND%%omega*}"; printf '\142ravoZ' >&2; sleep .1; printf '%%s' "${BOUND#*X}"; printf '\144eltaQ' >&2; printf '%%080d' 0; printf '%%080d' 0 >&2; touch ready%d; while [ ! -f go%d ]; do sleep .02; done; exit %d`, rc, rc, rc)
		args, _ := json.Marshal(map[string]any{"cmd": cmd, "secret_env": map[string]string{"BOUND": a.Ref}})
		code := fmt.Sprintf(`return await mcp.call("shell:remote","shell_exec",%s);`, args)
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "exec", "arguments": map[string]any{"code": code, "timeout_ms": 15000}}})
		reply := make(chan *httptest.ResponseRecorder, 1)
		go func() { reply <- callSecretMCP(t, s, string(body)) }()
		deadline := time.Now().Add(6 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("ready%d", rc))); err == nil {
				break
			}
			select {
			case res := <-reply:
				t.Fatalf("command did not start: HTTP %d, response length %d", res.Code, res.Body.Len())
			case <-time.After(20 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("no command marker")
			}
		}
		files, err := os.ReadDir(filepath.Join(dir, "spill"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, "spill", f.Name()))
			if err != nil || len(data) > 0 {
				t.Error("nonempty remote spool while running")
			}
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("go%d", rc)), nil, 0600); err != nil {
			t.Fatal(err)
		}
		res := <-reply
		check("MCP", res.Body.Bytes())
		var frame map[string]any
		_ = json.Unmarshal(res.Body.Bytes(), &frame)
		out := mapValue(mapValue(mapValue(frame["result"])["structuredContent"])["result"])
		if out["returncode"] != float64(rc) || out["stdout"] != "<output withheld>" || out["stderr"] != "<output withheld>" {
			t.Errorf("missing protected MCP result for exit %d", rc)
		}
		select {
		case id := <-receipts:
			unauthorized := httptest.NewRecorder()
			s.Handler().ServeHTTP(unauthorized, httptest.NewRequest("GET", "/mcp-relay/job/"+id, nil))
			if unauthorized.Code != http.StatusUnauthorized && unauthorized.Code != http.StatusForbidden {
				t.Error("unauthorized task read was accepted")
			}
			restored := New(s.cfg)
			current.Store(restored)
			opWait(t, "executor on restored server", func() bool {
				restored.mu.Lock()
				defer restored.mu.Unlock()
				return restored.agents["shell:remote"] != nil
			})
			req := httptest.NewRequest("GET", "/mcp-relay/job/"+id, nil)
			req.Header.Set("Authorization", "Bearer ctl")
			w := httptest.NewRecorder()
			restored.Handler().ServeHTTP(w, req)
			current.Store(s)
			restored.Close()
			check("restart", w.Body.Bytes())
			if w.Code != 200 || !strings.Contains(w.Body.String(), "output withheld") {
				t.Errorf("missing protected restart result HTTP %d", w.Code)
			}
		default:
			t.Fatal("missing remote result")
		}
	}
}
