package hub

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A machine's publish slot chooses who carries its links. Whatever it chooses,
// expose_service keeps one schema, and sign-in, expiry and revocation stay with
// BezHook: the provider's tunnel ends at a Hub listener, never at the service.

const adapterHost = "calm-river-one.trycloudflare.com"

// adapterFixture is a Hub with one local machine and a stand-in cloudflared. It
// prints what the real one prints and records where it was told to forward.
func adapterFixture(t *testing.T, slots map[string]any) (*Server, int, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	bin := t.TempDir()
	record := filepath.Join(bin, "forward")
	script := "#!/bin/sh\necho \"$$ $*\" > " + record + "\necho 'INF |  https://" + adapterHost + "  |' >&2\necho 'INF Registered tunnel connection' >&2\nexec sleep 300\n"
	if err := os.WriteFile(filepath.Join(bin, "cloudflared"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("HOME", bin)
	t.Setenv("BEZHOOK_DNS", "off")
	_, _, port := exposeFixture(t)
	s := New(Config{ConfigDir: t.TempDir(), AdminPassword: "fixture"})
	t.Cleanup(func() { _ = s.Close() })
	s.mu.Lock()
	s.localExecutors = map[string]map[string]string{"shell:n1": {"server_id": "n1"}}
	s.mu.Unlock()
	if _, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"preferred_slots": slots}}); status != http.StatusOK {
		t.Fatalf("settings status %d", status)
	}
	return s, port, record
}

// tunnel speaks to the Hub the way the provider does: over loopback, with the
// public hostname in Host.
func tunnel(t *testing.T, record, path string, cookies ...*http.Cookie) (int, http.Header, string) {
	t.Helper()
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`--url (http://127\.0\.0\.1:[0-9]+)`).FindSubmatch(raw)
	if match == nil {
		t.Fatalf("the provider must forward to a loopback Hub port: %s", raw)
	}
	req, _ := http.NewRequest(http.MethodGet, string(match[1])+path, nil)
	req.Host = adapterHost
	for _, c := range cookies {
		req.AddCookie(c)
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

func exposeOn(s *Server, args map[string]any) (map[string]any, int) {
	return s.exposeForRequest(httptest.NewRequest("POST", "https://hub.test/mcp", nil), args)
}

func TestPublishSlotKeepsVisitorSignInOnAnotherProvider(t *testing.T) {
	s, port, record := adapterFixture(t, map[string]any{"shell:n1": map[string]any{"publish": "cloudflared"}})
	out, status := exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port})
	if status != http.StatusOK || out["url"] != "https://"+adapterHost+"/" || out["adapter"] != "cloudflared" || out["private"] != true {
		t.Fatalf("create: %d %v", status, out)
	}
	code, header, _ := tunnel(t, record, "/app?x=1")
	if code != http.StatusFound || !strings.HasPrefix(header.Get("Location"), "https://hub.test"+exposeAuthPath+"?id=") {
		t.Fatalf("a private link let an anonymous visitor through: %d %v", code, header)
	}
	auth := httptest.NewRequest("GET", header.Get("Location"), nil)
	form := url.Values{"password": {"fixture"}, "next": {auth.URL.RequestURI()}}
	post := httptest.NewRequest(http.MethodPost, "https://hub.test/admin/login", strings.NewReader(form.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pw := httptest.NewRecorder()
	s.adminLogin(pw, post)
	auth.AddCookie(pw.Result().Cookies()[0])
	aw := httptest.NewRecorder()
	s.exposeAuthHTTP(aw, auth)
	login, err := url.Parse(aw.Header().Get("Location"))
	if err != nil || login.Host != adapterHost {
		t.Fatalf("sign-in must return to the provider's address: %q", aw.Header().Get("Location"))
	}
	code, header, _ = tunnel(t, record, login.RequestURI())
	session := (&http.Response{Header: header}).Cookies()
	if code != http.StatusFound || len(session) != 1 {
		t.Fatalf("sign-in: %d %v", code, header)
	}
	if code, header, body := tunnel(t, record, "/app?x=1", session[0], &http.Cookie{Name: adminSessionCookieName, Value: "leak"}); code != 200 || body != "backend /app?x=1" || header.Get("X-Seen-Cookie") != "" {
		t.Fatalf("signed-in visitor: %d %q cookies %q", code, body, header.Get("X-Seen-Cookie"))
	}

	raw, _ := os.ReadFile(record)
	pid := strings.Fields(string(raw))[0]
	if _, status := exposeOn(s, map[string]any{"action": "revoke", "id": out["id"]}); status != http.StatusOK {
		t.Fatal("revoke")
	}
	if code, _, body := tunnel(t, record, "/app", session[0]); code == http.StatusOK {
		t.Errorf("a revoked link still serves: %q", body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		stat, err := os.ReadFile("/proc/" + pid + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the provider process outlived its link")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPublishSlotPublicLinkExpiryAndRestart(t *testing.T) {
	s, port, record := adapterFixture(t, map[string]any{"defaults": map[string]any{"publish": "cloudflared"}})
	if _, status := exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port, "private": false, "ttl_seconds": 2}); status != http.StatusOK {
		t.Fatal("create")
	}
	if code, _, body := tunnel(t, record, "/p"); code != 200 || body != "backend /p" {
		t.Fatalf("public link: %d %q", code, body)
	}
	time.Sleep(2500 * time.Millisecond)
	if code, _, _ := tunnel(t, record, "/p"); code == http.StatusOK {
		t.Error("an expired link still serves")
	}
	// A provider's free address dies with the process, so a restarted Hub must
	// not list a link that nobody can open.
	if _, status := exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port, "private": false}); status != http.StatusOK {
		t.Fatal("create")
	}
	path := s.exposures.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := tunnel(t, record, "/p"); code == http.StatusOK {
		t.Error("the link outlived its Hub")
	}
	again := New(Config{ConfigDir: filepath.Dir(path)})
	defer again.Close()
	if out, status := exposeOn(again, map[string]any{"action": "list"}); status != http.StatusOK || len(out["exposures"].([]map[string]any)) != 0 {
		t.Errorf("a restarted Hub lists a dead link: %d %v", status, out)
	}
}

