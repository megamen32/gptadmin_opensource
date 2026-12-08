package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestExposeIngressRestoresDomainAfterRestart(t *testing.T) {
	for _, mode := range []string{"local", "ordered"} {
		for _, private := range []bool{false, true} {
			name := mode + "/public"
			if private {
				name = mode + "/private"
			}
			t.Run(name, func(t *testing.T) {
				s, _, port := exposeFixture(t)
				writeDir := configureExposeBaseDomainTest(t, s, mode)
				out := exposeCreate(t, s, port, map[string]any{
					"base_domain": "saved.example.test", "private": private,
				})
				link, id := out["url"].(string), out["id"].(string)

				// Reopen the real durable store as a new process would. No
				// view/list/create call may warm the cache before ingress.
				reopened := &Server{cfg: s.cfg, localExecutors: s.localExecutors}
				reopened.exposures = exposeStore{path: s.exposures.path, srv: reopened}
				if mode == "ordered" {
					store, err := quorum.OpenOrderedLwwStore(filepath.Join(writeDir, "ordered.json"), "n1")
					if err != nil {
						t.Fatal(err)
					}
					reopened.ordered = &orderedControl{OrderedLwwStore: store, id: "n1"}
				}
				exposeBaseFromState.Store("")
				t.Cleanup(func() { reopened.stopExposeRun(id) })

				r := httptest.NewRequest(http.MethodGet, link+"?from=cold-start", nil)
				w := httptest.NewRecorder()
				reopened.Handler().ServeHTTP(w, r)
				if private {
					location, err := url.Parse(w.Header().Get("Location"))
					if err != nil || w.Code != http.StatusFound || location.Host != "hub.test" ||
						location.Path != exposeAuthPath || location.Query().Get("id") != id ||
						location.Query().Get("next") != "/?from=cold-start" {
						t.Fatalf("first cold request missed exposure auth: status=%d location=%q",
							w.Code, w.Header().Get("Location"))
					}
				} else if w.Code != http.StatusOK || w.Body.String() != "backend /?from=cold-start" {
					t.Fatalf("first cold request missed service: status=%d location=%q body=%q",
						w.Code, w.Header().Get("Location"), w.Body.String())
				}
			})
		}
	}
}

func TestExposeColdIngressPreservesHostRoutingWithoutWritingState(t *testing.T) {
	for _, mode := range []string{"local", "ordered"} {
		t.Run(mode, func(t *testing.T) {
			s, _, port := exposeFixture(t)
			writeDir := configureExposeBaseDomainTest(t, s, mode)
			out := exposeCreate(t, s, port, map[string]any{"base_domain": "saved.example.test"})
			link, _ := url.Parse(out["url"].(string))
			persistedPath := s.exposures.path
			if mode == "ordered" {
				persistedPath = filepath.Join(writeDir, "ordered.json")
			}
			before, err := os.ReadFile(persistedPath)
			if err != nil {
				t.Fatal(err)
			}
			beforeInfo, err := os.Stat(persistedPath)
			if err != nil {
				t.Fatal(err)
			}
			reopened := &Server{cfg: s.cfg, localExecutors: s.localExecutors}
			reopened.exposures = exposeStore{path: s.exposures.path, srv: reopened}
			if mode == "ordered" {
				store, err := quorum.OpenOrderedLwwStore(persistedPath, "n1")
				if err != nil {
					t.Fatal(err)
				}
				reopened.ordered = &orderedControl{OrderedLwwStore: store, id: "n1"}
			}
			for _, host := range []string{
				"hub.test", "saved.example.test", "preview.saved.example.test",
				"a." + link.Host, strings.Replace(link.Host, ".saved.example.test", ".foreign.test", 1),
			} {
				exposeBaseFromState.Store("")
				w := httptest.NewRecorder()
				reopened.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil))
				if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "/admin/" {
					t.Fatalf("non-exposure host %q changed routing: %d %q", host, w.Code, w.Header().Get("Location"))
				}
			}
			after, err := os.ReadFile(persistedPath)
			if err != nil {
				t.Fatal(err)
			}
			afterInfo, err := os.Stat(persistedPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
				t.Fatal("host classification rewrote durable exposure state")
			}
			if mode == "ordered" {
				if _, err := os.Stat(reopened.exposures.path); !os.IsNotExist(err) {
					t.Fatalf("host classification materialized a local exposure file: %v", err)
				}
			}
			for _, host := range []string{
				"1-missing-aaaaaaaaaaaa.saved.example.test",
				"1-wrong-" + out["id"].(string) + ".saved.example.test",
			} {
				exposeBaseFromState.Store("")
				w := httptest.NewRecorder()
				reopened.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil))
				if w.Code != http.StatusNotFound {
					t.Fatalf("ungranted exposure host %q did not fail closed: %d", host, w.Code)
				}
			}
		})
	}
}

func TestExposeMissingDomainRetriesAfterBoundedDelay(t *testing.T) {
	for _, initial := range []string{"missing", "invalid", "empty"} {
		t.Run(initial, func(t *testing.T) {
			t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "env.example.test")
			previous, _ := exposeBaseFromState.Load().(string)
			exposeBaseFromState.Store("")
			t.Cleanup(func() { exposeBaseFromState.Store(previous) })
			st := &exposeStore{path: filepath.Join(t.TempDir(), "exposures.json")}
			state := exposeState{Key: make([]byte, 32)}
			raw, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if initial == "invalid" {
				raw = []byte("{broken")
			}
			if initial != "missing" {
				if err := os.WriteFile(st.path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			st.restoreBaseDomain()
			if got, _ := exposeBaseFromState.Load().(string); got != "" {
				t.Fatalf("unavailable persisted domain published %q", got)
			}

			// Extend the scheduled deadline so filesystem timing cannot make
			// the next call retry. An unscheduled zero deadline stays in the past.
			st.baseRetryAfter = st.baseRetryAfter.Add(time.Hour)
			state.BaseDomain = "recovered.example.test"
			raw, err = json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(st.path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			st.restoreBaseDomain()
			if got, _ := exposeBaseFromState.Load().(string); got != "" {
				t.Fatalf("metadata was reread before the retry deadline: %q", got)
			}
			if got := exposeBaseDomain(); got != "env.example.test" {
				t.Fatalf("env fallback changed during retry delay: %q", got)
			}

			// Expire the deadline directly; no sleep or mocked storage is needed.
			st.baseRetryAfter = time.Time{}
			st.restoreBaseDomain()
			if got := exposeBaseDomain(); got != state.BaseDomain {
				t.Fatalf("persisted domain did not recover after retry: %q", got)
			}
		})
	}
}
