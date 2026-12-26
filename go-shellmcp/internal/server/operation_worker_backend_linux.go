package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/nodebudget"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

const (
	workerBackendSystemd     = "systemd"
	workerBackendSystemdUser = "systemd-user"
	workerBackendProcess     = "process"
)

// detachedWorkerBackend picks who keeps the worker alive, or "" if nobody can.
func detachedWorkerBackend() string {
	info, err := os.Stat("/run/systemd/system")
	return workerBackendFor(err == nil && info.IsDir(), os.Geteuid() == 0, os.Getenv("INVOCATION_ID") != "", userManagerRuntime() != "")
}

// workerBackendFor: a systemd service loses every process of its cgroup when it
// stops, so its worker needs a unit of its own. An ordinary user can start one
// only through their own manager. Without it the command stays in the service,
// which at least waits for it. Outside a service a new session is enough.
func workerBackendFor(systemd, root, service, userManager bool) string {
	switch {
	case systemd && root:
		return workerBackendSystemd
	case !systemd || !service:
		return workerBackendProcess
	case userManager:
		return workerBackendSystemdUser
	}
	return ""
}

// userManagerRuntime finds the runtime directory of this user's own manager. A
// system service with User= is not told about it.
func userManagerRuntime() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = "/run/user/" + strconv.Itoa(os.Geteuid())
	}
	if _, err := os.Stat(filepath.Join(dir, "systemd", "private")); err != nil {
		return ""
	}
	return dir
}

// systemdCommand addresses the manager that owns the worker units.
func systemdCommand(ctx context.Context, program string, args ...string) *exec.Cmd {
	if detachedWorkerBackend() != workerBackendSystemdUser {
		return exec.CommandContext(ctx, program, args...)
	}
	cmd := exec.CommandContext(ctx, program, append([]string{"--user"}, args...)...)
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+userManagerRuntime())
	return cmd
}

func currentWorkerBoot() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	boot := strings.TrimSpace(string(b))
	if err != nil || len(boot) != 36 {
		return "", errors.New("worker boot identity unavailable")
	}
	return boot, nil
}

// detachedWorkerInvocation proves this process is the main process of the unit
// that the executor launched. The systemd invocation names exactly one start.
func detachedWorkerInvocation(ctx context.Context, unit string) (string, error) {
	if detachedWorkerBackend() == workerBackendProcess {
		return workerRandomInvocation()
	}
	invocation := os.Getenv("INVOCATION_ID")
	proofCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := systemdCommand(proofCtx, "systemctl", "show", "--property=MainPID", "--property=InvocationID", unit).Output()
	if err != nil || len(invocation) != 32 {
		return "", errors.New("detached worker supervisor proof unavailable")
	}
	lines := strings.Split(string(raw), "\n")
	if !slices.Contains(lines, fmt.Sprintf("MainPID=%d", os.Getpid())) || !slices.Contains(lines, "InvocationID="+invocation) {
		return "", errors.New("detached worker supervisor identity mismatch")
	}
	return invocation, nil
}

func (s *Server) launchDetachedWorker(ctx context.Context, plan workerRunIdentity, req shell.Request, args []string) error {
	if detachedWorkerBackend() == workerBackendProcess {
		return startWorkerSession(s.detachedWorkerExecutable, args)
	}
	unit := []string{"--quiet", "--no-block", "--collect", "--unit=" + plan.Unit, "--description=Bez Hands command worker"}
	properties := []string{"StandardOutput=null", "StandardError=null", "OOMPolicy=continue",
		// A program the command left in the background goes on after it.
		"KillMode=process", "ExecStopPost=" + workerFailureCleanup(plan.Unit),
		// The worker enforces the command timeout itself and still has to publish the result.
		"RuntimeMaxSec=" + strconv.Itoa(detachedWorkerSeconds(req)+60)}
	if workerNoNewPrivileges() {
		properties = append(properties, "NoNewPrivileges=yes")
	}
	if limits := nodebudget.WorkLimits(); limits != (nodebudget.Limits{}) {
		// The commands of one Node share a budget, inside and outside its unit.
		if last := s.detachedWorkerBudget.Load(); last == nil || *last != limits {
			slice := append([]string{"set-property", "--runtime", workerSlice()}, workerSliceProperties(limits)...)
			if err := systemdCommand(ctx, "systemctl", slice...).Run(); err != nil {
				return fmt.Errorf("worker budget: %w", err)
			}
			s.detachedWorkerBudget.Store(&limits)
		}
		unit = append(unit, "--slice="+workerSlice())
	}
	for _, property := range properties {
		unit = append(unit, "--property="+property)
	}
	unit = append(append(unit, "--", s.detachedWorkerExecutable), args...)
	return systemdCommand(ctx, "systemd-run", unit...).Run()
}

// workerFailureCleanup stops what is left of a command whose worker died or
// hung: nobody would enforce its timeout or read its answer any more.
func workerFailureCleanup(unit string) string {
	manager := "--system"
	if detachedWorkerBackend() == workerBackendSystemdUser {
		manager = "--user"
	}
	return fmt.Sprintf(`/bin/sh -c '[ "$$SERVICE_RESULT" = success ] || exec systemctl %s kill --signal=KILL %s'`, manager, unit)
}

