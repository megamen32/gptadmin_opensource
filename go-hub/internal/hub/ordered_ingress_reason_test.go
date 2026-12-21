package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

var errTest = errors.New("recorded failure")

func ingressRequest(peer string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, localIngressReadinessPath+"?role=coordinator&peer="+peer, nil)
	r.RemoteAddr = "127.0.0.1:4000"
	return r
}

// A bare 403 cannot be acted on. The reason separates a writer that is
// restarting, unreachable, fenced, behind this reader or merely still returning.
func TestOrderedIngressRefusalNamesReason(t *testing.T) {
	client, err := meshcore.New(filepath.Join(t.TempDir(), "missing.sock"))
	if err != nil {
		t.Fatal(err)
	}
	serve := func(ordered *orderedControl, peer string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		(&Server{ordered: ordered}).withLocalIngressReadiness(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(w, ingressRequest(peer))
		return w
	}
	for _, tc := range []struct {
		name, peer, want string
		mesh             *meshcore.Client
	}{
		{name: "no observer", peer: "writer", want: "observer_unavailable"},
		{name: "no mirror and no daemon", peer: "writer", mesh: client, want: "mirror_untrusted"},
		{name: "roster resolver without a peer parameter", peer: "", mesh: client, want: "mirror_untrusted"},
	} {
		w := serve(&orderedControl{id: "reader", statusFile: filepath.Join(t.TempDir(), "absent-status"), mesh: tc.mesh}, tc.peer)
		if reason := w.Header().Get("X-GPTAdmin-Writer-Reason"); w.Code != http.StatusForbidden || reason != tc.want {
			t.Fatalf("%s: status %d reason %q, want 403 %q", tc.name, w.Code, reason, tc.want)
		}
	}
}

func TestOrderedDestinationFenceNamesReason(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for expected, want := range map[string]string{"": "", "other": "writer_changed", "reader": "writer_not_writable", "independent": "independent_mode_refused"} {
		s := &Server{ordered: &orderedControl{id: "reader"}}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/mcp-relay/call", strings.NewReader(`{"target":"hub","tool":"expose_service","arguments":{"action":"list"}}`))
		if expected != "" {
			r.Header.Set("X-GPTAdmin-Expected-Writer", expected)
		}
		s.withLocalIngressReadiness(next).ServeHTTP(w, r)
		var reason string
		if w.Code == http.StatusNoContent {
			if want != "" {
				t.Fatalf("expected %q: admitted, want refusal %q", expected, want)
			}
			continue
		}
		var body map[string]any
		if w.Code != http.StatusServiceUnavailable || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
			body["detail"] != "ordered writer changed" || body["executed"] != false {
			t.Fatalf("expected %q: status %d body %s", expected, w.Code, w.Body.String())
		}
		reason, _ = body["reason"].(string)
		if reason != want {
			t.Fatalf("expected %q: reason %q, want %q", expected, reason, want)
		}
	}
}

// Pure decisions over recorded observations: no clock, files or network.
func TestOrderedIngressPureDecisionsNameTheRefusal(t *testing.T) {
	view := func(owner string, members ...string) meshRoleView {
		live := meshRoleView{Roles: map[string]struct {
			Owner string `json:"owner_node_id"`
		}{"coordinator": {Owner: owner}}, Candidates: map[string]json.RawMessage{}}
		for _, member := range members {
			live.Candidates[member] = json.RawMessage(`{}`)
		}
		return live
	}
	for _, tc := range []struct {
		name                   string
		mirror, live           meshRoleView
		mirrorErr, liveErr     error
		fresh                  bool
		self                   string
		wantWriter, wantReason string
	}{
		{name: "agreement", mirror: view("a", "a", "b"), live: view("a", "a", "b"), fresh: true, self: "b", wantWriter: "a"},
		{name: "mirror past freshness", mirror: view("a", "a", "b"), live: view("a", "a", "b"), self: "b", wantReason: "mirror_untrusted"},
		{name: "mirror unreadable", mirror: view("a", "a", "b"), mirrorErr: errTest, live: view("a", "a", "b"), fresh: true, self: "b", wantReason: "mirror_untrusted"},
		{name: "mesh status failed", mirror: view("a", "a", "b"), live: view("a", "a", "b"), liveErr: errTest, fresh: true, self: "b", wantReason: "mesh_view_unavailable"},
		{name: "live view left the mirror", mirror: view("a", "a", "b"), live: view("b", "a", "b"), fresh: true, self: "b", wantReason: "coordinator_in_transition"},
		{name: "local node missing", mirror: view("a", "a"), live: view("a", "a"), fresh: true, self: "b", wantReason: "node_not_in_view"},
		{name: "coordinator missing", mirror: view("a", "b"), live: view("a", "b"), fresh: true, self: "b", wantReason: "node_not_in_view"},
		{name: "no coordinator", mirror: view("", "a", "b"), live: view("", "a", "b"), fresh: true, self: "b", wantReason: "no_coordinator"},
	} {
		writer, reason := trustedCoordinator(tc.mirror, tc.live, tc.mirrorErr, tc.liveErr, tc.fresh, tc.self)
		if writer != tc.wantWriter || reason != tc.wantReason {
			t.Fatalf("%s: coordinator %q reason %q, want %q %q", tc.name, writer, reason, tc.wantWriter, tc.wantReason)
		}
	}
	reader := orderedObservation{Node: "b", Writer: "a", Generation: 7, Digest: "d", Receipts: "r"}
	writer := orderedObservation{Node: "a", Writer: "a", Generation: 7, Digest: "d", Receipts: "r", Writable: true}
	for _, tc := range []struct {
		name, want  string
		local, peer orderedObservation
	}{
		{name: "agreement", local: reader, peer: writer},
		{name: "observation missing", local: orderedObservation{}, peer: writer, want: "observation_missing"},
		{name: "same node", local: writer, peer: writer, want: "same_node"},
		{name: "two coordinators", local: reader, peer: orderedObservation{Node: "c", Writer: "c", Generation: 7, Writable: true}, want: "coordinator_disagreement"},
		{name: "peer still starting", local: reader, peer: orderedObservation{Node: "a", Writer: "a", Generation: 7, Digest: "d", Receipts: "r"}, want: "no_single_writer"},
		{name: "two writers", local: orderedObservation{Node: "b", Writer: "a", Generation: 7, Writable: true}, peer: writer, want: "no_single_writer"},
		{name: "generation unknown", local: orderedObservation{Node: "b", Writer: "a"}, peer: orderedObservation{Node: "a", Writer: "a", Writable: true}, want: "generation_unknown"},
		{name: "writer behind", local: orderedObservation{Node: "b", Writer: "a", Generation: 8, Digest: "d", Receipts: "r"}, peer: writer, want: "writer_behind"},
		{name: "divergent authority", local: orderedObservation{Node: "b", Writer: "a", Generation: 7, Digest: "other", Receipts: "r"}, peer: writer, want: "divergent_authority"},
	} {
		if got := agreementRefusal(tc.local, tc.peer); got != tc.want {
			t.Fatalf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
	if agreedWriter(reader, writer) != "a" || agreedWriter(writer, reader) != "a" || agreedWriter(reader, orderedObservation{}) != "" {
		t.Fatal("agreement must still name the writable coordinator only")
	}
}

// A restarted Hub is admitted only with a fresh mirror, so it republishes the
// observer's view itself instead of waiting for the periodic republish.
func TestOrderedRepublishRefreshesAStaleMirrorBeforeTheHubAnswers(t *testing.T) {
	socket, stop := fakeMeshDaemon(t, map[string]json.RawMessage{
		"roster":      (&ingressMesh{roster: []string{"mesh-a", "mesh-b"}}).signedView(),
		"owners":      json.RawMessage(`{"coordinator":{"owner_node_id":"mesh-a"}}`),
		"alive_table": json.RawMessage(`{"mesh-a":{"status":"alive"},"mesh-b":{"status":"alive"}}`),
	})
	defer stop()
	client, err := meshcore.New(socket)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(socket), "stale-status.json")
	stale := time.Now().Add(-2 * orderedStatusFreshness)
	if err := os.WriteFile(path, []byte(`{"roles":{"coordinator":{"owner_node_id":"mesh-a"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}
	hub := &Server{ordered: &orderedControl{id: "mesh-b", statusFile: path, mesh: client}}
	if _, reason := hub.ordered.liveWriterCause(context.Background()); reason != "mirror_untrusted" {
		t.Fatalf("stale mirror admitted: reason %q", reason)
	}
	hub.republishOrderedView(context.Background(), time.Second)
	if writer, reason := hub.ordered.liveWriterCause(context.Background()); writer != "mesh-a" {
		t.Fatalf("restarted Hub still refused: writer %q reason %q", writer, reason)
	}
}

func TestOrderedRepublishKeepsTheLastFileWhenTheDaemonIsSilent(t *testing.T) {
	client, err := meshcore.New(filepath.Join(t.TempDir(), "missing.sock"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(path, []byte("last view"), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := &Server{ordered: &orderedControl{id: "reader", statusFile: path, mesh: client}}
	started := time.Now()
	hub.republishOrderedView(context.Background(), 200*time.Millisecond)
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "last view" || time.Since(started) > 3*time.Second {
		t.Fatalf("silent daemon changed the mirror or stalled startup: %q %v after %s", raw, err, time.Since(started))
	}
}
