package hub

import (
	"path/filepath"
	"testing"
)

// Without a quorum the store stays a plain local file (fail-open) and a stored
// base domain wins over a missing per-node env.
func TestExposeStoreBaseDomainFromState(t *testing.T) {
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "")
	exposeBaseFromState.Store("")
	st := &exposeStore{path: filepath.Join(t.TempDir(), "exposures.json"), srv: &Server{}}
	if err := st.update(func(s *exposeState) error { s.BaseDomain = "t.example.test"; return nil }); err != nil {
		t.Fatal(err)
	}
	st2 := &exposeStore{path: st.path}
	if _, err := st2.view(); err != nil {
		t.Fatal(err)
	}
	if got := exposeBaseDomain(); got != "t.example.test" {
		t.Fatalf("base domain = %q", got)
	}
	exposeBaseFromState.Store("")
}
