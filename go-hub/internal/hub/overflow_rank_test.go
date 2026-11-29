package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCodeModeOverflowRank(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	const code = "return 'head доступ'.padEnd(3900)+'\\n'+'Не удалось создать задачу из-за ошибки доступа ERROR'.padStart(3850).padEnd(3900)+'\\n'+'tail'.padEnd(3900);"
	for _, tc := range []struct{ key, q, by string }{
		{"query", "ошибка доступа", "bm25"}, {"query", "ошибками", "bm25"}, {"context", "ошибками", "bm25"},
		{"query", "", "fallback"}, {"query", `"a" OR NEAR(`, "fallback"},
	} {
		args := map[string]any{"code": code, "max_output_bytes": 4096, tc.key: tc.q}
		if tc.key == "query" {
			args["context"] = "head"
		}
		out, status := codeModeRun(t, s, r, args)
		result := mapValue(out["result"])
		if status != 200 || result["ranked_by"] != tc.by {
			t.Fatalf("%q: status=%d ranked_by=%v saved=%v", tc.q, status, result["ranked_by"], result["saved"])
		}
		raw, err := json.Marshal(result["top_chunks"])
		if err != nil || len(raw) > 4096*6/10 {
			t.Fatal("preview budget", len(raw), err)
		}
		var hits []struct {
			ID   int `json:"chunk_id"`
			Text string
		}
		if err = json.Unmarshal(raw, &hits); err != nil || len(hits) == 0 {
			t.Fatal(string(raw), err)
		}
		if tc.by == "bm25" && (hits[0].ID != 2 || !strings.Contains(hits[0].Text, "ошибки")) {
			t.Fatal(hits)
		}
		if tc.q == "ошибка доступа" && (len(hits) != 2 || hits[1].ID != 1) {
			t.Fatal("expected both matches in relevance order", hits)
		}
		if tc.by == "fallback" && (len(hits) != 3 || hits[0].ID != 1 || hits[1].ID != 3 || !strings.Contains(hits[2].Text, "ERROR")) {
			t.Fatal(hits)
		}
	}
	_, status := s.callHubTool("settings_set", map[string]any{"settings": map[string]any{"overflow_ranked_chunks": false}})
	if status != 200 {
		t.Fatal(status)
	}
	out, status := codeModeRun(t, s, r, map[string]any{"code": code, "max_output_bytes": 4096, "query": "ошибка"})
	result := mapValue(out["result"])
	if status != 200 || result["saved"] != true || result["ranked_by"] != nil || result["top_chunks"] != nil {
		t.Fatal(result)
	}
}

func TestCodeModeOverflowRankScopeAndIsolation(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	store, err := s.contentStoreForExec()
	if err != nil {
		t.Fatal(err)
	}
	store.limits.MaxSourceBytes = 3 << 20
	out, status := codeModeRun(t, s, r, map[string]any{"code": "return 'x'.repeat(2097152)+' afterboundary';", "query": "afterboundary", "max_output_bytes": 4096})
	result := mapValue(out["result"])
	if status != 200 || result["ranked_scope"] != "first_2097152_bytes" || result["ranked_by"] != "fallback" {
		t.Fatalf("status %d, scope %v, ranking %v", status, result["ranked_scope"], result["ranked_by"])
	}
	meta, err := store.Source(operationPrincipal(r), firstString(result, "source"))
	if err != nil {
		t.Fatal(err)
	}
	tail, err := store.Read(operationPrincipal(r), meta.ID, meta.Chunks, 0, 0, true)
	if err != nil || !strings.HasSuffix(tail, " afterboundary") {
		t.Fatal("full tail unavailable", err)
	}
	for _, q := range []string{"", "x"} {
		hits, _, err := store.overflowChunks("different-principal", meta, q)
		if err != nil || len(hits) != 0 {
			t.Fatal("principal isolation", len(hits), err)
		}
	}
}
