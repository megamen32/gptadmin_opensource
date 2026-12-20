package tlsownership

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// This deliberately does not instantiate FRP, BezHook or MeshD. It is the
// reference transport contract to run against each product adapter.
func TestTLSKeysStayAtOriginOnOpaqueRelay(t *testing.T) {
	const input = "demo-opaque-mcp-argument"
	const output = "demo-opaque-mcp-result"
	request := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"fixture","arguments":{"value":"` + input + `"}}}`
	reply := `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"` + output + `"}]}}`
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if r.TLS == nil || r.Method != http.MethodPost || r.URL.Path != "/mcp" || err != nil || string(raw) != request {
			http.Error(w, "unexpected origin request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer origin.Close()

	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	type relayResult struct {
		up, down []byte
		err      error
	}
	done := make(chan relayResult, 1)
	go func() {
		client, err := front.Accept()
		if err != nil {
			done <- relayResult{err: err}
			return
		}
		defer client.Close()
		backend, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), 2*time.Second)
		if err != nil {
			done <- relayResult{err: err}
			return
		}
		defer backend.Close()
		deadline := time.Now().Add(5 * time.Second)
		_ = client.SetDeadline(deadline)
		_ = backend.SetDeadline(deadline)
		var up, down bytes.Buffer
		var wg sync.WaitGroup
		move := func(dst, src net.Conn, buf *bytes.Buffer) {
			defer wg.Done()
			_, _ = io.Copy(dst, io.TeeReader(src, buf))
			_ = dst.(*net.TCPConn).CloseWrite()
		}
		wg.Add(2)
		go move(backend, client, &up)
		go move(client, backend, &down)
		wg.Wait()
		done <- relayResult{up: up.Bytes(), down: down.Bytes()}
	}()

	transport := origin.Client().Transport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Post("https://"+front.Addr().String()+"/mcp", "application/json", strings.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if readErr != nil || response.StatusCode != 200 || string(raw) != reply {
		t.Fatalf("unexpected MCP response: status=%d body=%q readErr=%v", response.StatusCode, raw, readErr)
	}
	if response.TLS == nil || len(response.TLS.VerifiedChains) == 0 || len(response.TLS.PeerCertificates) == 0 ||
		!response.TLS.PeerCertificates[0].Equal(origin.Certificate()) {
		t.Fatal("client did not authenticate the owned origin")
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		for _, data := range [][]byte{got.up, got.down} {
			if len(data) == 0 || bytes.Contains(data, []byte(input)) || bytes.Contains(data, []byte(output)) {
				t.Fatal("relay must see nonempty TLS records, not MCP arguments/results")
			}
		}
	case <-time.After(6 * time.Second):
		t.Fatal("relay did not finish")
	}
}
