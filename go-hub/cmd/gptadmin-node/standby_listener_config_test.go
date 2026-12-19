package main

import (
	"net"
	"testing"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func TestPreparedConfigPinsRealLoopbackListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := hub.Config{Addr: "127.0.0.1:0"}
	got := preparedListenerConfig(cfg, listener)
	if got.Addr != listener.Addr().String() || got.Addr == cfg.Addr {
		t.Fatalf("WebSocket owner callback would dial %q, want established listener %q", got.Addr, listener.Addr())
	}
}
