package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func machineDisplayRequest(h *Server, token string, body map[string]any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/admin/api/machine-display", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, req)
	return w
}

func TestAdminMachineDisplayAliasAndConfirmedAssociationSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{CtlToken: "compact-admin", ConfigDir: dir, RegistryStateFile: dir + "/registry.json"}
	h := New(cfg)
	h.mu.Lock()
	seedMachineAgent(h, "shell:remote-a", "instance-a", "fp-a", nowFloat(), true)
	seedMachineAgent(h, "shell:remote-b", "instance-b", "fp-b", nowFloat(), true)
	seedMachineAgent(h, "shell:clone", "instance-c", "fp-c", nowFloat(), true)
	seedMachineAgent(h, "shell:unproven", "", "", nowFloat(), false)
	h.mu.Unlock()
	view := adminMachinesHTTP(t, h)
	a := firstString(machineByTarget(t, view, "shell:remote-a"), "machine_id")
	b := firstString(machineByTarget(t, view, "shell:remote-b"), "machine_id")
	unknown := firstString(machineByTarget(t, view, "shell:unproven"), "machine_id")
	values := map[string]any{"action": "associate", "machine_id": a, "peer_machine_id": b, "revision": 0, "confirmed": true}
	if w := machineDisplayRequest(h, "not-admin", values); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
		t.Fatalf("no administrator boundary on machine preferences: %d", w.Code)
	}
	values["peer_machine_id"] = unknown
	if w := machineDisplayRequest(h, "compact-admin", values); w.Code != http.StatusBadRequest {
		t.Fatalf("unproven target should be rejected: %d %s", w.Code, w.Body)
	}
	values["peer_machine_id"] = b
	values["confirmed"] = false
	if w := machineDisplayRequest(h, "compact-admin", values); w.Code != http.StatusBadRequest {
		t.Fatalf("association must be an explicit owner action: %d %s", w.Code, w.Body)
	}
	values["confirmed"] = true
	if w := machineDisplayRequest(h, "compact-admin", values); w.Code != http.StatusOK {
		t.Fatalf("owner-confirmed association failed: %d %s", w.Code, w.Body)
	}
	alias := map[string]any{"action": "rename", "machine_id": a, "alias": "Mac M1", "revision": 0}
	if w := machineDisplayRequest(h, "compact-admin", alias); w.Code != http.StatusConflict {
		t.Fatalf("stale preferences mutation must be rejected: %d", w.Code)
	}
	alias["revision"] = 1
	if w := machineDisplayRequest(h, "compact-admin", alias); w.Code != http.StatusOK {
		t.Fatalf("alias write failed: %d %s", w.Code, w.Body)
	}
	h.mu.Lock()
	h.agents["shell:remote-a"].Meta["hostname"] = "renamed.local"
	if err := h.saveRegistryStateLocked(); err != nil {
		h.mu.Unlock()
		t.Fatal(err)
	}
	h.mu.Unlock()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = New(cfg)
	defer h.Close()
	view = adminMachinesHTTP(t, h)
	ra, rb, rc := machineByTarget(t, view, "shell:remote-a"), machineByTarget(t, view, "shell:remote-b"), machineByTarget(t, view, "shell:clone")
	if g := firstString(ra, "physical_machine_id"); g == "" || rb["physical_machine_id"] != g || rc["physical_machine_id"] == g {
		t.Fatalf("explicit remote group lost or unrelated clone absorbed: %v %v %v", ra, rb, rc)
	}
	if ra["display_alias"] != "Mac M1" || rb["display_alias"] != "Mac M1" || ra["hostname"] != "renamed.local" || ra["machine_id"] != a || rb["machine_id"] != b {
		t.Fatal("display alias must survive rename/reload without changing canonical pin")
	}
}
