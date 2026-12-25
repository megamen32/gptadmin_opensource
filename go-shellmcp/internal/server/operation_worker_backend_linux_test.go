package server

import (
	"slices"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/nodebudget"
)

func TestWorkerSliceNamesEveryLimit(t *testing.T) {
	for _, c := range []struct {
		limits nodebudget.Limits
		want   []string
	}{
		{nodebudget.Limits{CPUPercent: 150, MemoryBytes: 2 << 30}, []string{"CPUQuota=150%", "MemoryMax=2147483648", "MemorySwapMax=0"}},
		{nodebudget.Limits{CPUPercent: 50}, []string{"CPUQuota=50%", "MemoryMax=infinity", "MemorySwapMax=infinity"}},
		{nodebudget.Limits{MemoryBytes: 1}, []string{"CPUQuota=", "MemoryMax=1", "MemorySwapMax=0"}},
	} {
		if got := workerSliceProperties(c.limits); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v", c.limits, got)
		}
	}
}

func TestConfinementIgnoresGroupOrderOnly(t *testing.T) {
	a := confinementFromStatus("Name:\tx\nGroups:\t27 4 \nCapEff:\t1\nNoNewPrivs:\t0\n")
	b := confinementFromStatus("Name:\ty\nGroups:\t4 27\nCapEff:\t1\nNoNewPrivs:\t0\n")
	if a["Groups"] != b["Groups"] || a["Name"] != "" {
		t.Fatalf("%v %v", a, b)
	}
	if c := confinementFromStatus("CapEff:\t3\n"); c["CapEff"] == a["CapEff"] {
		t.Fatal("a lost right went unseen")
	}
}

func TestWorkerBackendNeverDiesWithItsService(t *testing.T) {
	for _, c := range []struct {
		name                               string
		systemd, root, service, userSystem bool
		want                               string
	}{
		{"root service", true, true, true, false, workerBackendSystemd},
		{"service of a user", true, false, true, true, workerBackendSystemdUser},
		{"service of a user without a manager", true, false, true, false, ""},
		{"started by hand", true, false, false, false, workerBackendProcess},
		{"no systemd", false, false, false, false, workerBackendProcess},
		{"no systemd, root", false, true, false, false, workerBackendProcess},
	} {
		if got := workerBackendFor(c.systemd, c.root, c.service, c.userSystem); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
