package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

func TestOpaqueOriginalCommandSurvivesOnlyInSealedOffer(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{IdentityDir: dir, OutboxDir: filepath.Join(dir, "out")}
	s := New(cfg)
	rationale := []byte("fixture opaque body with original byte spacing\n\x00\xff")
	wire, _ := json.Marshal(map[string]any{"id": "local-receipt", "operation_id": strings.Repeat("a", 64), "durable_offer": true, "tool_name": operationwire.OriginalCommandTool, "original_command": rationale})
	var q hub.QueueJob
	if err := json.Unmarshal(wire, &q); err != nil {
		t.Fatal(err)
	}
	if err := s.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
	offer := filepath.Join(cfg.OutboxDir, ".handoff", q.ID+".json")
	s.Close()
	next := New(cfg)
	defer next.Close()
	ciphertext, err := os.ReadFile(offer)
	if err != nil || bytes.Contains(ciphertext, rationale) || bytes.Contains(ciphertext, []byte(base64.StdEncoding.EncodeToString(rationale))) {
		t.Fatal("opaque bytes escaped sealed pending offer")
	}
	restored, err := next.readOffer(offer, q.ID)
	if err != nil || !bytes.Equal(restored.OriginalCommand, rationale) {
		t.Fatal("original byte representation changed on recovery")
	}
	rebound := q
	rebound.OriginalCommand = []byte("different")
	if err := next.stageQueueOffer(rebound); err == nil {
		t.Fatal("changed original bytes accepted for the same operation")
	}
	if err := next.startPolledJob(context.Background(), restored); err == nil {
		t.Fatal("opaque saved bytes were treated as permission to execute")
	}
	oversize := q
	oversize.ID = "oversize-fixture-receipt"
	oversize.OriginalCommand = make([]byte, operationwire.OriginalCommandMaxBytes+1)
	if err := next.stageQueueOffer(oversize); err != errOfferTooLarge {
		t.Fatal("oversize original command was not refused")
	}
	unframed := q
	unframed.ID = "unframed-fixture-receipt"
	unframed.ToolName, unframed.Cmd = "shell_exec", "printf never-run"
	if err := next.stageQueueOffer(unframed); err == nil {
		t.Fatal("opaque command acquired legacy executable arguments")
	}
	q.ID = "legacy-receipt"
	q.ToolName, q.Cmd = "shell_exec", "printf harmless"
	q.OriginalCommand = nil
	raw, err := json.Marshal(q)
	if err != nil || bytes.Contains(raw, []byte("original_command")) {
		t.Fatal("legacy wire changed")
	}
	if err := next.stageQueueOffer(q); err != nil {
		t.Fatal(err)
	}
}
