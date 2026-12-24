package nodebudget

import (
	"fmt"
	"strconv"
)

const cpuPeriod = 100000

type leafCPU struct{ hub, work int }

// leafCores sizes both leaves. The Hub gets one core per Go thread that may run
// at once: with a smaller quota the runtime spends it early in every period and
// the whole Hub, its mesh observer included, stops until the next one.
func leafCores(goMaxProcs, workCPUs string) (leafCPU, error) {
	hub, err := wholeCores("GOMAXPROCS", goMaxProcs)
	if err != nil {
		return leafCPU{}, err
	}
	work, err := wholeCores("GPTADMIN_NODE_WORK_CPUS", workCPUs)
	return leafCPU{hub: hub, work: work}, err
}

func wholeCores(name, raw string) (int, error) {
	if raw == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 1024 {
		return 0, fmt.Errorf("%s must be a whole number of cores from 1 to 1024", name)
	}
	return n, nil
}

func cpuQuota(cores int) string { return fmt.Sprintf("%d %d", cores*cpuPeriod, cpuPeriod) }