// workerSlice lies beside the Node's own unit. A slice of the top level would
// give commands as much of the disk and CPU as all other services together.
func workerSlice() string {
	if detachedWorkerBackend() == workerBackendSystemdUser {
		return "gptadmin-commands.slice"
	}
	return `system-gptadmin\x2dcommands.slice`
}

// workerSliceProperties names every limit: the slice outlives the Node, and a
// limit the owner has removed since must not stay behind.
func workerSliceProperties(limits nodebudget.Limits) []string {
	cpu, memory, swap, high, tasks := "CPUQuota=", "MemoryMax=infinity", "MemorySwapMax=infinity", "MemoryHigh=infinity", "TasksMax=infinity"
	if limits.CPUPercent > 0 {
		cpu = fmt.Sprintf("CPUQuota=%d%%", limits.CPUPercent)
	}
	if limits.MemoryBytes > 0 {
		memory, swap = fmt.Sprintf("MemoryMax=%d", limits.MemoryBytes), "MemorySwapMax=0"
	}
	if limits.MemoryHigh > 0 {
		high = fmt.Sprintf("MemoryHigh=%d", limits.MemoryHigh)
	}
	if limits.Tasks > 0 {
		tasks = fmt.Sprintf("TasksMax=%d", limits.Tasks)
	}
	return []string{cpu, memory, swap, high, tasks}
}

func workerNoNewPrivileges() bool { return workerConfinement()["NoNewPrivs"] == "1" }

// workerConfinement describes what limits this process. The worker compares it
// with the daemon's own and refuses to run a command under different limits:
// a separate unit must neither escape a sandbox nor lose a needed right.
func workerConfinement() map[string]string {
	found := map[string]string{}
	status, _ := os.ReadFile("/proc/self/status")
	maps.Copy(found, confinementFromStatus(string(status)))
	for _, name := range []string{"mnt", "net", "pid", "user", "ipc", "uts"} {
		if link, err := os.Readlink(filepath.Join("/proc/self/ns", name)); err == nil {
			found["ns:"+name] = link
		}
	}
	if root, err := os.Readlink("/proc/self/root"); err == nil {
		found["root"] = root
	}
	return found
}

// confinementFromStatus keeps the fields of /proc/<pid>/status that grant or
// withhold rights. Group order carries no meaning.
func confinementFromStatus(status string) map[string]string {
	found := map[string]string{}
	for _, line := range strings.Split(status, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !slices.Contains([]string{"Uid", "Gid", "Groups", "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs", "Seccomp"}, name) {
			continue
		}
		fields := strings.Fields(value)
		if name == "Groups" {
			slices.Sort(fields)
		}
		found[name] = strings.Join(fields, " ")
	}
	return found
}

func currentUmask() (int, bool) {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(status), "\n") {
		if value, ok := strings.CutPrefix(line, "Umask:"); ok {
			mask, err := strconv.ParseInt(strings.TrimSpace(value), 8, 32)
			return int(mask), err == nil
		}
	}
	return 0, false
}

func applyUmask(mask int) { syscall.Umask(mask) }

// commandResourceLimits are the limits a command gets from this process. Go
// raises its own limit of open files, so only a child shows the real ones.
var commandResourceLimits = sync.OnceValue(func() map[string][2]uint64 {
	raw, err := exec.Command("cat", "/proc/self/limits").Output()
	if err != nil {
		return nil
	}
	return parseResourceLimits(string(raw))
})

// Numbers of setrlimit(2) by their names in /proc/<pid>/limits.
var resourceLimitNumbers = map[string]int{
	"Max cpu time": 0, "Max file size": 1, "Max data size": 2, "Max stack size": 3, "Max core file size": 4,
	"Max resident set": 5, "Max processes": 6, "Max open files": 7, "Max locked memory": 8, "Max address space": 9,
	"Max file locks": 10, "Max pending signals": 11, "Max msgqueue size": 12, "Max nice priority": 13,
	"Max realtime priority": 14, "Max realtime timeout": 15,
}

func parseResourceLimits(table string) map[string][2]uint64 {
	found := map[string][2]uint64{}
	for _, line := range strings.Split(table, "\n") {
		if len(line) < 26 {
			continue
		}
		name, values := strings.TrimSpace(line[:26]), strings.Fields(line[26:])
		if _, known := resourceLimitNumbers[name]; !known || len(values) < 2 {
			continue
		}
		var pair [2]uint64
		valid := true
		for i := range pair {
			if values[i] == "unlimited" {
				pair[i] = ^uint64(0)
				continue
			}
			n, err := strconv.ParseUint(values[i], 10, 64)
			pair[i], valid = n, valid && err == nil
		}
		if valid {
			found[name] = pair
		}
	}
	return found
}

// applyResourceLimits gives this worker, and so its command, the same limits.
func applyResourceLimits(wanted map[string][2]uint64) error {
	if len(wanted) == 0 {
		return nil
	}
	current := commandResourceLimits()
	for name, pair := range wanted {
		if current[name] == pair {
			continue
		}
		if err := syscall.Setrlimit(resourceLimitNumbers[name], &syscall.Rlimit{Cur: pair[0], Max: pair[1]}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
