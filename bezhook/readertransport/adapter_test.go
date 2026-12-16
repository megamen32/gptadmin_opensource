package readertransport_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fatedier/frp/client/proxy"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/msg"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	libio "github.com/fatedier/golib/io"
	"github.com/megamen32/gptadmin/bezhook/readertransport"
)

func TestFRPPluginOwnedListener(t *testing.T) {
	if (readertransport.UntrustedAddr{}).String() != "reader-untrusted" {
		t.Fatal("Hub provenance contract changed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := readertransport.Listen(ctx, "reader-test")
	if err != nil {
		t.Fatal(err)
	}
	type provenanceKey struct{}
	server := &http.Server{ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		_, typed := c.RemoteAddr().(readertransport.UntrustedAddr)
		return context.WithValue(ctx, provenanceKey{}, typed)
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(provenanceKey{}) != true {
			http.Error(w, "provenance missing", 500)
			return
		}
		_, _ = io.WriteString(w, r.RemoteAddr)
	})}
	go server.Serve(listener)
	defer server.Close()
	cfg := &v1.HTTPProxyConfig{}
	cfg.Name = "reader-test"
	cfg.Type = "http"
	cfg.Plugin.Type = readertransport.PluginType
	cfg.Transport.UseEncryption = true
	cfg.Transport.UseCompression = true
	common := &v1.ClientCommonConfig{}
	common.Auth.Token = "fixture-token"
	p := proxy.NewProxy(ctx, cfg, common, []byte(common.Auth.Token), nil, nil, "")
	if p == nil {
		t.Fatal("FRP proxy absent")
	}
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	do := func(src string) (string, error) {
		c, s := net.Pipe()
		go p.InWorkConn(s, &msg.StartWorkConn{SrcAddr: src, SrcPort: 12345, DstAddr: "192.0.2.2", DstPort: 443})
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		encrypted, e := libio.WithEncryption(c, []byte(common.Auth.Token))
		if e != nil {
			return "", e
		}
		stream, recycle := libio.WithCompressionFromPool(encrypted)
		defer recycle()
		if _, e := io.WriteString(stream, "GET / HTTP/1.1\r\nHost: test.invalid\r\nConnection: close\r\n\r\n"); e != nil {
			return "", e
		}
		r, e := http.ReadResponse(bufio.NewReader(stream), nil)
		if e != nil {
			return "", e
		}
		defer r.Body.Close()
		b, e := io.ReadAll(r.Body)
		return string(b), e
	}
	var got string
	for _, src := range []string{"203.0.113.42", "127.0.0.1", "203.0.113.10", ""} {
		got, err = do(src)
		if err != nil || got != (readertransport.UntrustedAddr{}).String() {
			t.Fatalf("wrong provenance: %q %v", got, err)
		}
	}
	if _, err := readertransport.Listen(ctx, "reader-test"); err == nil {
		t.Fatal("duplicate listener accepted")
	}
	p.Close()
	p = proxy.NewProxy(ctx, cfg, common, []byte(common.Auth.Token), nil, nil, "")
	if p == nil {
		t.Fatal("FRP reconnect proxy absent")
	}
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if got, err = do("203.0.113.42"); err != nil || got != (readertransport.UntrustedAddr{}).String() {
		t.Fatalf("reconnect: %q %v", got, err)
	}
	oldPort, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := oldPort.Addr().String()
	if err := oldPort.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	cancel()
	_ = server.Close()
	if _, err = do("203.0.113.42"); err == nil {
		t.Fatal("request accepted after cancellation")
	}
	tcp := replacement.(*net.TCPListener)
	_ = tcp.SetDeadline(time.Now().Add(150 * time.Millisecond))
	if c, e := tcp.Accept(); e == nil {
		c.Close()
		t.Fatal("unrelated process received a connection")
	} else if !strings.Contains(e.Error(), "timeout") {
		t.Fatal(e)
	}
}

func TestCancellationClosesPendingConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l, err := readertransport.Listen(ctx, "pending-reader")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p, err := plugin.Create(readertransport.PluginType, plugin.PluginContext{Name: "pending-reader"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		p.Handle(ctx, &plugin.ConnectionInfo{Conn: server, UnderlyingConn: server, SrcAddr: &net.TCPAddr{IP: net.ParseIP("203.0.113.42"), Port: 123}})
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pending connection did not close")
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("cancelled connection remains open")
	}
}
