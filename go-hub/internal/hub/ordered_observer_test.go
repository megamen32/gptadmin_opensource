package hub

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

func recordOrderedStatus(t *testing.T, path, coordinator string, age time.Duration) {
	t.Helper()
	document := `{"roles":{"coordinator":{"owner_node_id":"` + coordinator + `"}},"owner_node_id":"` + coordinator + `"}`
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-age)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func waitForOrdered(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached before the deadline")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A status file nobody refreshes is a leftover, not an observation. A node
// whose observer is gone (package without the mesh tools, crashed daemon)
// must keep serving control writes instead of trusting a coordinator
// recorded hours ago.
func TestOrderedStaleStatusFileDoesNotFenceWrites(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	recordOrderedStatus(t, status, "other", 3*time.Hour)
	cfg := FromEnv()
	cfg.ConfigDir = t.TempDir()
	cfg.AuthMode = "legacy"
	s := &Server{cfg: cfg, ordered: &orderedControl{id: "local", statusFile: status}}
	if err := s.authWriteErrorLocked(); err != nil {
		t.Fatalf("stale coordinator fenced writes: %v", err)
	}
	if got := s.effectiveAuthMode(); got != "legacy" {
		t.Fatalf("stale coordinator changed the auth mode to %q", got)
	}
}

func TestOrderedFreshStatusFileStillFencesNonCoordinator(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	recordOrderedStatus(t, status, "other", 2*time.Second)
	cfg := FromEnv()
	cfg.ConfigDir = t.TempDir()
	cfg.AuthMode = "legacy"
	s := &Server{cfg: cfg, ordered: &orderedControl{id: "local", statusFile: status}}
	err := s.authWriteErrorLocked()
	if err == nil || !strings.Contains(err.Error(), "ordered writer is other") {
		t.Fatalf("fresh coordinator no longer fences writes: %v", err)
	}
}

// The daemon restarts under the hub's supervision. While it is unreachable,
// its last published view keeps fencing; an unreachable daemon alone must
// not open the write gate.
func TestOrderedUnavailableDaemonUsesFreshStatusFile(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	recordOrderedStatus(t, status, "other", time.Second)
	client, err := meshcore.New(filepath.Join(t.TempDir(), "missing.sock"))
	if err != nil {
		t.Fatal(err)
	}
	o := &orderedControl{id: "local", statusFile: status, mesh: client}
	if err := o.writable(); err == nil || !strings.Contains(err.Error(), "ordered writer is other") {
		t.Fatalf("unavailable daemon ignored the fresh status file: %v", err)
	}
}

// One iroh endpoint owns the node key. With a mesh socket the daemon runs
// the succession rounds; a second endpoint started with the same key only
// competes for the relay binding and leaves one of the two views deaf.
func TestOrderedObserverSelectionKeepsOneEndpoint(t *testing.T) {
	dir := t.TempDir()
	daemon := filepath.Join(dir, "meshd")
	if err := os.WriteFile(daemon, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPTADMIN_MESHD_BIN", daemon)
	if got := orderedProcesses(orderedConfig{MeshSocket: "/run/core.sock"}); len(got) != 1 || got[0] != "meshd" {
		t.Fatalf("mesh socket must select the daemon only: %v", got)
	}
	t.Setenv("GPTADMIN_MESHD_BIN", "")
	if got := orderedProcesses(orderedConfig{MeshSocket: "/run/core.sock"}); len(got) != 1 || got[0] != "mesh-node" {
		t.Fatalf("without the daemon the file observer stays the only endpoint: %v", got)
	}
	if got := orderedProcesses(orderedConfig{}); len(got) != 1 || got[0] != "mesh-node" {
		t.Fatalf("file-only installations must keep the file observer: %v", got)
	}
}

// A killed daemon leaves its socket file behind and a fresh daemon refuses
// that path. Only the socket of a daemon that no longer answers is removed.
func TestOrderedObserverRemovesOnlyStaleDaemonSocket(t *testing.T) {
	dir := shortSocketDir(t)
	stale := filepath.Join(dir, "core.sock")
	listener, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = listener.Close()
	live := filepath.Join(dir, "live.sock")
	serving, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	defer serving.Close()
	if second, err := net.Listen("unix", stale); err == nil {
		_ = second.Close()
		t.Fatal("test setup: the stale socket path unexpectedly accepts a listener")
	}

	removeStaleObserverSocket(stale)
	removeStaleObserverSocket(live)
	removeStaleObserverSocket(filepath.Join(dir, "missing.sock"))

	if _, err = os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale daemon socket was kept: %v", err)
	}
	if conn, err := net.Dial("unix", live); err != nil {
		t.Fatalf("live daemon socket was removed or no longer answers: %v", err)
	} else {
		_ = conn.Close()
	}
}

// The supervisor must bring the daemon back after it was killed hard: its
// socket file survives the kill, and a daemon that refuses an existing path
// would otherwise exit at once on every restart.
func TestOrderedSupervisorRestartsDaemonAfterForcedKill(t *testing.T) {
	// The stand-in daemon is a shell script; os.Process.Kill is the portable
	// way to hit the real one with SIGKILL.
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("a POSIX shell is needed to stand in for the daemon")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is needed to stand in for the daemon")
	}
	dir := shortSocketDir(t)
	socket := filepath.Join(dir, "core.sock")
	pidFile := filepath.Join(dir, "daemon.pid")
	daemon := filepath.Join(dir, "meshd")
	script := "#!/bin/sh\n" +
		"# Like the real daemon: refuse an existing socket path, then own it until killed.\n" +
		"[ -e \"$FAKE_DAEMON_SOCKET\" ] && exit 1\n" +
		"echo $$ > \"$FAKE_DAEMON_PID\"\n" +
		"exec python3 -c 'import socket,sys,time;s=socket.socket(socket.AF_UNIX);s.bind(sys.argv[1]);s.listen(1)\nwhile True: time.sleep(1)' \"$FAKE_DAEMON_SOCKET\"\n"
	if err := os.WriteFile(daemon, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPTADMIN_MESHD_BIN", daemon)
	t.Setenv("FAKE_DAEMON_SOCKET", socket)
	t.Setenv("FAKE_DAEMON_PID", pidFile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{}
	s.superviseOrdered(ctx, orderedConfig{MeshSocket: socket, ObserverConfig: filepath.Join(dir, "meshd.toml")})

	first := waitOrderedDaemonPid(t, pidFile, 0)
	waitOrderedDaemonSocket(t, socket)
	daemonProcess, err := os.FindProcess(first)
	if err != nil {
		t.Fatal(err)
	}
	if err = daemonProcess.Kill(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	second := waitOrderedDaemonPid(t, pidFile, first)
	if second == first {
		t.Fatalf("daemon pid %d was not replaced after the kill", first)
	}
	waitOrderedDaemonSocket(t, socket)
}

// shortSocketDir keeps socket paths inside the limit every platform has
// for UNIX domain sockets; t.TempDir() is too long on macOS.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "g")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func waitOrderedDaemonPid(t *testing.T, pidFile string, previous int) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err == nil && pid > 0 && pid != previous {
				return pid
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("daemon pid file %s did not name a new daemon", pidFile)
	return 0
}

func waitOrderedDaemonSocket(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", socket, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("daemon socket %s did not answer", socket)
}

func fakeMeshDaemon(t *testing.T, status map[string]json.RawMessage) (socket string, stop func()) {
	t.Helper()
	directory, err := os.MkdirTemp("", "g")
	if err != nil {
		t.Fatal(err)
	}
	socket = filepath.Join(directory, "core.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})}
	served := make(chan struct{})
	go func() {
		_ = server.Serve(listener)
		close(served)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			_ = server.Close()
			<-served
		})
	}
	t.Cleanup(func() {
		stop()
		_ = os.RemoveAll(directory)
	})
	return socket, stop
}

// The daemon is the only observer, so the hub republishes the view it applies
// into the status-file contract that file consumers read.
func TestOrderedStatusMirrorPublishesDaemonView(t *testing.T) {
	status := map[string]json.RawMessage{
		"epoch":         json.RawMessage(`3`),
		"since_ms":      json.RawMessage(`15`),
		"owner_node_id": json.RawMessage(`"mesh-a"`),
		"owners":        json.RawMessage(`{"coordinator":{"epoch":3,"owner_node_id":"mesh-a","since_ms":15}}`),
		"alive_table":   json.RawMessage(`{"mesh-a":{"status":"alive","priority":0},"mesh-b":{"status":"alive","priority":1}}`),
		"roster":        json.RawMessage(`{"version":5}`),
		"relay":         json.RawMessage(`"https://relay.example/"`),
	}
	socket, stop := fakeMeshDaemon(t, status)
	defer stop()
	client, err := meshcore.New(socket)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(socket), "owner-status.json")
	hub := &Server{cfg: FromEnv(), ordered: &orderedControl{id: "mesh-b", statusFile: path, mesh: client}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.mirrorOrderedStatus(ctx, 5*time.Millisecond, 30*time.Millisecond)
	waitForOrdered(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("mirrored status is not JSON: %v", err)
	}
	for _, key := range []string{"roles", "alive_table", "epoch", "since_ms", "owner_node_id"} {
		if _, ok := document[key]; !ok {
			t.Fatalf("mirrored status lacks %s: %s", key, raw)
		}
	}
	if _, ok := document["roster"]; ok {
		t.Fatalf("mirrored status must carry the leader view only: %s", raw)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mirrored status mode: %v %v", info, err)
	}
	fileOnly := &orderedControl{id: "mesh-b", statusFile: path}
	if err := fileOnly.writable(); err == nil || err.Error() != "ordered writer is mesh-a" {
		t.Fatalf("file consumers see another decision than the hub: %v", err)
	}
	if err := hub.ordered.writable(); err == nil {
		t.Fatal("hub view lost its fencing")
	}

	// An unchanged view is republished so its modification time keeps
	// proving that the observer is alive.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	waitForOrdered(t, func() bool {
		info, err := os.Stat(path)
		return err == nil && info.ModTime().After(before.ModTime())
	})
}

