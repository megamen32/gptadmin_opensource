package hub

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/meshlink"
	"github.com/megamen32/gptadmin/go-hub/internal/meshlink/meshlinktest"
)

const meshCallBody = `{"target":"shell:nodeB","tool":"shell_exec","arguments":{"cmd":"true"}}`

type meshPair struct {
	hub         *Server
	mesh, https atomic.Int64
	refuse      atomic.Bool
	overMesh    http.HandlerFunc
}

// newMeshPair is an ingress Hub whose peer is reachable both over the mesh
// and over HTTPS. Each route counts what actually arrived there.
func newMeshPair(t *testing.T, enable bool) *meshPair {
	t.Helper()
	pair := &meshPair{}
	pair.overMesh = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "via": "mesh"})
	}
	https := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pair.https.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "via": "https"})
	}))
	t.Cleanup(https.Close)
	dir, local, peer := meshlinktest.Dir(t), strings.Repeat("a", 64), strings.Repeat("b", 64)
	listener, err := meshlink.Listen(filepath.Join(dir, "hub.sock"), func(id string) bool { return id == local })
	if err != nil {
		t.Fatal(err)
	}
	owner := &http.Server{Handler: meshPeerHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pair.mesh.Add(1)
		data, _ := io.ReadAll(r.Body)
		if string(data) != meshCallBody || r.Header.Get("Authorization") != "Bearer caller-token" || r.Header.Get(nodePeerHopHeader) != "1" {
			t.Errorf("request changed: %s %s", r.URL.Path, data)
		}
		pair.overMesh(w, r)
	}))}
	go func() { _ = owner.Serve(listener) }()
	t.Cleanup(func() { _ = owner.Close() })
	meshlinktest.Daemon(t, filepath.Join(dir, "core.sock"), filepath.Join(dir, "hub.sock"), local, &pair.refuse)
	pair.hub = peerTestHub(t, "caller-token", map[string]string{"shell:nodeB": https.URL})
	pair.hub.meshRouter = meshlink.NewRouter(filepath.Join(dir, "core.sock"))
	if enable {
		pair.set(t, `{"mesh_command_routes":{"shell:nodeB":"`+peer+`"}}`)
	}
	return pair
}

func (p *meshPair) set(t *testing.T, settings string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/admin/api/settings", strings.NewReader(`{"settings":`+settings+`}`))
	r.Header.Set("Authorization", "Bearer caller-token")
	w := httptest.NewRecorder()
	p.hub.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
}

func (p *meshPair) call(t *testing.T, code int, text string, mesh, https int64) {
	t.Helper()
	w := peerTestCall(p.hub, meshCallBody, "caller-token", "")
	if w.Code != code || !strings.Contains(w.Body.String(), text) || p.mesh.Load() != mesh || p.https.Load() != https {
		t.Fatalf("code=%d mesh=%d https=%d body=%s", w.Code, p.mesh.Load(), p.https.Load(), w.Body)
	}
}

func TestMeshCommandRouteIsOptInAndRollsBack(t *testing.T) {
	pair := newMeshPair(t, false)
	pair.call(t, 200, `"via":"https"`, 0, 1)
	pair.set(t, `{"mesh_command_routes":{"shell:nodeB":"`+strings.Repeat("b", 64)+`"}}`)
	pair.call(t, 200, `"via":"mesh"`, 1, 1)
	pair.call(t, 200, `"owner_target":"shell:nodeB"`, 2, 1)
	pair.set(t, `{"mesh_command_routes":{}}`)
	pair.call(t, 200, `"via":"https"`, 2, 2)
}

func TestUnreachableMeshPeerFallsBackToHTTPS(t *testing.T) {
	pair := newMeshPair(t, true)
	pair.refuse.Store(true)
	pair.call(t, 200, `"via":"https"`, 0, 1)
	pair.call(t, 200, `"via":"https"`, 0, 2)
}

func TestLostMeshAnswerIsUnknownAndNeverReplayed(t *testing.T) {
	pair := newMeshPair(t, true)
	pair.overMesh = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	pair.call(t, http.StatusBadGateway, `"outcome":"unknown"`, 1, 0)
	pair.overMesh = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "500")
		_, _ = io.WriteString(w, `{"status":`)
	}
	pair.call(t, http.StatusBadGateway, `"outcome":"unknown"`, 2, 0)
}

func TestMeshPeersReachOnlyThePeerRoute(t *testing.T) {
	handler := meshPeerHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(nodePeerHopHeader) != "1" {
			t.Error("a mesh call could be forwarded again")
		}
	}))
	for path, want := range map[string]int{
		"/mcp": 200, "/mcp-relay/call": 200, "/mcp-relay/tools": 200, "/mcp-relay/job/x": 200, ownerReadPath: 200,
		"/admin/api/settings": 404, "/admin/api/node/drain": 404, "/queue/poll": 404, "/mcp-relay/poll/x": 404, "/": 404,
	} {
		for _, bearer := range []string{"", "Bearer x"} {
			r := httptest.NewRequest(http.MethodPost, path, nil)
			r.Header.Set("Authorization", bearer)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if expected := map[bool]int{true: 404, false: want}[bearer == ""]; w.Code != expected {
				t.Errorf("%s bearer=%q: %d", path, bearer, w.Code)
			}
		}
	}
}

func TestMeshCommandSettingsAndServiceRegistration(t *testing.T) {
	peer := strings.Repeat("b", 64)
	for _, bad := range []any{
		nil, "x", map[string]any{"nodeB": peer}, map[string]any{"shell:": peer}, map[string]any{"shell:b/c": peer},
		map[string]any{"shell:b": strings.ToUpper(peer)}, map[string]any{"shell:b": peer[1:]}, map[string]any{"shell:b": 7},
	} {
		if _, err := validateHubSettingValue(meshCommandRoutesKey, bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	once, changed := withMeshStreamService([]byte("a = 1\n[services]\nx = \"y\""), "/run/hub.sock")
	want := "a = 1\n[services]\nx = \"y\"\n[stream_services]\ngptadmin-hub = \"/run/hub.sock\"\n"
	if !changed || string(once) != want {
		t.Fatalf("%q", once)
	}
	if twice, changed := withMeshStreamService(once, "/other"); changed || string(twice) != want {
		t.Fatalf("%q", twice)
	}
}
