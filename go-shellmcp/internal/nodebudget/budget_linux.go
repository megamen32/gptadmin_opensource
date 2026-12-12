package nodebudget

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
)

// Set once, before the Node starts any goroutines that can launch work.
var work *os.File

// Enable splits a delegated systemd unit into two leaves. A browser or build
// must not be charged to the Hub's hard limit. Both leaves stop with the unit.
func Enable() error {
	if os.Getenv("GPTADMIN_NODE_BUDGET") != "1" {
		return nil
	}
	os.Unsetenv("GPTADMIN_NODE_BUDGET")
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	group, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::/")
	if !ok || !filepath.IsLocal(group) || !strings.HasSuffix(group, ".service") || strings.Contains(group, "\n") {
		return fmt.Errorf("Node budget requires a delegated cgroup v2 service")
	}
	base := filepath.Join("/sys/fs/cgroup", group)
	for _, leaf := range []string{"hub", "work"} {
		if err := os.Mkdir(filepath.Join(base, leaf), 0755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	for _, step := range []struct{ file, value string }{
		{"hub/cgroup.procs", "0"}, {"cgroup.subtree_control", "+memory"},
		{"hub/memory.max", "1073741824"}, {"hub/memory.swap.max", "0"},
	} {
		if err := os.WriteFile(filepath.Join(base, step.file), []byte(step.value), 0); err != nil {
			return err
		}
	}
	if limit := debug.SetMemoryLimit(-1); limit > 640<<20 {
		debug.SetMemoryLimit(640 << 20)
	}
	work, err = os.Open(filepath.Join(base, "work"))
	return err
}

// CLONE_INTO_CGROUP places the child before its first instruction or allocation.
func Start(cmd *exec.Cmd) error {
	if work != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(work.Fd())
	}
	return cmd.Start()
}
