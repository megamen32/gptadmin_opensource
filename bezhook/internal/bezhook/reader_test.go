package bezhook

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/megamen32/gptadmin/bezhook/readeridentity"
	"golang.org/x/net/websocket"
)

func TestReaderIdentityAndWireConfig(t *testing.T) {
	key, label, err := ReaderIdentity()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 || key != strings.ToLower(key) {
		t.Fatal("invalid key")
	}
	sum := sha256.Sum256(raw)
	if label != "u-"+hex.EncodeToString(sum[:16]) {
		t.Fatal("invalid label")
	}
	other, _, err := ReaderIdentity()
	if err != nil || other == key {
		t.Fatal("keys must differ")
	}
	managed, err := readeridentity.Prepare(filepath.Join(t.TempDir(), "identity"), true)
	if err != nil || managed.Key == key || managed.Key == other {
		t.Fatal("ordinary and managed identities must be independent")
	}
	cfg := BuildClientConfig(Gateway{"became.bezrabotnyi.com", 443}, Options{ReaderKey: key, Subdomain: label, LocalHost: "127.0.0.1", LocalPort: 3000, TLSServerName: "became.bezrabotnyi.com"})
	if cfg.LoginFailExit == nil || *cfg.LoginFailExit {
		t.Fatal("reader must keep retrying initial login")
	}
	p := cfg.Proxies[0].ProxyConfigurer.(*v1.HTTPProxyConfig)
	if cfg.Metadatas["reader_key"] != key || cfg.Transport.Protocol != "wss" || cfg.User != "" || p.Name != "reader-"+label || p.SubDomain != label || len(p.CustomDomains) != 0 || p.LoadBalancer.Group != "" || p.LocalIP != "127.0.0.1" {
		t.Fatal("reader wire contract mismatch")
	}
}

func TestReaderNameMetadata(t *testing.T) {
	for _, tc := range []struct {
		name              string
		opts              Options
		wantName, wantTTL string
	}{
		{"plain", Options{ReaderKey: "key", Subdomain: "u-derived"}, "", ""},
		{"managed", Options{ReaderKey: "key", Subdomain: "u-derived", ManagedReader: true}, "", ""},
		{"named", Options{ReaderKey: "key", Subdomain: "myapp", NamedReader: true, TTL: 72 * time.Hour}, "myapp", "72h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := BuildClientConfig(Gateway{}, tc.opts)
			p := cfg.Proxies[0].ProxyConfigurer.(*v1.HTTPProxyConfig)
			if cfg.Metadatas["reader_key"] != "key" || cfg.Metadatas["reader_name"] != tc.wantName || cfg.Metadatas["reader_ttl"] != tc.wantTTL || p.Name != "reader-"+tc.opts.Subdomain || p.SubDomain != tc.opts.Subdomain {
				t.Fatal("reader metadata or proxy shape mismatch")
			}
			if tc.wantName == "" && len(cfg.Metadatas) != 1 {
				t.Fatal("unexpected reader metadata")
			}
		})
	}
}

func TestReaderTrustedWSS(t *testing.T) {
	if addr := os.Getenv("BEZHOOK_TEST_WSS"); addr != "" {
		installTestCA(t)
		host, portText, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(portText)
		c := newReaderConnector(context.Background(), &v1.ClientCommonConfig{ServerAddr: host, ServerPort: port, Transport: v1.ClientTransportConfig{TLS: v1.TLSClientConfig{TLSConfig: v1.TLSConfig{ServerName: host}}}})
		conn, err := c.Connect()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, err = conn.Read(make([]byte, 1))
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("connector close did not close active connection: %v", err)
		}
		return
	}
	paths := make(chan string, 1)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		websocket.Handler(func(ws *websocket.Conn) { _, _ = ws.Read(make([]byte, 1)) }).ServeHTTP(w, r)
	}))
	defer s.Close()
	cert := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(s.URL)
	cmd := exec.Command(os.Args[0], "-test.run=^TestReaderTrustedWSS$")
	cmd.Env = append(os.Environ(), "GODEBUG=x509usefallbackroots=1", "SSL_CERT_FILE=/nonexistent", "SSL_CERT_DIR=/nonexistent", "BEZHOOK_TEST_CA="+cert, "BEZHOOK_TEST_WSS="+u.Host)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("trusted WSS failed: %v: %s", err, out)
	}
	if path := <-paths; path != "/~!frp" {
		t.Fatalf("wrong websocket path: %s", path)
	}
}

