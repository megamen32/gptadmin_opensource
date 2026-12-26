package nodebudget

import "testing"

func TestParseLimits(t *testing.T) {
	for _, tc := range []struct {
		cpu, memory, high, pids string
		want                    Limits
	}{
		{"100000 100000\n", "6442450944\n", "", "", Limits{CPUPercent: 100, MemoryBytes: 6442450944}},
		{"800000 100000", "max", "", "", Limits{CPUPercent: 800}},
		{"max 100000", "max\n", "", "", Limits{}},
		{"500 100000", "", "", "", Limits{CPUPercent: 1}},
		{"", "", "", "", Limits{}},
		{"", "max", "3221225472\n", "1024\n", Limits{MemoryHigh: 3221225472, Tasks: 1024}},
		{"broken", "-1", "", "", Limits{}},
	} {
		if got := parseLimits(tc.cpu, tc.memory, tc.high, tc.pids); got != tc.want {
			t.Errorf("%q/%q: %+v", tc.cpu, tc.memory, got)
		}
	}
}
