package hub

import "testing"

// Run with only member_writer_origin.go and this file when a full Hub build
// is not available. No network, credentials, mutation or production config.
func TestEffectiveMemberWriterOrigin(t *testing.T) {
	const canonical = "https://old-writer.invalid:19443"
	const seed = "https://new-writer.invalid"
	for _, tc := range []struct {
		name, mode, source, candidate, pin, writer, enrolled, want string
	}{
		{"actual move", "reader", "writer", seed, "192.0.2.44", "writer", canonical, seed},
		{"IPv6 pin", "reader", "writer", seed + "/", "2001:db8::44", "writer", canonical, seed},
		{"already canonical", "reader", "writer", seed, "192.0.2.44", "writer", seed, seed},
		{"loopback fixture", "reader", "writer", "http://[::1]:9443", "::1", "writer", canonical, "http://[::1]:9443"},
		{"IPv4 loopback fixture", "reader", "writer", "http://127.0.0.1:9443", "127.0.0.1", "writer", canonical, "http://127.0.0.1:9443"},
		{"source mismatch", "reader", "other", seed, "192.0.2.44", "writer", canonical, canonical},
		{"source absent", "reader", "", seed, "192.0.2.44", "writer", canonical, canonical},
		{"writer id absent", "reader", "writer", seed, "192.0.2.44", "", canonical, canonical},
		{"no pin HAOS alias", "reader", "writer", seed, "", "writer", canonical, canonical},
		{"invalid pin", "reader", "writer", seed, "not-an-ip", "writer", canonical, canonical},
		{"writer role", "writer", "writer", seed, "192.0.2.44", "writer", canonical, canonical},
		{"invalid URL", "reader", "writer", "://", "192.0.2.44", "writer", canonical, canonical},
		{"bad scheme", "reader", "writer", "http://new-writer.invalid", "192.0.2.44", "writer", canonical, canonical},
		{"credentials", "reader", "writer", "https://user:pw@new-writer.invalid", "192.0.2.44", "writer", canonical, canonical},
		{"path", "reader", "writer", seed + "/extra", "192.0.2.44", "writer", canonical, canonical},
		{"encoded path", "reader", "writer", seed + "/%2F", "192.0.2.44", "writer", canonical, canonical},
		{"query", "reader", "writer", seed + "?q=x", "192.0.2.44", "writer", canonical, canonical},
		{"fragment", "reader", "writer", seed + "#x", "192.0.2.44", "writer", canonical, canonical},
		{"legacy seed only", "reader", "", seed, "", "", "", seed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveMemberWriterOrigin(tc.mode, tc.source, tc.candidate, tc.pin, tc.writer, tc.enrolled); got != tc.want {
				t.Fatalf("origin=%q want %q", got, tc.want)
			}
		})
	}
}

func TestPinnedSeedRosterSelection(t *testing.T) {
	for _, tc := range []struct {
		pin, roster string
		want        bool
	}{
		{"", "https://other.invalid", false},
		{"https://seed.invalid", "", true},
		{"https://seed.invalid", "https://seed.invalid", true},
		{"https://seed.invalid", "https://seed.invalid/", true},
		{"https://seed.invalid", "https://other.invalid", false},
	} {
		if got := memberPinnedRouteApplies(tc.pin, tc.roster); got != tc.want {
			t.Fatalf("pin=%q roster=%q: got %t want %t", tc.pin, tc.roster, got, tc.want)
		}
	}
}