func installTestCA(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("BEZHOOK_TEST_CA"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		t.Fatal("invalid test CA")
	}
	x509.SetFallbackRoots(pool)
}

func TestReaderCloseCancelsPendingConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, e := ln.Accept()
		if e == nil {
			accepted <- c
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	c := newReaderConnector(context.Background(), &v1.ClientCommonConfig{ServerAddr: "127.0.0.1", ServerPort: port, Transport: v1.ClientTransportConfig{TLS: v1.TLSClientConfig{TLSConfig: v1.TLSConfig{ServerName: "127.0.0.1"}}}})
	done := make(chan error, 1)
	go func() {
		conn, e := c.Connect()
		if conn != nil {
			conn.Close()
		}
		done <- e
	}()
	peer := <-accepted
	defer peer.Close()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pending connection succeeded after close")
		}
	case <-time.After(time.Second):
		t.Fatal("pending connection survived close")
	}
	if conn, err := c.Connect(); err == nil {
		conn.Close()
		t.Fatal("closed connector accepted new connection")
	}
}

func TestReaderCloseCancelsPendingUpgrade(t *testing.T) {
	if addr := os.Getenv("BEZHOOK_TEST_UPGRADE"); addr != "" {
		installTestCA(t)
		host, portText, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(portText)
		c := newReaderConnector(context.Background(), &v1.ClientCommonConfig{ServerAddr: host, ServerPort: port, Transport: v1.ClientTransportConfig{TLS: v1.TLSClientConfig{TLSConfig: v1.TLSConfig{ServerName: host}}}})
		done := make(chan error, 1)
		go func() {
			conn, err := c.Connect()
			if conn != nil {
				conn.Close()
			}
			done <- err
		}()
		syncConn, err := net.DialTimeout("tcp", os.Getenv("BEZHOOK_TEST_NOTIFY"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer syncConn.Close()
		notified := make(chan error, 1)
		go func() { _, err := io.ReadFull(syncConn, make([]byte, 1)); notified <- err }()
		select {
		case err := <-notified:
			if err != nil {
				t.Fatal(err)
			}
		case err := <-done:
			t.Fatalf("connection failed before upgrade: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("upgrade notification timed out")
		}
		c.Close()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("upgrade succeeded after close")
			}
		case <-time.After(time.Second):
			t.Fatal("pending upgrade survived close")
		}
		return
	}
	started := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	notify, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer notify.Close()
	go func() {
		conn, err := notify.Accept()
		if err == nil {
			defer conn.Close()
			select {
			case <-started:
				_, _ = conn.Write([]byte{1})
			case <-time.After(3 * time.Second):
			}
		}
	}()
	cert := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReaderCloseCancelsPendingUpgrade$")
	cmd.Env = append(os.Environ(), "GODEBUG=x509usefallbackroots=1", "SSL_CERT_FILE=/nonexistent", "SSL_CERT_DIR=/nonexistent", "BEZHOOK_TEST_CA="+cert, "BEZHOOK_TEST_UPGRADE="+u.Host, "BEZHOOK_TEST_NOTIFY="+notify.Addr().String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pending upgrade: %v: %s", err, out)
	}
}

func TestReaderCloseUnblocksConcurrentWrite(t *testing.T) {
	for _, simultaneous := range []bool{false, true} {
		t.Run(strconv.FormatBool(simultaneous), func(t *testing.T) { testReaderCloseUnblocksWrite(t, simultaneous) })
	}
}

func testReaderCloseUnblocksWrite(t *testing.T, simultaneous bool) {
	stop := make(chan struct{})
	server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) { <-stop }))
	defer server.Close()
	defer close(stop)
	u, _ := url.Parse(server.URL)
	raw, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.(*net.TCPConn).SetWriteBuffer(1024)
	cfg, err := websocket.NewConfig("ws://"+u.Host+"/~!frp", "http://"+u.Host)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := websocket.NewClient(cfg, raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	owner := &readerConnector{ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{raw: {}}}
	conn := &readerConn{Conn: ws, raw: raw, owner: owner}
	writeDone := make(chan struct{})
	go func() { _, _ = conn.Write(make([]byte, 2<<20)); close(writeDone) }()
	select {
	case <-writeDone:
		t.Fatal("write did not block")
	case <-time.After(150 * time.Millisecond):
	}
	closed := make(chan struct{})
	go func() { _ = conn.Close(); close(closed) }()
	ownerClosed := make(chan struct{})
	if simultaneous {
		time.Sleep(50 * time.Millisecond)
		go func() { _ = owner.Close(); close(ownerClosed) }()
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("connection close blocked behind write")
	}
	if simultaneous {
		select {
		case <-ownerClosed:
		case <-time.After(time.Second):
			t.Fatal("connector close blocked behind write")
		}
	} else {
		_ = owner.Close()
	}
	select {
	case <-writeDone:
	case <-time.After(time.Second):
		t.Fatal("write survived close")
	}
}

