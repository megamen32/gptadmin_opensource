package hub

import "testing"

func TestBezHookSetting(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true}, {"true", true}, {"false", false}, {" FALSE ", false}, {"0", true},
	} {
		if got := bezhookEnabled(tc.value); got != tc.want {
			t.Errorf("bezhookEnabled(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}
