package nodebudget

import (
	"strconv"
	"strings"
)

// Limits is the budget that the commands of one Node share. Zero means none.
type Limits struct {
	CPUPercent  int
	MemoryBytes int64
	MemoryHigh  int64
	Tasks       int64
}

// tighter returns the stricter of two limits, where zero means none.
func tighter[T int | int64](a, b T) T {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

// parseLimits reads the cgroup v2 texts of cpu.max, memory.max, memory.high and pids.max.
func parseLimits(cpuMax, memoryMax, memoryHigh, pidsMax string) Limits {
	var limits Limits
	if fields := strings.Fields(cpuMax); len(fields) == 2 {
		quota, quotaErr := strconv.ParseInt(fields[0], 10, 64)
		period, periodErr := strconv.ParseInt(fields[1], 10, 64)
		if quotaErr == nil && periodErr == nil && quota > 0 && period > 0 {
			limits.CPUPercent = int(max(1, quota*100/period))
		}
	}
	number := func(text string) int64 {
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	limits.MemoryBytes, limits.MemoryHigh, limits.Tasks = number(memoryMax), number(memoryHigh), number(pidsMax)
	return limits
}