func TestPendingUpgradeEarlyFailureIsBounded(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	notify, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer notify.Close()
	go func() {
		conn, e := notify.Accept()
		if e == nil {
			defer conn.Close()
			_, _ = io.Copy(io.Discard, conn)
		}
	}()
	unused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := unused.Addr().String()
	unused.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReaderCloseCancelsPendingUpgrade$")
	cmd.Env = append(os.Environ(), "GODEBUG=x509usefallbackroots=1", "BEZHOOK_TEST_CA="+cert, "BEZHOOK_TEST_UPGRADE="+addr, "BEZHOOK_TEST_NOTIFY="+notify.Addr().String())
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatal("early connection failure left child waiting")
	}
	if err == nil {
		t.Fatal("expected child to report connection failure")
	}
}

func TestReaderWSSCloseUnblocksWrite(t *testing.T) {
	if addr := os.Getenv("BEZHOOK_TEST_BLOCKED_WSS"); addr != "" {
		installTestCA(t)
		host, text, _ := net.SplitHostPort(addr)
		port, _ := strconv.Atoi(text)
		owner := newReaderConnector(context.Background(), &v1.ClientCommonConfig{ServerAddr: host, ServerPort: port, Transport: v1.ClientTransportConfig{TLS: v1.TLSClientConfig{TLSConfig: v1.TLSConfig{ServerName: host}}}})
		conn, err := owner.Connect()
		if err != nil {
			t.Fatal(err)
		}
		raw := conn.(*readerConn).raw.(readerTransport).Conn.(*tls.Conn).NetConn().(*net.TCPConn)
		_ = raw.SetWriteBuffer(1024)
		writeDone := make(chan struct{})
		go func() { _, _ = conn.Write(make([]byte, 2<<20)); close(writeDone) }()
		select {
		case <-writeDone:
			t.Fatal("WSS write did not block")
		case <-time.After(150 * time.Millisecond):
		}
		closed := make(chan struct{})
		go func() { _ = conn.Close(); close(closed) }()
		if os.Getenv("BEZHOOK_TEST_SIMULTANEOUS") == "1" {
			time.Sleep(50 * time.Millisecond)
			go owner.Close()
		}
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("WSS close blocked")
		}
		select {
		case <-writeDone:
		case <-time.After(time.Second):
			t.Fatal("WSS write survived close")
		}
		owner.Close()
		return
	}
	for _, simultaneous := range []string{"0", "1"} {
		t.Run(simultaneous, func(t *testing.T) {
			stop := make(chan struct{})
			server := httptest.NewTLSServer(websocket.Handler(func(*websocket.Conn) { <-stop }))
			defer server.Close()
			defer close(stop)
			cert := filepath.Join(t.TempDir(), "root.pem")
			if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(server.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReaderWSSCloseUnblocksWrite$")
			cmd.Env = append(os.Environ(), "GODEBUG=x509usefallbackroots=1", "SSL_CERT_FILE=/nonexistent", "SSL_CERT_DIR=/nonexistent", "BEZHOOK_TEST_CA="+cert, "BEZHOOK_TEST_BLOCKED_WSS="+u.Host, "BEZHOOK_TEST_SIMULTANEOUS="+simultaneous)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("WSS close: %v: %s", err, out)
			}
		})
	}
}

func TestReaderRejectsUntrustedTLS(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted server received request") }))
	defer s.Close()
	u, _ := url.Parse(s.URL)
	port, _ := strconv.Atoi(u.Port())
	c := newReaderConnector(context.Background(), &v1.ClientCommonConfig{ServerAddr: u.Hostname(), ServerPort: port, Transport: v1.ClientTransportConfig{TLS: v1.TLSClientConfig{TLSConfig: v1.TLSConfig{ServerName: u.Hostname()}}}})
	conn, err := c.Connect()
	if err == nil {
		conn.Close()
		t.Fatal("accepted untrusted certificate")
	}
}
