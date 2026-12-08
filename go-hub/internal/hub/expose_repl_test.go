package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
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

// Use the real local/ordered persistence paths with an isolated process cache.
func configureExposeBaseDomainTest(t *testing.T, s *Server, mode string) string {
	t.Helper()
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "")
	previous, _ := exposeBaseFromState.Load().(string)
	exposeBaseFromState.Store("")
	t.Cleanup(func() { exposeBaseFromState.Store(previous) })
	root := t.TempDir()
	writeDir := filepath.Join(root, "store")
	s.exposures.path = filepath.Join(writeDir, "exposures.json")
	if mode == "ordered" {
		store, err := quorum.OpenOrderedLwwStore(filepath.Join(writeDir, "ordered.json"), "n1")
		if err != nil {
			t.Fatal(err)
		}
		s.ordered = &orderedControl{OrderedLwwStore: store, id: "n1"}
		s.exposures.srv = s
		s.exposures.path = filepath.Join(root, "local-exposures.json")
	}
	return writeDir
}

func TestExposeFirstCreateUsesBaseDomain(t *testing.T) {
	for _, mode := range []string{"local", "ordered"} {
		t.Run(mode, func(t *testing.T) {
			s, _, port := exposeFixture(t)
			configureExposeBaseDomainTest(t, s, mode)
			for _, domain := range []string{"first.example.test", "changed.example.test"} {
				out := exposeCreate(t, s, port, map[string]any{"base_domain": domain, "private": false})
				link := out["url"].(string)
				if !strings.HasSuffix(link, "."+domain+"/") {
					t.Fatalf("receipt URL = %q, want domain %q", link, domain)
				}
				if w := exposeDo(s, link+"ready"); w.Code != 200 || w.Body.String() != "backend /ready" {
					t.Fatalf("new domain does not serve the backend: %d %q", w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestExposeStorePublishesBaseDomainAfterUpdate(t *testing.T) {
	for _, mode := range []string{"local", "ordered"} {
		t.Run(mode, func(t *testing.T) {
			s := &Server{}
			configureExposeBaseDomainTest(t, s, mode)
			for _, domain := range []string{"first.example.test", "changed.example.test"} {
				if err := s.exposures.update(func(state *exposeState) error {
					state.BaseDomain = domain
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if got := exposeBaseDomain(); got != domain {
					t.Errorf("domain immediately after successful update = %q, want %q", got, domain)
				}
			}
		})
	}
}

func TestExposeFailedWriteKeepsBaseDomain(t *testing.T) {
	for _, mode := range []string{"local", "ordered"} {
		t.Run(mode, func(t *testing.T) {
			s := &Server{}
			writeDir := configureExposeBaseDomainTest(t, s, mode)
			exposeBaseFromState.Store("previous.example.test")
			err := s.exposures.update(func(state *exposeState) error {
				state.BaseDomain = "uncommitted.example.test"
				// Turn the destination's missing parent into a regular file:
				// both durable writers must fail, regardless of Unix privileges.
				if err := os.WriteFile(writeDir, []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
				return nil
			})
			if err == nil {
				t.Fatal("write to an invalid destination succeeded")
			}
			if got := exposeBaseDomain(); got != "previous.example.test" {
				t.Fatalf("failed persistence published domain %q", got)
			}
		})
	}
}
