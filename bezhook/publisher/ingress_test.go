package publisher

import "testing"

func TestHostIDAndSafeNext(t *testing.T) {
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{"8080-node-abcdefghijkl.x.test", true},
		{"8080-node-abcdefghijkl.x.test:443", true},
		{"hub.x.test", false},
		{"8080-node-abcdefghijkl.other.test", false},
		{"8080-node-abcdefghijkl.extra.x.test", false},
		{"1abc--abcdefghijkl.x.test", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			_, _, ok := HostID(tc.host, "x.test")
			if ok != tc.ok {
				t.Fatalf("got %v, want %v", ok, tc.ok)
			}
		})
	}
	for _, tc := range []struct{ in, want string }{
		{"/path?x=1", "/path?x=1"}, {"//other", "/"}, {"https://other", "/"}, {"/a\r\nb", "/"},
	} {
		if got := safeNext(tc.in); got != tc.want {
			t.Errorf("safeNext(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
