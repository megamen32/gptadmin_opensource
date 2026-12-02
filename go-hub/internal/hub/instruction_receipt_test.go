package hub

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"
)

func TestInstructionSessionReceiptsEnabledByDefault(t *testing.T) {
	t.Setenv("GPTADMIN_INSTRUCTION_SESSION_RECEIPTS", "")
	if !FromEnv().InstructionSessionReceipts {
		t.Fatal("instruction session receipts must be enabled by default to avoid re-sending profile instructions")
	}
}

func TestInstructionReceiptSuppressesRepeatAndTokenEcho(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	first := instructionDiscovery(t, s, r)
	if first["instructions"] == nil || firstString(first, "instructions_status") != "delivered" {
		t.Fatal("first delivery must carry the instructions and delivery state")
	}
	again := mapValue(s.appsSDKCallForRequest(r, "search", map[string]any{"query": "status"}))
	if again["instructions"] != nil || again["context"] != nil || firstString(again, "instructions_status") != "current" {
		t.Fatalf("instructions repeated or delivery state disappeared for a connection that already received them: %v", again)
	}
	out := mapValue(s.appsSDKCallForRequest(r, "exec", map[string]any{"code": "return {answer:42};"}))
	if out["executed"] == false || out["error"] != nil {
		t.Fatalf("exec without a context token was refused after delivery: %v", out)
	}
}

func TestInstructionReceiptFromRefusalAllowsRetryWithoutToken(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	blocked := mapValue(s.appsSDKCallForRequest(r, "exec", map[string]any{"code": "return {answer:42};"}))
	if blocked["executed"] != false || blocked["instructions"] == nil {
		t.Fatalf("first exec must be refused with the instructions: %v", blocked)
	}
	out := mapValue(s.appsSDKCallForRequest(r, "exec", map[string]any{"code": "return {answer:42};"}))
	if out["executed"] == false || out["error"] != nil {
		t.Fatalf("retry without a token was refused: %v", out)
	}
}

func TestInstructionReceiptProtocolDeliveryCounts(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	if s.validInstructionContext(r) {
		t.Fatal("no delivery yet")
	}
	s.protocolResourceRead(r, startupInstructionsResourceURI)
	if !s.validInstructionContext(r) {
		t.Fatal("resource delivery was not recorded")
	}
}

func TestInstructionReceiptIsPerCredential(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	s.protocolResourceRead(r, startupInstructionsResourceURI)
	other := httptest.NewRequest("POST", "/mcp", nil)
	other.Header.Set("Authorization", "Bearer someone-else")
	if s.hasInstructionReceipt(other) {
		t.Fatal("receipt leaked to another credential")
	}
	anonymous := httptest.NewRequest("POST", "/mcp", nil)
	s.protocolResourceRead(anonymous, startupInstructionsResourceURI)
	if s.hasInstructionReceipt(anonymous) {
		t.Fatal("unauthenticated callers must never hold a receipt")
	}
}

func TestInstructionReceiptInvalidatedByChangedDocument(t *testing.T) {
	s, r, path := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	s.protocolResourceRead(r, startupInstructionsResourceURI)
	if !s.hasInstructionReceipt(r) {
		t.Fatal("receipt missing")
	}
	if err := os.WriteFile(path, []byte("Fixture instructions version two."), 0600); err != nil {
		t.Fatal(err)
	}
	if s.hasInstructionReceipt(r) {
		t.Fatal("receipt survived a change of the instruction document")
	}
}

func TestInstructionReceiptDisabledKeepsPerCallReceipts(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = false
	s.protocolResourceRead(r, startupInstructionsResourceURI)
	if s.hasInstructionReceipt(r) {
		t.Fatal("receipts must be off when the setting is off")
	}
}

func TestInstructionReceiptSurvivesTokenRefreshAndRestart(t *testing.T) {
	s, r, _ := instructionFixture(t)
	s.cfg.InstructionSessionReceipts = true
	claims := map[string]any{"sub": "stable-client"}
	r = r.WithContext(context.WithValue(r.Context(), authClaimsContextKey{}, claims))
	s.protocolResourceRead(r, startupInstructionsResourceURI)
	refreshed := r.Clone(r.Context())
	refreshed.Header.Set("Authorization", "Bearer refreshed-token")
	if !s.hasInstructionReceipt(refreshed) {
		t.Fatal("receipt did not follow stable authenticated principal")
	}
	restarted := New(s.cfg)
	restarted.cfg.InstructionSessionReceipts = true
	if !restarted.hasInstructionReceipt(refreshed) {
		t.Fatal("receipt was lost after hub restart")
	}
}
