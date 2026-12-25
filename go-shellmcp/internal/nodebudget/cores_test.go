package nodebudget

import "testing"

func TestLeafCores(t *testing.T) {
	for _, tc := range []struct {
		procs, work     string
		hubMax, workMax string
		fails           bool
	}{
		{"", "", "100000 100000", "100000 100000", false},
		{"1", "", "100000 100000", "100000 100000", false},
		{"3", "", "300000 100000", "100000 100000", false},
		{"1", "8", "100000 100000", "800000 100000", false},
		{"0", "", "", "", true},
		{"two", "", "", "", true},
		{"1", "0.5", "", "", true},
		{"1", "-1", "", "", true},
	} {
		got, err := leafCores(tc.procs, tc.work)
		if tc.fails {
			if err == nil {
				t.Errorf("%q/%q accepted", tc.procs, tc.work)
			}
			continue
		}
		if err != nil || cpuQuota(got.hub) != tc.hubMax || cpuQuota(got.work) != tc.workMax {
			t.Errorf("%q/%q: %+v %v", tc.procs, tc.work, got, err)
		}
	}
}
