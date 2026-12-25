package meshlink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/meshlink/meshlinktest"
)

var peerA, peerB = strings.Repeat("a", 64), strings.Repeat("b", 64)

func serveHub(t *testing.T, socket string, handler http.HandlerFunc) {
	t.Helper()
	listener, err := Listen(socket, func(peer string) bool { return peer == peerA })
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func post(t *testing.T, ctx context.Context, body string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mesh-peer.invalid/call", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestRequestCrossesTheMeshOnceWithoutLoopbackIdentity(t *testing.T) {
	dir := meshlinktest.Dir(t)
	hub, daemon := filepath.Join(dir, "hub"), filepath.Join(dir, "daemon")
	var executed atomic.Int64
	serveHub(t, hub, func(w http.ResponseWriter, r *http.Request) {
		executed.Add(1)
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || host != "mesh-"+peerA || net.ParseIP(host) != nil {
			t.Errorf("remote address %q", r.RemoteAddr)
		}
		_, _ = io.Copy(w, r.Body)
	})
	opens := meshlinktest.Daemon(t, daemon, hub, peerA, new(atomic.Bool))
	router, large := NewRouter(daemon), strings.Repeat("x", 400<<10)
	response, err := router.Do(post(t, t.Context(), large), peerB, 5*time.Second, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, err := io.ReadAll(response.Body); err != nil || string(body) != large {
		t.Fatalf("echo: %d bytes, %v", len(body), err)
	}
	if executed.Load() != 1 || opens.Load() != 1 || router.Stats()[peerB].Delivered != 1 {
		t.Fatalf("executed=%d opens=%d stats=%+v", executed.Load(), opens.Load(), router.Stats())
	}
	path, err := router.Path(t.Context(), peerB)
	if err != nil || path == nil || path.Kind != "relay" || path.RTTMs != 42 {
		t.Fatalf("path=%+v err=%v", path, err)
	}
}

func TestUnopenedStreamIsSafeToReroute(t *testing.T) {
	dir := meshlinktest.Dir(t)
	hub, daemon := filepath.Join(dir, "hub"), filepath.Join(dir, "daemon")
	serveHub(t, hub, func(http.ResponseWriter, *http.Request) { t.Error("refused stream reached the Hub") })
	refuse := new(atomic.Bool)
	refuse.Store(true)
	opens := meshlinktest.Daemon(t, daemon, hub, peerA, refuse)
	router := NewRouter(daemon)
	for range 3 {
		_, err := router.Do(post(t, t.Context(), "x"), peerB, time.Second, func() { t.Error("nothing was opened") })
		if !errors.Is(err, ErrNotOpened) {
			t.Fatalf("err=%v", err)
		}
	}
	// A peer known to be down costs later commands no opening attempt.
	if stats := router.Stats()[peerB]; opens.Load() != 1 || stats.Fallback != 3 || !stats.Down {
		t.Fatalf("opens=%d stats=%+v", opens.Load(), stats)
	}
	if _, err := NewRouter(filepath.Join(dir, "absent")).Do(post(t, t.Context(), "x"), peerB, time.Second, func() {}); !errors.Is(err, ErrNotOpened) {
		t.Fatalf("absent daemon: %v", err)
	}
}

func TestLostAnswerIsNeverReportedAsUnsent(t *testing.T) {
	dir := meshlinktest.Dir(t)
	hub, daemon := filepath.Join(dir, "hub"), filepath.Join(dir, "daemon")
	var executed atomic.Int64
	serveHub(t, hub, func(http.ResponseWriter, *http.Request) {
		executed.Add(1)
		panic(http.ErrAbortHandler)
	})
	meshlinktest.Daemon(t, daemon, hub, peerA, new(atomic.Bool))
	router, sent := NewRouter(daemon), false
	_, err := router.Do(post(t, t.Context(), "x"), peerB, time.Second, func() { sent = true })
	if err == nil || errors.Is(err, ErrNotOpened) || !sent || executed.Load() != 1 {
		t.Fatalf("err=%v sent=%v executed=%d", err, sent, executed.Load())
	}
}

func TestListenerRejectsUnknownPeersWithoutBlockingOthers(t *testing.T) {
	socket := filepath.Join(meshlinktest.Dir(t), "hub")
	serveHub(t, socket, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	send := func(preface string) string {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(conn, preface+"GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		body, _ := io.ReadAll(conn)
		return string(body)
	}
	silent, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	for _, preface := range []string{
		fmt.Sprintf("{\"peer\":%q,\"service\":%q}\n", peerB, Service),
		fmt.Sprintf("{\"peer\":%q,\"service\":\"other\"}\n", peerA),
		"{}\n", "",
	} {
		if got := send(preface); got != "" {
			t.Fatalf("preface %q answered %q", preface, got)
		}
	}
	if got := send(fmt.Sprintf("{\"peer\":%q,\"service\":%q}\n", peerA, Service)); !strings.HasSuffix(got, "ok") {
		t.Fatalf("enrolled peer got %q", got)
	}
}

func TestAdmissionProbesOnceAfterTheDelay(t *testing.T) {
	now := time.Unix(1000, 0)
	down := opened(peerState{}, now, errors.New("no route"))
	for _, test := range []struct {
		name        string
		state       peerState
		now         time.Time
		open, probe bool
	}{
		{"fresh", peerState{}, now, true, false},
		{"just failed", down, now, false, false},
		{"after delay", down, now.Add(RetryAfter), false, true},
		{"already probing", peerState{Stats: down.Stats, retryAt: down.retryAt, probing: true}, now.Add(RetryAfter), false, false},
		{"recovered", opened(down, now, nil), now, true, false},
	} {
		if open, probe := admission(test.state, test.now); open != test.open || probe != test.probe {
			t.Errorf("%s: open=%v probe=%v", test.name, open, probe)
		}
	}
}
