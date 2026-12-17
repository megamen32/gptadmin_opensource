package hub

import "strings"

func (b *codeModeBridge) recordValidation(target, tool string, issue *mcpArgumentError, input any) {
	// The caller has passed action authorization. Never fetch a remote catalog
	// or include supplied arguments in a diagnostic.
	definition := map[string]any{"inputSchema": input}
	if target == "hub" {
		for _, row := range b.server.hubTools() {
			if firstString(row, "name") == tool {
				definition = row
				break
			}
		}
	}
	if signature := codeModeTypeScriptSignature(target, tool, definition); len(signature) <= b.limits.maxOut {
		issue.signature = signature
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastValidation, b.lastValidationTarget, b.lastValidationTool = issue, target, tool
}

// If an invalid input escapes the script, retain the structured field error.
// A caught validation error is not sticky and must not block a corrected call.
func (b *codeModeBridge) uncaughtValidation(evalErr error) *codeModeError {
	b.mu.Lock()
	issue, target, tool := b.lastValidation, b.lastValidationTarget, b.lastValidationTool
	b.mu.Unlock()
	if issue == nil || evalErr == nil || (!strings.Contains(evalErr.Error(), issue.Error()) && !strings.Contains(evalErr.Error(), issue.Message)) {
		return nil
	}
	validation := issue.metadata()
	if request, err := b.currentRequest(); err != nil || authorizeToolCall(request, target, tool) != nil {
		delete(validation, "typescript")
	}
	return &codeModeError{code: "invalid_arguments", detail: issue.Error(), call: b.calls(), receipt: map[string]any{
		"target": target, "tool": tool, "validation": validation, "dispatched": false,
	}}
}

// recoverableMCPValidationError is returned strictly before dispatch. Unlike a
// nonterminal MCP receipt, no operation was started or sent to a remote host.
// A Code Mode script may correct the arguments and try again in the same run.
type recoverableMCPValidationError struct {
	issue *mcpArgumentError
}

func (e *recoverableMCPValidationError) Error() string {
	if e == nil || e.issue == nil {
		return "invalid MCP input arguments"
	}
	return e.issue.Error()
}
