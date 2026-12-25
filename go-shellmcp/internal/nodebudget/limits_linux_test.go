package nodebudget

import (
	"errors"
	"testing"
)

func TestServiceLimitsStopAtTheService(t *testing.T) {
	files := map[string]string{
		"/sys/fs/cgroup/system.slice/cpu.max":                   "50000 100000",
		"/sys/fs/cgroup/system.slice/n.service/cpu.max":         "max 100000",
		"/sys/fs/cgroup/system.slice/n.service/memory.max":      "6442450944",
		"/sys/fs/cgroup/system.slice/n.service/work/cpu.max":    "200000 100000",
		"/sys/fs/cgroup/system.slice/n.service/work/memory.max": "max",
	}
	read := func(path string) ([]byte, error) {
		if text, ok := files[path]; ok {
			return []byte(text), nil
		}
		return nil, errors.New("absent")
	}
	if got := serviceLimits("/sys/fs/cgroup/system.slice/n.service/work", read); got != (Limits{CPUPercent: 200, MemoryBytes: 6442450944}) {
		t.Fatalf("%+v", got)
	}
	if got := serviceLimits("/sys/fs/cgroup/user.slice/session.scope", read); got != (Limits{}) {
		t.Fatalf("a login session has no service budget: %+v", got)
	}
}
