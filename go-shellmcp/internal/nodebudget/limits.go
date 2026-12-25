package nodebudget

import (
	"strconv"
	"strings"
)

// Limits is the budget that the commands of one Node share. Zero means none.
type Limits struct {
	CPUPercent  int
	MemoryBytes int64
}

// parseLimits reads the cgroup v2 texts of cpu.max and memory.max.
func parseLimits(cpuMax, memoryMax string) Limits {
	var limits Limits
	if fields := strings.Fields(cpuMax); len(fields) == 2 {
		quota, quotaErr := strconv.ParseInt(fields[0], 10, 64)
		period, periodErr := strconv.ParseInt(fields[1], 10, 64)
		if quotaErr == nil && periodErr == nil && quota > 0 && period > 0 {
			limits.CPUPercent = int(max(1, quota*100/period))
		}
	}
	if bytes, err := strconv.ParseInt(strings.TrimSpace(memoryMax), 10, 64); err == nil && bytes > 0 {
		limits.MemoryBytes = bytes
	}
	return limits
}
