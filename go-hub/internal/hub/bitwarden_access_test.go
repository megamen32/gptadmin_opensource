package hub

import (
	"testing"
	"time"
)

func TestParseAccessNeedsAllFourFields(t *testing.T) {
	good := `{"email":"agents@example.test","password":"pw","client_id":"user.1","client_secret":"sec"}`
	if a, err := parseAccess(good); err != nil || a.Email != "agents@example.test" || a.ClientSecret != "sec" || a.ClientID != "user.1" || a.Password != "pw" {
		t.Fatalf("good access = %+v, %v", a, err)
	}
	bad := []string{
		``, `not json`, `[]`,
		`{"email":"a","password":"p","client_id":"c"}`,
		`{"email":"","password":"p","client_id":"c","client_secret":"s"}`,
		`{"email":"a","password":"p","client_id":"c","client_secret":"s","extra":1}`,
	}
	for _, raw := range bad {
		if _, err := parseAccess(raw); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}

func TestSyncKeyIsStableAndDependsOnTheSecret(t *testing.T) {
	a := syncKey("one")
	if len(a) != 32 || string(a) != string(syncKey("one")) || string(a) == string(syncKey("two")) {
		t.Fatalf("sync key not stable or not secret-bound")
	}
}

func TestNeedFullSync(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	base := fullSyncState{Now: t0, LastFull: t0, LastRevision: 10, Revision: 10}
	cases := []struct {
		name string
		edit func(s *fullSyncState)
		want bool
	}{
		{"nothing changed", func(s *fullSyncState) {}, false},
		{"never read", func(s *fullSyncState) { s.LastFull = time.Time{} }, true},
		{"revision changed", func(s *fullSyncState) { s.Revision = 11 }, true},
		{"local value differs", func(s *fullSyncState) { s.LocalChanged = true }, true},
		{"an item is missing once", func(s *fullSyncState) { s.MissingPending = true }, true},
		{"29 minutes passed", func(s *fullSyncState) { s.Now = t0.Add(29 * time.Minute) }, false},
		{"30 minutes passed", func(s *fullSyncState) { s.Now = t0.Add(30 * time.Minute) }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.edit(&s)
			if got := needFullSync(s); got != tc.want {
				t.Fatalf("needFullSync = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNextBackoffDoublesToSixtyMinutes(t *testing.T) {
	steps := []time.Duration{2, 4, 8, 16, 32, 60, 60}
	var cur time.Duration
	for i, want := range steps {
		cur = nextBackoff(cur)
		if cur != want*time.Minute {
			t.Fatalf("step %d = %v, want %v", i, cur, want*time.Minute)
		}
	}
}

func TestBitwardenStatusAnswer(t *testing.T) {
	ok := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		enabled bool
		err     string
		last    time.Time
		want    map[string]any
	}{
		{"setting off", false, "x", ok, nil},
		{"no failure", true, "", ok, nil},
		{"failure without an earlier success", true, "bitwarden: login failed with HTTP status 400", time.Time{},
			map[string]any{"error": "bitwarden: login failed with HTTP status 400"}},
		{"failure after a success", true, "boom", ok, map[string]any{"error": "boom", "last_ok": ok}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := bitwardenStatusAnswer(tc.enabled, tc.err, tc.last)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("got %v", got)
				}
				return
			}
			if got["error"] != tc.want["error"] || (tc.want["last_ok"] != nil) != (got["last_ok"] != nil) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
