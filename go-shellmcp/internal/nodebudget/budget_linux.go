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
	if os.Getenv("GPTADMIN_NODE_BUDGET") == "" && os.Getenv("INVOCATION_ID") == "" {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	group, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::/")
	unit := filepath.Base(group)
	if os.Getenv("GPTADMIN_NODE_BUDGET") == "" && unit != "gptadmin-hub.service" && !strings.HasPrefix(unit, "gptadmin-node@") {
		return nil
	}
	if os.Getenv("GPTADMIN_NODE_BUDGET") != "1" {
		return fmt.Errorf("missing or invalid managed Node budget")
	}
	os.Unsetenv("GPTADMIN_NODE_BUDGET")
	if !ok || !filepath.IsLocal(group) || !strings.HasSuffix(group, ".service") || strings.Contains(group, "\n") {
		return fmt.Errorf("Node budget requires a delegated cgroup v2 service")
	}
	base := filepath.Join("/sys/fs/cgroup", group)
	// A quota on the service or its slice throttles both leaves together.
	for dir := base; dir != "/sys/fs/cgroup"; dir = filepath.Dir(dir) {
		quota, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(quota), "max ") {
			return fmt.Errorf("shared CPU quota on %s; migrate the Node service before starting", dir)
		}
	}
	cores, err := leafCores(os.Getenv("GOMAXPROCS"), os.Getenv("GPTADMIN_NODE_WORK_CPUS"))
	if err != nil {
		return err
	}
	for _, leaf := range []string{"hub", "work"} {
		if err := os.Mkdir(filepath.Join(base, leaf), 0755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	for _, step := range []struct{ file, value string }{
		{"hub/cgroup.procs", "0"}, {"cgroup.subtree_control", "+cpu +memory"},
		{"hub/cpu.max", cpuQuota(cores.hub)}, {"work/cpu.max", cpuQuota(cores.work)},
		{"hub/cpu.weight", "1000"},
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
func Prepare(cmd *exec.Cmd) *exec.Cmd {
	if work != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(work.Fd())
	}
	return cmd
}

func Start(cmd *exec.Cmd) error { return Prepare(cmd).Start() }
