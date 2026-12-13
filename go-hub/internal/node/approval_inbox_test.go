package node

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestInboxNodeUpgradeIsolation(t *testing.T) {
	t.Setenv(diagnosticsSocketEnv, "")
	type instance struct {
		dir, secret, ctl, base string
		stop                   func()
	}
	makeNode := func() *instance {
		n := &instance{dir: t.TempDir(), secret: rand.Text(), ctl: rand.Text()}
		profiles := map[string]any{}
		for id, mode := range map[string]string{"allowed": "unrestricted", "ask": "ask_before_write", "denied": "read_only"} {
			access := "full"
			if id == "denied" {
				access = "readonly"
			}
			profiles[id] = map[string]any{"id": id, "name": id, "access_mode": access, "approval_mode": mode, "allowed_targets": []string{"shell:fixture"}, "allowed_tools": []string{"shell_exec"}, "version": 1}
		}
		data, _ := json.Marshal(map[string]any{"profiles": profiles})
		if err := os.WriteFile(filepath.Join(n.dir, "access_profiles_state.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := func(n *instance, opt bool, previous string) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		n.base = "http://" + l.Addr().String()
		if previous != "" {
			_, port, _ := net.SplitHostPort(l.Addr().String())
			l.Close()
			cmd := exec.Command(previous)
			cmd.Dir = n.dir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + n.dir, "GPTADMIN_ROOT=" + n.dir, "GPTADMIN_CONFIG_DIR=" + n.dir, "GPTADMIN_HUB_PORT=" + port, "PUBLIC_ORIGIN=" + n.base, "SHELL_NAME=fixture", "SHELL_IDENTITY_DIR=" + filepath.Join(n.dir, "identity"), "SHELL_DEFAULT_HOME=" + n.dir, "CTL_TOKEN=" + n.ctl, "SHELL_TOKEN=" + rand.Text(), "OAUTH_CLIENT_SECRET=" + n.secret}
			cmd.Env = append(cmd.Env, "GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED=0", "SHELLMCP_SELF_REPAIR_DISABLE=1")
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			stopped := false
			n.stop = func() {
				if !stopped {
					stopped = true
					cmd.Process.Signal(os.Interrupt)
					if err := cmd.Wait(); err != nil {
						t.Error(err)
					}
				}
			}
			t.Cleanup(n.stop)
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
				conn, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
				if err == nil {
					conn.Close()
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatal("previous Node did not start")
		}
		t.Setenv("GPTADMIN_APPROVAL_INBOX", map[bool]string{true: "1", false: ""}[opt])
		cfg := hub.Config{ConfigDir: n.dir, OutputDir: filepath.Join(n.dir, "outputs"), CtlToken: n.ctl, ShellToken: rand.Text(), OAuthClientSecret: n.secret, ApprovalInbox: hub.FromEnv().ApprovalInbox, PublicOrigin: n.base, MCPResource: n.base, DefaultTimeout: 10 * time.Second}
		executor := shell.Config{Name: "fixture", IdentityDir: filepath.Join(n.dir, "identity"), MCPConfig: filepath.Join(n.dir, "empty.json"), DefaultHome: n.dir, DefaultCwd: n.dir, QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- Run(ctx, l, cfg, executor) }()
		stopped := false
		n.stop = func() {
			if !stopped {
				stopped = true
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
		}
		t.Cleanup(n.stop)
	}
	check := func(n *instance, opt bool) {
		post := func(path, token, body string) (int, string) {
			req, _ := http.NewRequest("POST", n.base+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			raw, _ := io.ReadAll(res.Body)
			return res.StatusCode, string(raw)
		}
		if opt {
			if code, _ := post("/admin/inbox/notifications", n.ctl, `{"op":"settings"}`); code != 403 {
				t.Fatalf("expected unavailable inbox, got %d", code)
			}
		}
		marker := filepath.Join(n.dir, "runs")
		before, _ := os.ReadFile(marker)
		for _, id := range []string{"allowed", "denied", "ask"} {
			now := time.Now().Unix()
			claims, _ := json.Marshal(map[string]any{"sub": id, "client_id": id, "profile_id": id, "iss": n.base, "aud": n.base, "resource": n.base, "scope": "gptadmin.read gptadmin.exec", "kid": "gptadmin-hs256-v1", "iat": now, "exp": now + 120})
			enc := base64.RawURLEncoding.EncodeToString
			raw := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc(claims)
			mac := hmac.New(sha256.New, []byte(n.secret))
			mac.Write([]byte(raw))
			status, body := post("/mcp-relay/call", raw+"."+enc(mac.Sum(nil)), `{"target":"shell:fixture","tool":"shell_exec","arguments":{"cmd":"printf x >> runs; printf isolated-result"}}`)
			if id == "allowed" && (status != 200 || !strings.Contains(body, "isolated-result")) || id == "denied" && status != 403 || id == "ask" && status != 428 {
				t.Fatalf("%s opt=%t: %d %.400s", id, opt, status, body)
			}
			after, _ := os.ReadFile(marker)
			if string(after) != string(before)+"x" {
				t.Fatalf("unexpected execution count for %s", id)
			}
			if _, err := os.Stat(filepath.Join(n.dir, "approval-push")); !os.IsNotExist(err) {
				t.Fatal("unexpected push initialization")
			}
			if id == "ask" {
				var a struct {
					ID string `json:"approval_id"`
				}
				if json.Unmarshal([]byte(body), &a) != nil || a.ID == "" {
					t.Fatal(body)
				}
				code, _ := post("/admin/api/approvals/"+a.ID, n.ctl, `{"action":"approve"}`)
				if opt && code != 403 || !opt && code != 200 {
					t.Fatalf("legacy status %d opt=%t", code, opt)
				}
			}
		}
	}
	a, b := makeNode(), makeNode()
	previous := os.Getenv("GPTADMIN_INBOX_PREVIOUS_NODE")
	start(a, false, previous)
	start(b, false, previous)
	check(a, false)
	check(b, false)
	a.stop()
	start(a, true, "")
	check(a, true)
	check(b, false)
	b.stop()
	start(b, false, "")
	check(b, false)
	check(a, true)
}

func TestApprovalInboxBrowsers(t *testing.T) {
	if os.Getenv("GPTADMIN_INBOX_E2E") != "1" {
		t.Skip("requires Playwright Chromium")
	}
	t.Setenv(diagnosticsSocketEnv, "")
	dir := t.TempDir()
	profile := `{"profiles":{"fixture":{"id":"fixture","name":"Synthetic writer","access_mode":"full","approval_mode":"ask_before_write","allowed_targets":["shell:fixture"],"allowed_tools":["shell_exec"],"version":1}}}`
	if err := os.WriteFile(filepath.Join(dir, "access_profiles_state.json"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	base := "http://localhost:" + port
	secret, password := rand.Text(), rand.Text()
	cfg := hub.Config{ConfigDir: dir, ShellToken: rand.Text(), OAuthClientSecret: secret, AdminPassword: password, ApprovalInbox: true, PublicOrigin: base, MCPResource: base, DefaultTimeout: 10 * time.Second}
	cfg.OutputDir = filepath.Join(dir, "outputs")
	cfg.Now = func() time.Time {
		if _, err := os.Stat(filepath.Join(dir, "advance-clock")); err == nil {
			return time.Now().Add(6 * time.Minute)
		}
		return time.Now()
	}
	executor := shell.Config{Name: "fixture", IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: filepath.Join(dir, "empty.json"), DefaultHome: dir, DefaultCwd: dir, QueueTimeout: 1, PollInterval: time.Second, HeartbeatInterval: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, listener, cfg, executor) }()
	cmd := exec.CommandContext(ctx, "python3", "../../../tests/e2e/approval_inbox.py", base, dir)
	cmd.Env = append(os.Environ(), "INBOX_SECRET="+secret, "INBOX_PASSWORD="+password)
	out, err := cmd.CombinedOutput()
	cancel()
	if e := <-done; e != nil {
		t.Error(e)
	}
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Log(string(out))
}
