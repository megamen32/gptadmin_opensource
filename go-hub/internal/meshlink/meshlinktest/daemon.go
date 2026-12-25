// Package meshlinktest stands in for a pair of meshd processes in tests.
package meshlinktest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
)

// Dir is a short private directory: a Unix socket path is limited to about a
// hundred bytes, which t.TempDir exceeds on a CI runner.
func Dir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mesh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// Daemon answers the local meshd API on socket. Streams reach the Hub socket
// target as if peer had opened them; while refuse is set the peer cannot be
// reached. The result counts the opening attempts.
func Daemon(t *testing.T, socket, target, peer string, refuse *atomic.Bool) *atomic.Int64 {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	opens := new(atomic.Int64)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answer(conn, target, peer, refuse, opens)
		}
	}()
	return opens
}

func answer(conn net.Conn, target, peer string, refuse *atomic.Bool, opens *atomic.Int64) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if request.URL.Path == "/v1/path" {
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+`{"path":{"kind":"relay","remote":"https://relay.example/","rtt_ms":42}}`)
		return
	}
	opens.Add(1)
	hub, err := net.Dial("unix", target)
	if err != nil || refuse.Load() {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n{}")
		return
	}
	defer hub.Close()
	_, _ = fmt.Fprintf(hub, "{\"peer\":%q,\"service\":%q}\n", peer, request.URL.Query().Get("service"))
	_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n\r\n")
	go func() { _, _ = io.Copy(hub, reader); _ = hub.Close() }()
	_, _ = io.Copy(conn, hub)
}
