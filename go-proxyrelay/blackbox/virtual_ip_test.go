//go:build virtualip

package blackbox_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-proxyrelay/internal/relay"
)

func TestDisconnectedVirtualIP(t *testing.T) {
	const source, target = "203.0.113.10", "203.0.113.10:8080"
	for _, tc := range []struct{ name, profile, agent, address string }{
		{"denied peer", "203.0.113.10", "peer-b", target},
		{"wrong receiver", source, "peer-c", target},
		{"wrong address", source, "peer-b", "203.0.113.10:8080"},
		{"wrong port", source, "peer-b", "203.0.113.10:8081"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := newVirtualPair(t, tc.profile, tc.agent, tc.address)
			pair.requireDenied(t)
		})
	}
	t.Run("HTTP round trip", func(t *testing.T) {
		pair := newVirtualPair(t, source, "peer-b", target)
		pair.requireOpen(t)
		const payload = "hello from peer A"
		request, err := http.NewRequest(http.MethodPost, "http://"+target+"/echo", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		if err := request.Write(&wire); err != nil {
			t.Fatal(err)
		}
		got, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(pair.exchange(t, true, wire.Bytes(), relay.FrameData))))
		if err != nil {
			t.Fatal(err)
		}
		defer got.Body.Close()
		if got.Host != target || got.Method != "POST" || got.URL.Path != "/echo" {
			t.Fatalf("unexpected request: %v", got)
		}
		response := httptest.NewRecorder()
		if _, err := io.Copy(response, got.Body); err != nil {
			t.Fatal(err)
		}
		wire.Reset()
		if err := response.Result().Write(&wire); err != nil {
			t.Fatal(err)
		}
		reply, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(pair.exchange(t, false, wire.Bytes(), relay.FrameData))), request)
		if err != nil {
			t.Fatal(err)
		}
		defer reply.Body.Close()
		body, err := io.ReadAll(reply.Body)
		if err != nil || reply.StatusCode != 200 || string(body) != payload {
			t.Fatalf("response %s %q: %v", reply.Status, body, err)
		}
	})
	t.Run("signed byte budget", func(t *testing.T) {
		pair := newVirtualPair(t, source, "peer-b", target)
		pair.requireOpen(t)
		full := bytes.Repeat([]byte{'x'}, 1024)
		if !bytes.Equal(pair.exchange(t, true, full, relay.FrameData), full) {
			t.Fatal("boundary payload lost")
		}
		pair.exchange(t, false, []byte{'!'}, relay.FrameReset)
	})
}