func TestPublishSlotChoices(t *testing.T) {
	s, port, record := adapterFixture(t, map[string]any{"defaults": map[string]any{"publish": "cloudflared"}, "shell:n1": map[string]any{"publish": "bezhook"}})
	out, status := exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port})
	if status != http.StatusOK || !strings.HasSuffix(out["url"].(string), ".x.test/") || out["adapter"] != nil {
		t.Errorf("the machine's own choice must win: %d %v", status, out)
	}
	if _, err := os.Stat(record); err == nil {
		t.Error("the default provider ran against the machine's choice")
	}
	set := func(value string) int {
		_, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"preferred_slots": map[string]any{"shell:n1": map[string]any{"publish": value}}}})
		return status
	}
	if status := set("someone-elses-tunnel"); status == http.StatusOK {
		t.Error("an unknown provider was accepted")
	}
	if status := set("disabled"); status != http.StatusOK {
		t.Fatalf("disabled: %d", status)
	}
	if out, status := exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port}); status != http.StatusForbidden || !strings.Contains(firstString(out, "error"), "publish") {
		t.Errorf("a machine without publishing accepted a link: %d %v", status, out)
	}
	if status := set("ngrok"); status != http.StatusOK {
		t.Fatalf("ngrok: %d", status)
	}
	out, status = exposeOn(s, map[string]any{"action": "create", "target": "n1", "port": port, "private": false})
	if status < 400 || !strings.Contains(compactJSON(out), "install ngrok") {
		t.Errorf("a missing provider must be explained, not replaced: %d %v", status, out)
	}
	if out, _ := exposeOn(s, map[string]any{"action": "list"}); strings.Contains(compactJSON(out), "ngrok") {
		t.Errorf("a failed link is listed: %v", out)
	}
}

func TestPublishSlotIsDiscoverable(t *testing.T) {
	s, _ := toolSwitchHub(t, "admin")
	s.mu.Lock()
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Kind: "virtual_shell", Status: "online", Meta: map[string]any{"approved": true}}
	s.mu.Unlock()
	token := toolSwitchToken(t, s, "admin")
	slots := func() string { return toolSwitchCall(t, s, token, "discover", map[string]any{"query": "slots"}) }
	if got := slots(); !strings.Contains(got, `"publish"`) || !strings.Contains(got, "expose_service") || !strings.Contains(got, "bezhook") {
		t.Errorf("publish slot is missing: %s", got)
	}
	setToolSwitch(t, s, token, "admin", false)
	if got := slots(); strings.Contains(got, "expose_service") {
		t.Errorf("the slot offers a tool that is turned off: %s", got)
	}
}
