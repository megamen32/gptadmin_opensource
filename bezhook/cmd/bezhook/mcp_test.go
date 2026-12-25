package main_test

// Black-box contract of `bezhook mcp`: the standalone publisher offers the
// same expose_service as Bez Hands, shares its links with the command line and
// never publishes to everyone unless the caller asked for exactly that.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher"
)

type mcpClient struct {
	t     *testing.T
	in    io.WriteCloser
	lines chan string
	cmd   *exec.Cmd
	next  int
}

// fleetEnv points a fresh home at this stand's gateway.
func (st *stand) fleetEnv(home string) []string {
	return []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BEZHOOK_TOKEN=" + st.token,
		"BEZHOOK_DOMAIN=" + domain, "BEZHOOK_ENDPOINTS=127.0.0.1:" + strconv.Itoa(st.bind)}
}

func startMCP(t *testing.T, env []string) *mcpClient {
	t.Helper()
	cmd := exec.Command(bin(t), "mcp")
	cmd.Env, cmd.Dir, cmd.Stderr = env, t.TempDir(), io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &mcpClient{t: t, in: in, lines: make(chan string, 64), cmd: cmd}
	go func() {
		scanner := bufio.NewScanner(out)
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			c.lines <- scanner.Text()
		}
		close(c.lines)
	}()
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return c
}

func (c *mcpClient) rpc(method string, params any) map[string]any {
	c.t.Helper()
	c.next++
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.next, "method": method, "params": params})
	if _, err := fmt.Fprintf(c.in, "%s\n", raw); err != nil {
		c.t.Fatal(err)
	}
	select {
	case line, ok := <-c.lines:
		var reply map[string]any
		if !ok || json.Unmarshal([]byte(line), &reply) != nil || reply["jsonrpc"] != "2.0" || reply["id"] != float64(c.next) {
			c.t.Fatalf("%s: stdout must carry one JSON-RPC reply per line, got %q", method, line)
		}
		return reply
	case <-time.After(60 * time.Second):
		c.t.Fatalf("%s: no reply", method)
		return nil
	}
}

// expose calls the tool and returns its structured result and error flag.
func (c *mcpClient) expose(args map[string]any) (map[string]any, bool) {
	c.t.Helper()
	result, _ := c.rpc("tools/call", map[string]any{"name": "expose_service", "arguments": args})["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		c.t.Fatalf("a tool result needs one text block: %v", result)
	}
	var text map[string]any
	if json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &text) != nil {
		c.t.Fatalf("text must repeat the structured result: %v", content)
	}
	failed, _ := result["isError"].(bool)
	return text, failed
}

func links(t *testing.T, env []string) string {
	t.Helper()
	cmd := exec.Command(bin(t), "list")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list: %v %s", err, out)
	}
	return string(out)
}

