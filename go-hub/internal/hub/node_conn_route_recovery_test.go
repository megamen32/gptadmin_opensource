package hub

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A TCP ingress chooses its backend per connection, so a failed upgrade can
// leave an otherwise healthy reader attached to the wrong backend forever.
func TestNodeConnDialRecoversFromStickyReader(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			var rejected atomic.Int32
			reader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/in-flight" {
					close(started)
					select {
					case <-release:
						_, _ = io.WriteString(w, "retained")
					case <-r.Context().Done():
					}
					return
				}
				rejected.Add(1)
				if r.Header.Get("Authorization") != "Bearer fixture-node-key" {
					t.Error("member credential changed")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "{\"detail\":\"ordered coordinator required\"}")
			}))
			defer reader.Close()
			defer close(release)
			var accepted atomic.Int32
			writer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-node-key" || r.URL.Path != nodeConnConnectPath {
					t.Error("writer handshake changed its identity or endpoint")
				}
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer ws.CloseNow()
				accepted.Add(1)
				typ, body, err := ws.Read(ctx)
				if err == nil {
					_ = ws.Write(ctx, typ, body)
				}
			}))
			defer writer.Close()
			var useWriter atomic.Bool
			var dials atomic.Int32
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = nil
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				dials.Add(1)
				target := reader.Listener.Addr().String()
				if useWriter.Load() {
					target = writer.Listener.Addr().String()
				}
				return (&net.Dialer{}).DialContext(ctx, network, target)
			}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			active := make(chan error, 1)
			go func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://writer.example/in-flight", nil)
				if err != nil {
					active <- err
					return
				}
				response, err := client.Do(req)
				if err != nil {
					active <- err
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err == nil && string(body) != "retained" {
					err = fmt.Errorf("active response lost: %q", body)
				}
				active <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("active request not started")
			}

			ws, err := dialNodeConn(ctx, "http://writer.example", "fixture-node-key", client)
			if ws != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) {
				t.Fatalf("first handshake must be a side-effect-free refusal: ws=%v err=%v", ws != nil, err)
			}
			if rejected.Load() != 1 || dials.Load() != 2 {
				t.Fatalf("handshake was replayed: rejected=%d dials=%d", rejected.Load(), dials.Load())
			}
			useWriter.Store(true)
			ws, err = dialNodeConn(ctx, "http://writer.example", "fixture-node-key", client)
			if err != nil {
				t.Fatalf("fresh attempt remained on the demoted reader: %v", err)
			}
			defer ws.CloseNow()
			if err := ws.Write(ctx, websocket.MessageText, []byte("once")); err != nil {
				t.Fatal(err)
			}
			_, body, err := ws.Read(ctx)
			if err != nil || string(body) != "once" {
				t.Fatalf("writer channel did not work: %s %v", body, err)
			}
			if rejected.Load() != 1 || accepted.Load() != 1 || dials.Load() != 3 {
				t.Fatalf("wrong backend/attempt count: rejected=%d accepted=%d dials=%d", rejected.Load(), accepted.Load(), dials.Load())
			}
			select {
			case err := <-active:
				t.Fatalf("active request interrupted before release: %v", err)
			default:
			}
			release <- struct{}{}
			select {
			case err := <-active:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("retained active request did not complete")
			}
		})
	}
}
