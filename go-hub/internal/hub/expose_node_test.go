package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// exposeCaller is a full-access MCP caller. Its id makes the exposures it
// creates its own: another id is another owner.
func exposeCaller(id string) *http.Request {
	claims := map[string]any{"sub": id, "client_id": id, "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull}
	return requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "https://hub.test/mcp", nil), claims)
}

// exposeStand is a writer with one enrolled member. The service under test
// listens only on the member's loopback, so the Hub cannot dial it directly.
type exposeStand struct {
	writer *Server
	web    *httptest.Server // the writer's real HTTP surface
	port   int              // the member-side service port
}

func newExposeStand(t *testing.T, service http.Handler) *exposeStand {
	t.Helper()
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
	t.Setenv("HUB_PUBLIC_URL", "https://hub.test")
	backend := httptest.NewServer(service)
	t.Cleanup(backend.Close)
	u, _ := url.Parse(backend.URL)
	port, _ := strconv.Atoi(u.Port())

	writer := nodeConnWriterNode(t, "writer")
	writer.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
	key := strings.Repeat("w", 32)
	member := &nodeMember{NodeID: "edge", Name: "shell:edge", KeyHash: hashNodeSecret(key), OutboundWS: true,
		State: nodeStateReady, LeaseExpires: time.Now().Add(time.Minute), Endpoints: []string{"http://127.0.0.1:1"}}
	writer.membership.Nodes[member.NodeID] = member
	writer.rebuildMembershipRoutes()
	web := httptest.NewServer(writer.Handler())
	t.Cleanup(web.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	owner := New(Config{ConfigDir: t.TempDir()})
	t.Cleanup(func() { _ = owner.Close() })
	ws, _, err := websocket.Dial(ctx, nodeConnDialURL(web.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	// The member serves tickets with the production handler of its dial loop.
	go owner.nodeConnServeLoop(ctx, ws, owner.nodeConnAttach(web.URL, key, web.Client()))
	waitForNodeConn(t, writer, member.Name)
	return &exposeStand{writer: writer, web: web, port: port}
}

// create issues a public exposure of the member-side service for one caller.
func (st *exposeStand) create(t *testing.T, caller *http.Request) map[string]any {
	t.Helper()
	out, status := st.writer.exposeForRequest(caller, map[string]any{"action": "create", "target": "edge", "port": st.port, "private": false})
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, out)
	}
	return out
}

// exposeLinkHost is the origin a browser sends for an issued exposure URL.
func exposeLinkHost(link string) string {
	return strings.TrimSuffix(strings.TrimPrefix(link, "https://"), "/")
}

// get fetches an exposure URL the way a browser does: the writer's listener,
// the exposure origin in the Host header.
func (st *exposeStand) get(ctx context.Context, link string) (int, string, error) {
	u, _ := url.Parse(link)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, st.web.URL+u.RequestURI(), nil)
	req.Host = u.Host
	resp, err := st.web.Client().Do(req)
	if err != nil {
		return 0, "", err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(body), err
}

func TestExposeReachesServiceOnRemoteNodeIncludingWebSocket(t *testing.T) {
	stand := newExposeStand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			typ, data, err := c.Read(r.Context())
			if err == nil {
				_ = c.Write(r.Context(), typ, append([]byte("echo:"), data...))
			}
			return
		}
		_, _ = w.Write([]byte("edge service " + r.URL.Path))
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	link := stand.create(t, exposeCaller("owner"))["url"].(string)
	host := exposeLinkHost(link)

	status, body, err := stand.get(ctx, link+"page")
	if err != nil || status != http.StatusOK || body != "edge service /page" {
		t.Fatalf("tunnel response %d %q %v", status, body, err)
	}

	wsURL := "ws" + strings.TrimPrefix(stand.web.URL, "http") + "/sock"
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{Host: host})
	if err != nil {
		t.Fatalf("websocket through exposure: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	_, data, err := c.Read(ctx)
	if err != nil || string(data) != "echo:hi" {
		t.Fatalf("websocket echo %q %v", data, err)
	}
}

func TestExposeRevokeByAnotherCallerLeavesRemoteStreamAlone(t *testing.T) {
	release, begun := make(chan struct{}), make(chan struct{}, 1)
	stand := newExposeStand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			_, _ = w.Write([]byte("edge service " + r.URL.Path))
			return
		}
		_, _ = w.Write([]byte("begin"))
		w.(http.Flusher).Flush()
		begun <- struct{}{}
		<-release
		_, _ = w.Write([]byte("end"))
	}))
	out := stand.create(t, exposeCaller("owner"))
	link, id := out["url"].(string), out["id"].(string)
	revoke := func(caller, grant string) (map[string]any, int) {
		return stand.writer.exposeForRequest(exposeCaller(caller), map[string]any{"action": "revoke", "id": grant})
	}

	// One stream from the owner's service is open through the exposure.
	type answer struct {
		status int
		body   string
		err    error
	}
	stream := make(chan answer, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, stand.web.URL+"/stream", nil)
		req.Host = exposeLinkHost(link)
		resp, err := stand.web.Client().Do(req)
		if err != nil {
			stream <- answer{err: err}
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		stream <- answer{resp.StatusCode, string(body), err}
	}()
	select {
	case <-begun:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream never reached the service")
	}

	// Another caller with the same tool access knows the id. It neither
	// revokes the grant nor interrupts the owner's open stream.
	if res, status := revoke("other", id); status != http.StatusNotFound {
		t.Errorf("revoke by another caller: %d %v, want 404", status, res)
	}
	close(release)
	if got := <-stream; got.err != nil || got.status != http.StatusOK || got.body != "beginend" {
		t.Errorf("another caller's revoke changed the owner's stream: %+v", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if status, body, err := stand.get(ctx, link+"page"); err != nil || status != http.StatusOK || body != "edge service /page" {
		t.Errorf("exposure after another caller's revoke: %d %q %v", status, body, err)
	}
	if res, status := revoke("owner", id); status != http.StatusOK || res["status"] != "revoked" {
		t.Errorf("owner revoke: %d %v", status, res)
	}
	if status, _, _ := stand.get(ctx, link); status != http.StatusNotFound {
		t.Errorf("revoked exposure still answers %d", status)
	}
	if res, status := revoke("owner", "missing"); status != http.StatusNotFound {
		t.Errorf("revoke of an unknown id: %d %v, want 404", status, res)
	}
}
