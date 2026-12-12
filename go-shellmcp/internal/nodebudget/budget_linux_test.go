package nodebudget

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestInvalidWorkGroupNeverRunsInParent(t *testing.T) {
	dir := t.TempDir()
	file, err := os.Open(dir) // Real descriptor, deliberately not a cgroup.
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	work = file
	defer func() { work = nil }()
	marker := filepath.Join(dir, "ran")
	cmd := exec.Command("/usr/bin/touch", marker)
	if err := Start(cmd); err == nil {
		_ = cmd.Wait()
		t.Fatal("invalid workload placement was accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("workload ran despite placement failure")
	}
}
