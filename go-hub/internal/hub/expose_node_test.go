package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestExposeReachesServiceOnRemoteNodeIncludingWebSocket(t *testing.T) {
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
	t.Setenv("HUB_PUBLIC_URL", "https://hub.test")
	writer := nodeConnWriterNode(t, "writer")
	writer.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
	key := strings.Repeat("w", 32)
	member := &nodeMember{NodeID: "edge", Name: "shell:edge", KeyHash: hashNodeSecret(key), OutboundWS: true,
		State: nodeStateReady, LeaseExpires: time.Now().Add(time.Minute), Endpoints: []string{"http://127.0.0.1:1"}}
	writer.membership.Nodes[member.NodeID] = member
	writer.rebuildMembershipRoutes()
	web := httptest.NewServer(writer.Handler())
	defer web.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// The service only exists on the member's loopback; the Hub cannot dial it.
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer service.Close()
	su, _ := url.Parse(service.URL)

	owner := New(Config{ConfigDir: t.TempDir()})
	defer owner.Close()
	ws, _, err := websocket.Dial(ctx, nodeConnDialURL(web.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	go owner.nodeConnServeLoop(ctx, ws, func(ctx context.Context, spec string) {
		owner.attachNodeStream(ctx, web.URL, key, web.Client(), spec)
	})
	waitForNodeConn(t, writer, member.Name)

	port := 0
	for _, c := range su.Port() {
		port = port*10 + int(c-'0')
	}
	out, status := writer.exposeForRequest(httptest.NewRequest("POST", "https://hub.test/mcp", nil),
		map[string]any{"action": "create", "target": "edge", "port": port, "private": false})
	if status != 200 {
		t.Fatalf("create: %d %v", status, out)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(out["url"].(string), "https://"), "/")

	req, _ := http.NewRequestWithContext(ctx, "GET", web.URL+"/page", nil)
	req.Host = host
	resp, err := web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "edge service /page" {
		t.Fatalf("tunnel response %d %q", resp.StatusCode, body)
	}

	wsURL := "ws" + strings.TrimPrefix(web.URL, "http") + "/sock"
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
