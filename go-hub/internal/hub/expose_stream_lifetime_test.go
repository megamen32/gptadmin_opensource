package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Test the browser-facing stream over the real writer/member transport.
func TestExposeActiveStreamClosesOnRevokeAndExpiry(t *testing.T) {
	for _, mode := range []string{"local-revoke", "local-expiry", "remote-revoke", "remote-expiry"} {
		t.Run(mode, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			service := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("begin"))
				w.(http.Flusher).Flush()
				<-release
			})
			var stand *exposeStand
			if mode == "local-revoke" || mode == "local-expiry" {
				t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
				backend := httptest.NewServer(service)
				t.Cleanup(backend.Close)
				u, _ := url.Parse(backend.URL)
				port, _ := strconv.Atoi(u.Port())
				server := &Server{}
				server.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
				server.localExecutors = map[string]map[string]string{"shell:edge": {"server_id": "edge"}}
				web := httptest.NewServer(server.withExposeIngress(http.NotFoundHandler()))
				t.Cleanup(web.Close)
				stand = &exposeStand{writer: server, web: web, port: port}
			} else {
				stand = newExposeStand(t, service)
			}
			args := map[string]any{"action": "create", "target": "edge", "port": stand.port, "private": false}
			if mode == "local-expiry" || mode == "remote-expiry" {
				args["ttl_seconds"] = 1
			}
			out, status := stand.writer.exposeForRequest(exposeCaller("owner"), args)
			if status != http.StatusOK {
				t.Fatalf("create: %d %v", status, out)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, stand.web.URL+"/stream", nil)
			req.Host = exposeLinkHost(out["url"].(string))
			resp, err := stand.web.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			prefix := make([]byte, len("begin"))
			if _, err := io.ReadFull(resp.Body, prefix); err != nil || string(prefix) != "begin" {
				t.Fatalf("stream start %q: %v", prefix, err)
			}
			if mode == "local-revoke" || mode == "remote-revoke" {
				if result, status := stand.writer.exposeForRequest(exposeCaller("owner"), map[string]any{"action": "revoke", "id": out["id"]}); status != http.StatusOK {
					t.Fatalf("revoke: %d %v", status, result)
				}
			}
			closed := make(chan error, 1)
			go func() { _, err := io.Copy(io.Discard, resp.Body); closed <- err }()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Fatal("active browser stream remained open")
			}
		})
	}
}

func TestExposeActiveWebSocketClosesOnRevoke(t *testing.T) {
	t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(backend.Close)
	u, _ := url.Parse(backend.URL)
	port, _ := strconv.Atoi(u.Port())
	server := &Server{}
	server.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
	server.localExecutors = map[string]map[string]string{"shell:edge": {"server_id": "edge"}}
	web := httptest.NewServer(server.withExposeIngress(http.NotFoundHandler()))
	t.Cleanup(web.Close)
	out, status := server.exposeForRequest(exposeCaller("owner"), map[string]any{"action": "create", "target": "edge", "port": port, "private": false})
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+web.URL[len("http"):]+"/socket", &websocket.DialOptions{Host: exposeLinkHost(out["url"].(string))})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, status := server.exposeForRequest(exposeCaller("owner"), map[string]any{"action": "revoke", "id": out["id"]}); status != http.StatusOK {
		t.Fatalf("revoke: %d", status)
	}
	_, _, err = conn.Read(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("websocket did not close promptly: %v", err)
	}
}
