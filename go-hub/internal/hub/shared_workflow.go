package hub

import (
	_ "embed"
	"fmt"
	"strings"
	"unicode/utf8"
)

// One shipped component for every profile. Persisted profile documents remain
// owner-managed and byte-for-byte unchanged; composition occurs only on delivery.
//
//go:embed shared_workflow.md
var sharedWorkflowFile string

// Receipt versions must not depend on Git checkout line endings.
var sharedWorkflowInstructions = strings.ReplaceAll(sharedWorkflowFile, "\r\n", "\n")

const sharedWorkflowMaxBytes = 5 * 1024

var standaloneWorkflow = strings.NewReplacer("LHC + Agent Herder", "Agent Herder", "existing LHC plan", "existing project plan").Replace(sharedWorkflowInstructions) + `
- Write new logic as pure functions with explicit inputs including time, settings and observations. Keep files, network, database, processes and clocks in thin adapters. Before changing legacy behavior, capture its contract in a black-box test; separate decisions from effects incrementally and preserve unrelated behavior.
- At completion record the PR decision and verify the exact commit on the remote and integration target. Preserve unique results and confirm no unpublished commits or needed untracked or ignored files. Recheck ownership and consumers (processes, services, containers, mounts). Remove only your own merged, clean, released worktree via git worktree remove without force. After all tasks exit, release your scratch lock and apply the host expiry marker only to your completed reproducible scratch. Report leftovers with paths, owners and reasons.
`

func (s *Server) workflowInstructions() string {
	if s.cfg.DisableLHC {
		return standaloneWorkflow
	}
	return sharedWorkflowInstructions
}

const effectiveInstructionsMaxBytes = startupInstructionsMaxBytes + sharedWorkflowMaxBytes + 128

func composeSharedWorkflow(set InstructionSet, workflow string) (InstructionSet, error) {
	if err := validateInstructionContent(set.Content); err != nil {
		return InstructionSet{}, err
	}
	if strings.TrimSpace(workflow) == "" || !utf8.ValidString(workflow) || len(workflow) > sharedWorkflowMaxBytes {
		return InstructionSet{}, fmt.Errorf("shared workflow is empty, invalid or exceeds %d bytes", sharedWorkflowMaxBytes)
	}
	// Never rewrite or truncate the profile, including its whitespace.
	set.Content += "\n\n<!-- gptadmin-shared-workflow -->\n" + workflow
	if len(set.Content) > effectiveInstructionsMaxBytes {
		return InstructionSet{}, fmt.Errorf("effective instructions exceed %d bytes", effectiveInstructionsMaxBytes)
	}
	set.Version = instructionSetVersion(set.Content)
	return set, nil
}
