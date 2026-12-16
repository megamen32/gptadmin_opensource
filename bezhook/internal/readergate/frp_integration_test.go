package readergate_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
)

func TestStockFRP(t *testing.T) {
	frps, frpc := os.Getenv("READER_TEST_FRPS"), os.Getenv("READER_TEST_FRPC")
	if frps == "" || frpc == "" {
		t.Skip("set READER_TEST_FRPS and READER_TEST_FRPC to stock FRP 0.64 binaries")
	}
	var reserved []net.Listener
	port := func() int {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		reserved = append(reserved, l)
		p := l.Addr().(*net.TCPAddr).Port
		if p >= 26470 && p <= 26472 {
			l.Close()
			t.Fatal("refusing production reader port")
		}
		return p
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if e := os.WriteFile(p, []byte(content), 0600); e != nil {
			t.Fatal(e)
		}
		return p
	}
	start := func(bin, config string) *exec.Cmd {
		c := exec.Command(bin, "-c", config)
		c.Stdout = io.Discard
		c.Stderr = io.Discard
		if e := c.Start(); e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
		return c
	}
	rejected, offline := make(chan struct{}, 1), make(chan struct{}, 1)
	policy := readergate.Secure("1MB")
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		policy.ServeHTTP(recorder, r)
		var result struct{ Reject bool }
		if r.URL.Query().Get("op") == "NewProxy" && json.Unmarshal(recorder.Body.Bytes(), &result) == nil && result.Reject {
			select {
			case rejected <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(recorder.Body.Bytes())
	}))
	defer gate.Close()
	gp := gate.Listener.Addr().(*net.TCPAddr).Port
	bp, hp := port(), port()
	cfg := fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nproxyBindAddr = \"127.0.0.1\"\nvhostHTTPPort = %d\nsubDomainHost = \"t.became.bezrabotnyi.com\"\nmaxPortsPerClient = 1\ntransport.tcpMux = false\ntransport.maxPoolCount = 1\nlog.to = \"/dev/null\"\nlog.level = \"error\"\n[[httpPlugins]]\nname = \"gate\"\naddr = \"127.0.0.1:%d\"\npath = \"/\"\nops = [\"Login\",\"NewProxy\"]\n", bp, hp, gp)
	target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", bp))
	tlsServer := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	defer tlsServer.Close()
	tlsPort := tlsServer.Listener.Addr().(*net.TCPAddr).Port
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw})
	ca := write("ca.pem", string(cert))
	origins := make(map[int]int)
	for n := 1; n <= 4; n++ {
		marker := fmt.Sprintf("reader-%d", n)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, marker) }))
		defer origin.Close()
		origins[n] = origin.Listener.Addr().(*net.TCPAddr).Port
	}
	config := write("frps.toml", cfg)
	for _, l := range reserved {
		l.Close()
	}
	start(frps, config)
	markers := make(map[string]string)
	mk := func(n int, foreign bool) string {
		op := origins[n]
		key := strings.Repeat(fmt.Sprintf("%02x", n), 32)
		raw, _ := hex.DecodeString(key)
		sum := sha256.Sum256(raw)
		label := "u-" + hex.EncodeToString(sum[:16])
		sub := label
		if foreign {
			sub = "u-" + strings.Repeat("0", 32)
		}
		markers[sub] = fmt.Sprintf("reader-%d", n)
		config := fmt.Sprintf("serverAddr = \"127.0.0.1\"\nserverPort = %d\nloginFailExit = false\nmetadatas.reader_key = \"%s\"\ntransport.protocol = \"wss\"\ntransport.tcpMux = false\ntransport.tls.trustedCaFile = %q\nlog.to = \"/dev/null\"\nlog.level = \"error\"\n[[proxies]]\nname = \"reader-%s\"\ntype = \"http\"\nlocalIP = \"127.0.0.1\"\nlocalPort = %d\nsubdomain = \"%s\"\n", tlsPort, key, ca, label, op, sub)
		start(frpc, write(fmt.Sprintf("frpc%d.toml", n), config))
		return sub
	}
	a, b := mk(1, false), mk(2, false)
	bad := mk(3, true)
	get := func(label string) bool {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", hp), nil)
		req.Host = label + ".t.became.bezrabotnyi.com"
		client := http.Client{Timeout: time.Second}
		resp, e := client.Do(req)
		if e != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusOK && string(body) != markers[label] {
			t.Fatal("reader reached the wrong origin")
		}
		return resp.StatusCode == http.StatusOK
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && (!get(a) || !get(b)) {
		time.Sleep(100 * time.Millisecond)
	}
	if !get(a) || !get(b) {
		t.Fatal("independent WSS readers failed")
	}
	select {
	case <-rejected:
	case <-time.After(10 * time.Second):
		t.Fatal("no rejected registration observed")
	}
	if get(bad) {
		t.Fatal("foreign label accepted")
	}
	gate.Close()
	listen := func() net.Listener {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", gp))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	// Record an actual failed login before restoring the policy service.
	down := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.URL.Query().Get("op") == "Login" {
			select {
			case offline <- struct{}{}:
			default:
			}
		}
	})}
	unavailable := listen()
	go func() { _ = down.Serve(unavailable) }()
	defer down.Close()
	c := mk(4, false)
	select {
	case <-offline:
	case <-time.After(10 * time.Second):
		t.Fatal("no login observed during policy outage")
	}
	if get(c) {
		t.Fatal("gate down admitted a new reader")
	}
	down.Close()
	listener := listen()
	restored := &http.Server{Handler: readergate.Secure("1MB")}
	go func() { _ = restored.Serve(listener) }()
	defer restored.Close()
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !get(c) {
		time.Sleep(100 * time.Millisecond)
	}
	if !get(c) {
		t.Fatal("reader did not recover after gate restart")
	}
}