func TestMCPOffersTheSameToolAsBezHands(t *testing.T) {
	c := startMCP(t, []string{"HOME=" + t.TempDir()})
	init := c.rpc("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}})
	result := init["result"].(map[string]any)
	if result["protocolVersion"] != "2025-11-25" || result["serverInfo"].(map[string]any)["name"] != "bezhook" {
		t.Fatalf("initialize: %v", init)
	}
	fmt.Fprintln(c.in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	discovered := c.rpc("server/discover", map[string]any{})["result"].(map[string]any)
	if !strings.Contains(fmt.Sprint(discovered["supportedVersions"]), "2026-07-28") {
		t.Errorf("server/discover: %v", discovered)
	}
	tools := c.rpc("tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("want exactly one tool: %v", tools)
	}
	tool := tools[0].(map[string]any)
	hub := publisher.ToolDefinition()
	if tool["name"] != hub["name"] {
		t.Errorf("tool name %v, want %v", tool["name"], hub["name"])
	}
	inputs := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for name := range hub["inputSchema"].(map[string]any)["properties"].(map[string]any) {
		if _, ok := inputs[name]; !ok && name != "base_domain" {
			t.Errorf("the standalone tool lacks argument %s", name)
		}
	}
	if missing := c.rpc("nope", nil); missing["error"].(map[string]any)["code"] != float64(-32601) {
		t.Errorf("unknown method: %v", missing)
	}
}

func TestMCPPublishesListsAndRevokes(t *testing.T) {
	st, home := newStand(t), t.TempDir()
	env := st.fleetEnv(home)
	c := startMCP(t, env)
	created, failed := c.expose(map[string]any{"action": "create", "port": st.local, "name": "agent", "private": false})
	if failed || created["url"] != "https://agent."+domain+"/" || created["private"] != false {
		t.Fatalf("create: %v", created)
	}
	if status, body := st.served(t, "agent"); status != http.StatusOK || body != st.sentinel {
		t.Fatalf("the url was returned before it worked: HTTP %d %q", status, body)
	}
	id := created["id"].(string)
	if listed, _ := c.expose(map[string]any{"action": "list"}); !strings.Contains(fmt.Sprint(listed["exposures"]), id) {
		t.Errorf("list misses the link: %v", listed)
	}
	// A person sees what the agent opened, from another process.
	if out := links(t, env); !strings.Contains(out, id) || !strings.Contains(out, "https://agent."+domain+"/") {
		t.Errorf("bezhook list misses the agent's link: %s", out)
	}
	if revoked, failed := c.expose(map[string]any{"action": "revoke", "id": id}); failed || revoked["status"] != "revoked" {
		t.Fatalf("revoke: %v", revoked)
	}
	if !st.released(t, "agent") {
		t.Error("a revoked link still serves")
	}
	if out := links(t, env); strings.Contains(out, id) {
		t.Errorf("a revoked link is still listed: %s", out)
	}
}

func TestMCPNeverPublishesWithoutAnExplicitChoice(t *testing.T) {
	st := newStand(t)
	c := startMCP(t, st.fleetEnv(t.TempDir()))
	for name, args := range map[string]map[string]any{
		"private by default": {"action": "create", "port": st.local, "name": "quiet"},
		"private on request": {"action": "create", "port": st.local, "name": "quiet", "private": true},
	} {
		result, failed := c.expose(args)
		if message := fmt.Sprint(result["error"]); !failed || !strings.Contains(message, "private:false") {
			t.Errorf("%s: %v", name, result)
		}
	}
	for name, args := range map[string]map[string]any{
		"other machine":  {"action": "create", "target": "node-100", "port": st.local, "private": false},
		"foreign host":   {"action": "create", "host": "10.0.0.1", "port": st.local, "private": false},
		"no port":        {"action": "create", "private": false},
		"too long":       {"action": "create", "port": st.local, "private": false, "ttl_seconds": 90000},
		"bad name":       {"action": "create", "port": st.local, "private": false, "name": "Bad Name"},
		"unknown id":     {"action": "revoke", "id": "aaaaaaaaaaaa"},
		"path as id":     {"action": "revoke", "id": "../../.bezhook.toml"},
		"unknown action": {"action": "open"},
	} {
		if result, failed := c.expose(args); !failed || result["error"] == nil {
			t.Errorf("%s was accepted: %v", name, result)
		}
	}
	if listed, _ := c.expose(map[string]any{"action": "list"}); len(listed["exposures"].([]any)) != 0 {
		t.Errorf("a refused call left a link: %v", listed)
	}
	if _, body := st.served(t, "quiet"); body == st.sentinel {
		t.Error("a refused private link became public")
	}
}

func TestMCPLinksEndWithTheServerAndAtTheirExpiry(t *testing.T) {
	st, home := newStand(t), t.TempDir()
	env := st.fleetEnv(home)
	c := startMCP(t, env)
	if _, failed := c.expose(map[string]any{"action": "create", "port": st.local, "name": "brief", "private": false, "ttl_seconds": 3}); failed {
		t.Fatal("create")
	}
	if !st.released(t, "brief") {
		t.Error("an expired link still serves")
	}
	if _, failed := c.expose(map[string]any{"action": "create", "port": st.local, "name": "session", "private": false}); failed {
		t.Fatal("create")
	}
	_ = c.in.Close()
	if !st.released(t, "session") {
		t.Error("the link outlived its MCP server")
	}
	if out := links(t, env); strings.Contains(out, "session") {
		t.Errorf("a finished server left its link in the list: %s", out)
	}
}

func TestCommandLineLinkIsListedAndStoppedByID(t *testing.T) {
	st, home := newStand(t), t.TempDir()
	env := st.fleetEnv(home)
	p := launch(t, bin(t), []string{strconv.Itoa(st.local), "--sub", "typed"}, env)
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("not online: %s", p.out)
	}
	c := startMCP(t, env)
	listed, _ := c.expose(map[string]any{"action": "list"})
	rows := listed["exposures"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["url"] != "https://typed."+domain+"/" {
		t.Fatalf("the MCP server does not see the command's link: %v", listed)
	}
	id := rows[0].(map[string]any)["id"].(string)
	stop := exec.Command(bin(t), "stop", id)
	stop.Env = env
	if out, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	if code := p.waitExit(t, 20*time.Second); code != 0 {
		t.Errorf("a stopped link ends cleanly, got exit code %d: %s", code, p.out)
	}
	if !st.released(t, "typed") {
		t.Error("a stopped link still serves")
	}
	if err := exec.Command(bin(t), "stop", "aaaaaaaaaaaa").Run(); err == nil {
		t.Error("stopping an unknown link must fail")
	}
}

// fakeAdapter installs a stand-in for a provider binary that prints the lines
// the real one prints and then stays up until it is stopped.
func fakeAdapter(t *testing.T, home, name, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	dir := filepath.Join(home, ".bezhook", "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \"$@\" >> \"$HOME/"+name+".args\"\n"+script+"\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

const fakeCloudflared = `echo "2026-12-24T00:00:00Z INF |  https://calm-river-one.trycloudflare.com  |" >&2
echo "2026-12-24T00:00:01Z INF Registered tunnel connection connIndex=0" >&2`
const fakeNgrok = `echo '{"addr":"http://localhost:1","lvl":"info","msg":"started tunnel","name":"command_line","obj":"tunnels","url":"https://calm-river.ngrok-free.app"}'`

func TestTheAdapterIsASettingNotAnotherTool(t *testing.T) {
	for _, tc := range []struct{ adapter, script, url string }{
		{"cloudflared", fakeCloudflared, "https://calm-river-one.trycloudflare.com/"},
		{"ngrok", fakeNgrok, "https://calm-river.ngrok-free.app/"},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			home := t.TempDir()
			fakeAdapter(t, home, tc.adapter, tc.script)
			if err := os.WriteFile(filepath.Join(home, ".bezhook.toml"), []byte("backend = \""+tc.adapter+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "BEZHOOK_DNS=off"}
			c := startMCP(t, env)
			if result, failed := c.expose(map[string]any{"action": "create", "port": 3000}); !failed {
				t.Errorf("a private link silently became public: %v", result)
			}
			if _, err := os.Stat(filepath.Join(home, tc.adapter+".args")); err == nil {
				t.Error("the adapter was started for a refused link")
			}
			created, failed := c.expose(map[string]any{"action": "create", "port": 3000, "private": false})
			if failed || created["url"] != tc.url || created["adapter"] != tc.adapter {
				t.Fatalf("create: %v", created)
			}
			if out := links(t, env); !strings.Contains(out, tc.url) {
				t.Errorf("bezhook list: %s", out)
			}
			if _, failed := c.expose(map[string]any{"action": "revoke", "id": created["id"]}); failed {
				t.Error("revoke failed")
			}
		})
	}
}

func TestMissingAdapterIsExplained(t *testing.T) {
	c := startMCP(t, []string{"HOME=" + t.TempDir(), "PATH=/nonexistent", "BEZHOOK_BACKEND=cloudflared"})
	result, failed := c.expose(map[string]any{"action": "create", "port": 3000, "private": false})
	if message := fmt.Sprint(result["error"]); !failed || !strings.Contains(message, "install cloudflared") {
		t.Errorf("want an install hint: %v", result)
	}
}

func TestKilledServerLeavesNoTunnelBehind(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs the Linux parent-death signal")
	}
	home := t.TempDir()
	fakeAdapter(t, home, "cloudflared", "echo $$ > \"$HOME/pid\"\n"+fakeCloudflared)
	c := startMCP(t, []string{"HOME=" + home, "PATH=/usr/bin:/bin", "BEZHOOK_BACKEND=cloudflared", "BEZHOOK_DNS=off"})
	if result, failed := c.expose(map[string]any{"action": "create", "port": 3000, "private": false}); failed {
		t.Fatalf("create: %v", result)
	}
	raw, err := os.ReadFile(filepath.Join(home, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.cmd.Process.Kill()
	deadline := time.Now().Add(10 * time.Second)
	for {
		stat, err := os.ReadFile("/proc/" + strings.TrimSpace(string(raw)) + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the tunnel outlived its killed owner")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
