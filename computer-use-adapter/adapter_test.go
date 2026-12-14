package main_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPublicContract(t *testing.T) {
	prefix := t.TempDir()
	run := func(args ...string) map[string]any {
		t.Helper()
		out, err := exec.Command("go", append([]string{"run", "."}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("command failed: %v: %s", err, out)
		}
		var result map[string]any
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("bad JSON: %s: %v", out, err)
		}
		return result
	}
	missing := run("probe", "--prefix", prefix)
	if missing["readiness"] != "unavailable" {
		t.Fatalf("missing provider: %v", missing)
	}
	path := filepath.Join(prefix, "agent-desktop")
	fixture := "#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"command\":\"status\",\"data\":{\"version\":\"1.4.1\",\"permissions\":{\"accessibility\":{\"state\":\"granted\"}},\"supported_surfaces\":[\"window\"]}}'\n"
	if err := os.WriteFile(path, []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	ready := run("probe", "--prefix", prefix)
	if ready["readiness"] != "ready" || ready["command"] != path {
		t.Fatalf("ready: %v", ready)
	}
	denied := "#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"command\":\"status\",\"data\":{\"version\":\"1.4.1\",\"permissions\":{\"accessibility\":{\"state\":\"denied\"}}}}'\n"
	if err := os.WriteFile(path, []byte(denied), 0700); err != nil {
		t.Fatal(err)
	}
	if got := run("probe", "--prefix", prefix); got["readiness"] != "permission-required" {
		t.Fatalf("denied: %v", got)
	}
	disabled := run("prepare", "--prefix", prefix, "--disabled")
	if disabled["readiness"] != "unavailable" {
		t.Fatalf("opt-out: %v", disabled)
	}
}

func TestReleasePreparation(t *testing.T) {
	if os.Getenv("TEST_RELEASE_DOWNLOAD") != "1" {
		t.Skip("opt in to public release download")
	}
	prefix := t.TempDir()
	for i := 0; i < 2; i++ {
		out, err := exec.Command("go", "run", ".", "prepare", "--prefix", prefix).CombinedOutput()
		if err != nil {
			t.Fatalf("prepare: %v: %s", err, out)
		}
		var r map[string]any
		if err := json.Unmarshal(out, &r); err != nil || r["command"] == nil {
			t.Fatalf("prepare output: %s", out)
		}
	}
	out, err := exec.Command(filepath.Join(prefix, "agent-desktop"), "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("installed executable: %v: %s", err, out)
	}
	if len(out) == 0 {
		t.Fatal("installed executable returned no version")
	}
}
