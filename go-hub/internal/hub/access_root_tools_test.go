package hub

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestRootToolsSelectionAndClone(t *testing.T) {
	entries := []string{"hub/discover", "mcp:shell:host:child/*"}
	p := AccessProfile{ID: "p", Version: 1, AccessMode: "full", RootTools: &entries}
	p, err := normalizeAccessProfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !rootToolSelected(p, "hub", "discover") || !rootToolSelected(p, "mcp:shell:host:child", "future") || rootToolSelected(p, "mcp:shell:host:other", "future") || rootToolSelected(p, "hub", "other") {
		t.Fatal("incorrect scoped selection")
	}
	q := cloneAccessProfile(p)
	(*q.RootTools)[0] = "hub/other"
	if (*p.RootTools)[0] != "hub/discover" {
		t.Fatal("selection was not cloned")
	}
	p.RootTools = nil
	if rootToolSelected(p, "hub", "discover") {
		t.Fatal("nil is not explicit selection")
	}
	for _, entry := range []string{"*/*", "hub/", "hub/a/b", "mcp:shell::child/*", "shell:host*/x", "hub/foo*"} {
		p.RootTools = &[]string{entry}
		if _, err := normalizeAccessProfile(p); err == nil {
			t.Fatalf("accepted invalid %q", entry)
		}
	}
}

func TestRootToolsTreeOfflineCache(t *testing.T) {
	s, child := childSchemaFixture(t, t.TempDir())
	s.mu.Lock()
	s.agents["shell:fixture"].Status = "offline"
	s.mu.Unlock()
	cache := s.childSearchCache()
	fingerprint := childSearchFingerprint(s, child)
	cache.mu.Lock()
	cache.entries["fixture"] = &childSearchSchemaEntry{childID: child.AgentID, fingerprint: fingerprint, loadedAt: time.Now(), tools: []map[string]any{{"name": "cached_tool", "description": "must not leak", "secret": "must not leak"}}}
	cache.entries["previous"] = &childSearchSchemaEntry{childID: child.AgentID, fingerprint: "previous", loadedAt: time.Now(), tools: []map[string]any{{"name": "obsolete_tool"}}}
	cache.mu.Unlock()
	w := httptest.NewRecorder()
	s.writeAccessToolTree(w, httptest.NewRequest("GET", "/", nil))
	var result struct {
		Sources []struct {
			Target      string           `json:"target"`
			Status      string           `json:"status"`
			CacheStatus string           `json:"cache_status"`
			Tools       []map[string]any `json:"tools"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, source := range result.Sources {
		if source.Target == child.AgentID {
			if source.Status != "offline" || source.CacheStatus != "last_known" || !reflect.DeepEqual(source.Tools, []map[string]any{{"name": "cached_tool"}}) {
				t.Fatalf("offline cache: %+v", source)
			}
			return
		}
	}
	t.Fatal("offline source missing")
}

func TestRootToolsOwnerRoundTrip(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-owner", PublicOrigin: "https://hub.example"})
	defer s.Close()
	profile := map[string]any{"access_mode": "full", "allowed_targets": []string{"hub"}, "allowed_tools": []string{"discover"}, "root_tools": []string{"hub/discover", "mcp:shell:host:child/*"}}
	created, status := accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "create", "id": "root", "profile": profile})
	if status != 200 || !reflect.DeepEqual(created["root_tools"], []any{"hub/discover", "mcp:shell:host:child/*"}) {
		t.Fatalf("create: %d %v", status, created)
	}
	profile["root_tools"] = []string{}
	updated, status := accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "update", "id": "root", "etag": created["etag"], "profile": profile})
	if status != 200 || !reflect.DeepEqual(updated["root_tools"], []any{}) {
		t.Fatalf("empty: %d %v", status, updated)
	}
	_, status = accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "update", "id": "root", "etag": created["etag"], "profile": profile})
	if status != 412 {
		t.Fatalf("stale update: %d", status)
	}
	delete(profile, "root_tools")
	retained, status := accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "update", "id": "root", "etag": updated["etag"], "profile": profile})
	if status != 200 || !reflect.DeepEqual(retained["root_tools"], []any{}) {
		t.Fatalf("omitted root_tools changed selection: %d %v", status, retained)
	}
	profile["root_tools"] = nil
	inherited, status := accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "update", "id": "root", "etag": retained["etag"], "profile": profile})
	if status != 200 {
		t.Fatalf("null: %d %v", status, inherited)
	}
	if _, exists := inherited["root_tools"]; exists {
		t.Fatal("null did not restore inheritance")
	}
	_, status = accessToolTest(t, s, "wrong", "access_profiles", map[string]any{"action": "get", "id": "root"})
	if status == 200 {
		t.Fatal("unauthorized read")
	}
}

func TestRootToolsOwnerTree(t *testing.T) {
	s := New(Config{ConfigDir: t.TempDir(), CtlToken: "fixture-owner"})
	defer s.Close()
	tree, status := accessToolTest(t, s, "fixture-owner", "access_profiles", map[string]any{"action": "tool_tree"})
	if status != 200 {
		t.Fatalf("tree: %d %v", status, tree)
	}
	sources, ok := tree["sources"].([]any)
	if !ok || len(sources) == 0 || sources[0].(map[string]any)["target"] != "hub" {
		t.Fatalf("missing Hub: %v", tree)
	}
	if defaults, ok := tree["default_root_tools"].([]any); !ok || len(defaults) != 10 {
		t.Fatalf("missing curated defaults: %v", tree)
	}
	_, status = accessToolTest(t, s, "wrong", "access_profiles", map[string]any{"action": "tool_tree"})
	if status == 200 {
		t.Fatal("unauthorized tree")
	}
}
