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
	properties := []string{"KillMode=control-group", "StandardOutput=null", "StandardError=null", "OOMPolicy=continue",
		// The worker enforces the command timeout itself and still has to publish the result.
		"RuntimeMaxSec=" + strconv.Itoa(detachedWorkerSeconds(req)+60)}
	if workerNoNewPrivileges() {
		properties = append(properties, "NoNewPrivileges=yes")
	}
	if limits := nodebudget.WorkLimits(); limits != (nodebudget.Limits{}) {
		// The commands of one Node share a budget, inside and outside its unit.
		slice := append([]string{"set-property", "--runtime", workerSlice}, workerSliceProperties(limits)...)
		if err := systemdCommand(ctx, "systemctl", slice...).Run(); err != nil {
			return fmt.Errorf("worker budget: %w", err)
		}
		unit = append(unit, "--slice="+workerSlice)
	}
	for _, property := range properties {
		unit = append(unit, "--property="+property)
	}
	unit = append(append(unit, "--", s.detachedWorkerExecutable), args...)
	return systemdCommand(ctx, "systemd-run", unit...).Run()
}

const workerSlice = "gptadmin-commands.slice"

// workerSliceProperties names every limit: the slice outlives the Node, and a
// limit the owner has removed since must not stay behind.
func workerSliceProperties(limits nodebudget.Limits) []string {
	cpu, memory, swap := "CPUQuota=", "MemoryMax=infinity", "MemorySwapMax=infinity"
	if limits.CPUPercent > 0 {
		cpu = fmt.Sprintf("CPUQuota=%d%%", limits.CPUPercent)
	}
	if limits.MemoryBytes > 0 {
		memory, swap = fmt.Sprintf("MemoryMax=%d", limits.MemoryBytes), "MemorySwapMax=0"
	}
	return []string{cpu, memory, swap}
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
