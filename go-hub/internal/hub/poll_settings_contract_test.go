package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPollSettingsLegacyAndValidation(t *testing.T) {
	for _, tc := range []struct {
		legacy string
		want   int
	}{{"", 55}, {"70", 70}, {"20", 20}} {
		t.Run(tc.legacy, func(t *testing.T) {
			t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", tc.legacy)
			t.Setenv("GPTADMIN_ROOT", t.TempDir())
			t.Setenv("GPTADMIN_CONFIG_DIR", t.TempDir())
			cfg := FromEnv()
			cfg.ConfigDir = t.TempDir()
			cfg.CtlToken = "fixture-control"
			s := New(cfg)
			defer s.Close()
			r := httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil)
			r.Header.Set("Authorization", "Bearer fixture-control")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			var body struct {
				Settings map[string]any `json:"settings"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got := intFromAny(body.Settings["shell_queue_long_poll_seconds"]); w.Code != 200 || got != tc.want {
				t.Fatalf("status=%d setting=%d want=%d", w.Code, got, tc.want)
			}
		})
	}
	for _, raw := range []string{"bad", "-1", "121", "1.5"} {
		t.Run("invalid-"+raw, func(t *testing.T) {
			t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", raw)
			t.Setenv("GPTADMIN_ROOT", t.TempDir())
			t.Setenv("GPTADMIN_CONFIG_DIR", t.TempDir())
			cfg := FromEnv()
			cfg.ConfigDir = t.TempDir()
			s := New(cfg)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ServeContext(context.Background(), listener); err == nil {
				t.Fatal("invalid legacy setting accepted")
			}
		})
	}
}

func TestPollSettingRejectsFractionalValues(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-control"})
	defer s.Close()
	for _, value := range []string{"70.5", `"70"`, "4", "121", "null"} {
		req := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"shell_queue_long_poll_seconds":`+value+`}`))
		req.Header.Set("Authorization", "Bearer fixture-control")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("value %s accepted: status=%d", value, w.Code)
		}
	}
}

func TestPollExplicitLegacyCeilingIsAdvertised(t *testing.T) {
	t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", "20")
	t.Setenv("GPTADMIN_ROOT", t.TempDir())
	t.Setenv("GPTADMIN_CONFIG_DIR", t.TempDir())
	cfg := FromEnv()
	cfg.CtlToken = "fixture-control"
	cfg.ShellToken = "fixture-shell"
	s := New(cfg)
	defer s.Close()
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Name: "fixture", Kind: "virtual_shell", Status: "online", Transport: "long_poll", LastSeen: nowFloat(), Meta: map[string]any{"approved": true}}
	set := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"shell_queue_long_poll_seconds":70}`))
	set.Header.Set("Authorization", "Bearer fixture-control")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, set)
	if w.Code != http.StatusOK {
		t.Fatalf("settings status=%d", w.Code)
	}
	shellReq := httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil)
	shellReq.Header.Set("Authorization", "Bearer fixture-control")
	shellSettings := httptest.NewRecorder()
	s.Handler().ServeHTTP(shellSettings, shellReq)
	if !strings.Contains(shellSettings.Body.String(), `MCP_RELAY_POLL_MAX_TIMEOUT`) {
		t.Fatal("operator cannot discover legacy ceiling from settings schema")
	}
	if !strings.Contains(shellSettings.Body.String(), `"shell_queue_long_poll_effective_seconds":20`) {
		t.Fatal("operator cannot see effective poll ceiling")
	}
	r := httptest.NewRequest(http.MethodGet, "/queue/fixture?timeout=1", nil)
	r.Header.Set("Authorization", "Bearer fixture-shell")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var body struct {
		Runtime map[string]any `json:"runtime_settings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got := intFromAny(body.Runtime["queue_long_poll_seconds"]); w.Code != 200 || got != 20 {
		t.Fatalf("status=%d effective=%d body=%s", w.Code, got, w.Body.String())
	}
}

func TestPollPersistedSettingSurvivesLegacyCeiling(t *testing.T) {
	t.Setenv("GPTADMIN_ROOT", t.TempDir())
	t.Setenv("GPTADMIN_CONFIG_DIR", t.TempDir())
	t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", "")
	cfg := FromEnv()
	cfg.CtlToken = "fixture-control"
	s := New(cfg)
	req := httptest.NewRequest(http.MethodPut, "/admin/api/settings", strings.NewReader(`{"shell_queue_long_poll_seconds":70}`))
	req.Header.Set("Authorization", "Bearer fixture-control")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("settings status=%d", w.Code)
	}
	s.Close()
	t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", "20")
	cfg = FromEnv()
	cfg.CtlToken = "fixture-control"
	s = New(cfg)
	defer s.Close()
	req = httptest.NewRequest(http.MethodGet, "/admin/api/settings", nil)
	req.Header.Set("Authorization", "Bearer fixture-control")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	var body struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got := intFromAny(body.Settings["shell_queue_long_poll_seconds"]); got != 70 {
		t.Fatalf("persisted setting overwritten: %d", got)
	}
}

// Exercises the real settings and queue HTTP endpoints with an approved fixture.
func TestPollSettingAboveDefaultDoesNotClamp(t *testing.T) {
	t.Setenv("MCP_RELAY_POLL_MAX_TIMEOUT", "")
	t.Setenv("GPTADMIN_ROOT", t.TempDir())
	t.Setenv("GPTADMIN_CONFIG_DIR", t.TempDir())
	cfg := FromEnv()
	cfg.ConfigDir = t.TempDir()
	cfg.CtlToken = "fixture-control"
	cfg.ShellToken = "fixture-shell"
	s := New(cfg)
	defer s.Close()
	s.agents["shell:fixture"] = &Agent{AgentID: "shell:fixture", Name: "fixture", Kind: "virtual_shell", Status: "online", Transport: "long_poll", LastSeen: nowFloat(), Meta: map[string]any{"approved": true}}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	req, _ := http.NewRequest(http.MethodPut, h.URL+"/admin/api/settings", strings.NewReader(`{"shell_queue_long_poll_seconds":70}`))
	req.Header.Set("Authorization", "Bearer fixture-control")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings: %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 58*time.Second)
	defer cancel()
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, h.URL+"/queue/fixture?timeout=70", nil)
	req.Header.Set("Authorization", "Bearer fixture-shell")
	start := time.Now()
	resp, err = http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("poll returned after %v; expected to remain open beyond 55s", time.Since(start))
	}
	if ctx.Err() == nil {
		t.Fatalf("poll failed before deadline: %v", err)
	}
}
