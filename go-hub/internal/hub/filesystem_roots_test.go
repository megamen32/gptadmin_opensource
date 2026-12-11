package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeFilesystemRootGrant(t *testing.T) {
	for _, tc := range []struct {
		name, machine string
		roots         []string
		want          []string
		wantErr       string
	}{
		{"sorts and dedupes", "node-44", []string{"/b", "/a", "/a"}, []string{"/a", "/b"}, ""},
		{"cleans separators", "node-44", []string{"/a/b/"}, nil, "clean absolute path"},
		{"rejects relative", "node-44", []string{"a/b"}, nil, "clean absolute path"},
		{"rejects root", "node-44", []string{"/"}, nil, "clean absolute path"},
		{"rejects dirty machine", "node-44/x", []string{"/a"}, nil, "canonical executor name"},
		{"accepts prefixed machine", "shell:node-44", []string{"/a"}, []string{"/a"}, ""},
		{"rejects too many", "node-44", makeDirs(65), nil, "too many"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeFilesystemRootGrant(tc.machine, tc.roots)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("normalize(%q) err=%v, want %q", tc.machine, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalize(%q) unexpected err: %v", tc.machine, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("roots=%v want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("roots=%v want %v", got, tc.want)
				}
			}
		})
	}
}

func makeDirs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "/d" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return out
}

func TestOwnerFileRoots(t *testing.T) {
	grants := map[string][]string{"node-44": {"/home/admin/ai-race"}}
	for _, tc := range []struct {
		name       string
		machine    string
		authorized bool
		wantOK     bool
	}{
		{"authorized with grants", "node-44", true, true},
		{"unauthorized stays scoped", "node-44", false, false},
		{"other machine has none", "node-88", true, false},
		{"no machine", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots, ok := ownerFileRoots(grants, tc.machine, tc.authorized)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v", ok, tc.wantOK)
			}
			if ok && len(roots) == 0 {
				t.Fatal("approved roots must be non-empty when granted")
			}
		})
	}
}

// The full file path: admin grant, then the owner-class stream preparation
// accepts a path the executor's configured roots do not cover, while an
// ungranted path still fails.
func TestAdminFilesystemRootsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	granted := filepath.Join(dir, "ai-race")
	if err := os.Mkdir(granted, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.ConfigDir = dir
	cfg.CtlToken = "ctl"
	s := New(cfg)
	handler := s.Handler()

	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	if w := request(http.MethodPut, "/admin/api/filesystem-roots/node-44", `{"roots":["`+granted+`","relative"]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("dirty root must be refused: HTTP %d", w.Code)
	}
	if w := request(http.MethodPut, "/admin/api/filesystem-roots/node-44", `{"roots":["`+granted+`"]}`); w.Code != http.StatusOK {
		t.Fatalf("grant: HTTP %d body=%s", w.Code, w.Body.String())
	}
	w := request(http.MethodGet, "/admin/api/filesystem-roots", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ai-race") {
		t.Fatalf("list: HTTP %d body=%s", w.Code, w.Body.String())
	}
	roots := s.machineFileRoots("node-44")
	if len(roots) != 1 || roots[0] != granted {
		t.Fatalf("machine roots=%v want [%s]", roots, granted)
	}
	if w := request(http.MethodDelete, "/admin/api/filesystem-roots/node-44", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: HTTP %d", w.Code)
	}
	if got := s.machineFileRoots("node-44"); len(got) != 0 {
		t.Fatalf("roots after delete=%v", got)
	}
}
