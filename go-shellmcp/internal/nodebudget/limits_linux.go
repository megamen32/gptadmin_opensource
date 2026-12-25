package nodebudget

import (
	"os"
	"path/filepath"
	"strings"
)

// WorkLimits reads the budget of the commands this process starts, so that a
// command placed in a unit of its own keeps the same ceiling.
func WorkLimits() Limits {
	dir := ""
	if work != nil {
		dir = work.Name()
	} else if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		if group, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::/"); ok && filepath.IsLocal(group) {
			dir = filepath.Join("/sys/fs/cgroup", group)
		}
	}
	return serviceLimits(dir, os.ReadFile)
}

// serviceLimits takes the smallest limit from the leaf up to its service. What
// lies above the service belongs to the machine, not to this program.
func serviceLimits(dir string, read func(string) ([]byte, error)) Limits {
	service := dir
	for service != "" && !strings.HasSuffix(service, ".service") {
		parent := filepath.Dir(service)
		if parent == service {
			return Limits{}
		}
		service = parent
	}
	if service == "" {
		return Limits{}
	}
	var found Limits
	for {
		cpu, _ := read(filepath.Join(dir, "cpu.max"))
		memory, _ := read(filepath.Join(dir, "memory.max"))
		next := parseLimits(string(cpu), string(memory))
		if next.CPUPercent > 0 && (found.CPUPercent == 0 || next.CPUPercent < found.CPUPercent) {
			found.CPUPercent = next.CPUPercent
		}
		if next.MemoryBytes > 0 && (found.MemoryBytes == 0 || next.MemoryBytes < found.MemoryBytes) {
			found.MemoryBytes = next.MemoryBytes
		}
		if dir == service {
			return found
		}
		dir = filepath.Dir(dir)
	}
}
