package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The question used to start a second executor beside the running one.
func TestVersionPrintsAndExitsWithoutStarting(t *testing.T) {
	program := filepath.Join(t.TempDir(), "shellmcp-go")
	if out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, question := range []string{"--version", "version"} {
		state := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, program, question)
		// An invalid setting would stop a start; the question must not reach it.
		cmd.Env = []string{"HOME=" + state, "SHELLMCP_IDENTITY_DIR=" + state, "SHELLMCP_PORT=0"}
		out, err := cmd.Output()
		if err != nil || !strings.HasPrefix(string(out), "shellmcp-go build ") || strings.Count(string(out), "\n") != 1 {
			t.Fatalf("%s: %v %q", question, err, out)
		}
		if left, _ := filepath.Glob(filepath.Join(state, "*")); len(left) != 0 {
			t.Fatalf("%s left state: %v", question, left)
		}
	}
}