func TestOrderedStatusMirrorKeepsLastFileWhileDaemonIsGone(t *testing.T) {
	socket, stop := fakeMeshDaemon(t, map[string]json.RawMessage{
		"owners":      json.RawMessage(`{"coordinator":{"owner_node_id":"mesh-a"}}`),
		"alive_table": json.RawMessage(`{"mesh-a":{"status":"alive"}}`),
	})
	client, err := meshcore.New(socket)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(socket), "owner-status.json")
	hub := &Server{cfg: FromEnv(), ordered: &orderedControl{id: "mesh-b", statusFile: path, mesh: client}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.mirrorOrderedStatus(ctx, 5*time.Millisecond, 30*time.Millisecond)
	waitForOrdered(t, func() bool {
		raw, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(raw), "mesh-a")
	})
	stop()
	published, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if raw, _ := os.ReadFile(path); string(raw) != string(published) {
		t.Fatal("unreachable daemon replaced the last published view")
	}
}

func TestOrderedHealthzReportsLegacyCoordinatorAndMembership(t *testing.T) {
	status := filepath.Join(t.TempDir(), "owner-status.json")
	document := `{"roles":{"coordinator":{"owner_node_id":"mesh-local"}},"owner_node_id":"mesh-local",` +
		`"alive_table":{"mesh-local":{"status":"alive","priority":0},"mesh-other":{"status":"dead","priority":1}}}`
	if err := os.WriteFile(status, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := FromEnv()
	cfg.ConfigDir = t.TempDir()
	cfg.AuthMode = "legacy"
	s := &Server{cfg: cfg, ordered: &orderedControl{id: "mesh-local", statusFile: status, observer: "meshd"}}
	w := httptest.NewRecorder()
	s.healthz(w, httptest.NewRequest("GET", "/healthz", nil))
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	detail, _ := body["ordered"].(map[string]any)
	// A legacy-auth coordinator writes locally: ingress and update admission
	// must see the writer, in the same identity space on every node.
	if body["role"] != "writer" || body["node_id"] != "mesh-local" || body["writer_id"] != "mesh-local" {
		t.Fatalf("legacy coordinator healthz: %s", w.Body.String())
	}
	if detail["observer"] != "meshd" || detail["coordinator"] != "mesh-local" || detail["roster_member"] != true || detail["writable"] != true || detail["status_fresh"] != true {
		t.Fatalf("ordered diagnostics missing: %s", w.Body.String())
	}

	nonMember := filepath.Join(t.TempDir(), "owner-status.json")
	recordOrderedStatus(t, nonMember, "mesh-other", time.Second)
	s.ordered = &orderedControl{id: "mesh-local", statusFile: nonMember}
	w = httptest.NewRecorder()
	s.healthz(w, httptest.NewRequest("GET", "/healthz", nil))
	body = nil
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	detail, _ = body["ordered"].(map[string]any)
	if body["role"] != "reader" || body["writer_id"] != "mesh-other" || body["node_id"] != "mesh-local" {
		t.Fatalf("non-coordinator healthz: %s", w.Body.String())
	}
	if detail["roster_member"] != false || detail["writable"] != false || detail["write_error"] != "ordered writer is mesh-other" {
		t.Fatalf("non-member diagnostics missing: %s", w.Body.String())
	}
}
