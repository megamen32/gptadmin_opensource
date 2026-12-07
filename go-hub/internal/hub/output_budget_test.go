package hub

import (
	"strings"
	"testing"
)

// One table over the AI-facing egress paths: an oversized text result is
// stored in full and comes back as a bm25-ranked preview with a handle.
func TestAIOutputBudgetRanksOversizedResults(t *testing.T) {
	s, r := codeModeFixture(t)
	defer s.Close()
	const code = "return 'head'.padEnd(6000)+'\\n'+'needle ошибка доступа ERROR'.padStart(5000).padEnd(6000)+'\\n'+'tail'.padEnd(6000);"
	for _, tc := range []struct {
		name     string
		readonly bool
	}{{"exec", false}, {"ro", true}} {
		out, status := s.callCodeModeToolMode(r, map[string]any{"code": code, "query": "needle", "max_output_bytes": 4096}, tc.readonly)
		result := mapValue(out["result"])
		if status != 200 || firstString(result, "source") == "" || result["ranked_by"] != "bm25" {
			t.Fatalf("%s: status %d result %v", tc.name, status, result)
		}
		chunks, _ := result["top_chunks"].([]overflowChunk)
		if len(chunks) == 0 || !strings.Contains(chunks[0].Text, "needle") {
			t.Fatalf("%s: top chunk is not the query hit: %v", tc.name, result["top_chunks"])
		}
	}
	small, err := s.aiOutputBudget(r, map[string]any{"ok": true}, 4096, "", "small")
	if err != nil || mapValue(small)["ok"] != true {
		t.Fatalf("small values stay inline: %v %v", small, err)
	}
}
