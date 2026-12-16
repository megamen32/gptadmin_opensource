package bezhook

import (
	"bufio"
	"context"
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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	frplog "github.com/fatedier/frp/pkg/util/log"
	goliblog "github.com/fatedier/golib/log"
)

func TestReaderStockFRPIntegration(t *testing.T) {
	if os.Getenv("BEZHOOK_INTEGRATION_CHILD") == "1" {
		installTestCA(t)
		frplog.Logger = frplog.Logger.WithOptions(goliblog.WithOutput(io.Discard))
		port, _ := strconv.Atoi(os.Getenv("QA_TLS_PORT"))
		localPort, _ := strconv.Atoi(os.Getenv("QA_LOCAL_PORT"))
		key, label, err := ReaderIdentity()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("LABEL " + label)
		err = RunFanout(context.Background(), Options{ReaderKey: key, LocalHost: "127.0.0.1", LocalPort: localPort, Subdomain: label, TLSServerName: "127.0.0.1", Endpoints: []Gateway{{"127.0.0.1", port}}}, func(s GatewayState) {
			if s.Online {
				fmt.Println("ONLINE")
			}
		})
		if err != nil {
			t.Fatal("reader failed")
		}
		return
	}
	gate, frps, frpc := os.Getenv("QA_READER_GATE"), os.Getenv("QA_FRPS"), os.Getenv("QA_FRPC")
	if gate == "" || frps == "" || frpc == "" {
		t.Skip("set QA_READER_GATE, QA_FRPS and QA_FRPC for isolated stock-FRP integration")
	}
	dir := t.TempDir()
	write := func(name, value string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	start := func(bin string, args ...string) *exec.Cmd {
		cmd := exec.Command(bin, args...)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	var listeners []net.Listener
	var ports []int
	for len(ports) < 3 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		if p >= 26470 && p <= 26472 {
			l.Close()
			continue
		}
		listeners = append(listeners, l)
		ports = append(ports, p)
	}
	bindPort, httpPort, gatePort := ports[0], ports[1], ports[2]
	frpsCfg := fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nproxyBindAddr = \"127.0.0.1\"\nvhostHTTPPort = %d\nsubDomainHost = \"t.became.bezrabotnyi.com\"\ntransport.tcpMux = false\nlog.to = \"/dev/null\"\n[[httpPlugins]]\nname = \"gate\"\naddr = \"127.0.0.1:%d\"\npath = \"/\"\nops = [\"Login\", \"NewProxy\"]\n", bindPort, httpPort, gatePort)
	target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", bindPort))
	var upgrades atomic.Int32
	var delayNext atomic.Bool
	joining := make(chan struct{})
	resume := make(chan struct{})
	edge := httputil.NewSingleHostReverseProxy(target)
	edge.ModifyResponse = func(r *http.Response) error {
		if r.StatusCode == http.StatusSwitchingProtocols {
			upgrades.Add(1)
			if delayNext.Swap(false) {
				close(joining)
				select {
				case <-resume:
				case <-time.After(5 * time.Second):
					return fmt.Errorf("test client not resumed")
				}
			}
		}
		return nil
	}
	tlsServer := httptest.NewTLSServer(edge)
	defer tlsServer.Close()
	ca := write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw})))
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		_, _ = io.WriteString(w, "reader-integration-ok")
	}))
	defer local.Close()
	localPort := local.Listener.Addr().(*net.TCPAddr).Port
	tlsPort := tlsServer.Listener.Addr().(*net.TCPAddr).Port
	// Retain the reservations until httptest has bound both of its listeners.
	listeners[2].Close()
	start(gate, "-port", strconv.Itoa(gatePort))
	config := write("frps.toml", frpsCfg)
	listeners[0].Close()
	listeners[1].Close()
	start(frps, "-c", config)
	for _, port := range []int{gatePort, bindPort, httpPort} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
			if err == nil {
				conn.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReaderStockFRPIntegration$")
	cmd.Env = append(os.Environ(), "BEZHOOK_INTEGRATION_CHILD=1", "BEZHOOK_TEST_CA="+ca, "GODEBUG=x509usefallbackroots=1", "SSL_CERT_FILE=/nonexistent", "SSL_CERT_DIR=/nonexistent", fmt.Sprintf("QA_TLS_PORT=%d", tlsPort), fmt.Sprintf("QA_LOCAL_PORT=%d", localPort))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := make(chan string, 8)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	label := ""
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for label == "" {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("reader exited before readiness")
			}
			if strings.HasPrefix(line, "LABEL ") {
				label = strings.TrimPrefix(line, "LABEL ")
			}
		case <-timer.C:
			t.Fatal("reader readiness timed out")
		}
	}
	waitOnline := false
	for !waitOnline {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("reader exited before readiness")
			}
			waitOnline = line == "ONLINE"
		case <-timer.C:
			t.Fatal("reader readiness timed out")
		}
	}
	get := func(host string) bool {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", httpPort), nil)
		req.Host = host + ".t.became.bezrabotnyi.com"
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == 200 && string(body) == "reader-integration-ok"
	}
	// A spare work socket can expire at the edge before the first request.
	// Stock FRPS is still tested for interoperability, not for this guarantee.
	if os.Getenv("QA_READER_ON_DEMAND") == "1" {
		for i := int32(0); i < 2; i++ {
			time.Sleep(500 * time.Millisecond)
			if got := upgrades.Load(); got != 1+i {
				t.Fatalf("after %d requests, got %d upgrades; want control plus one per request", i, got)
			}
			if !get(label) {
				t.Fatal("first request after idle failed")
			}
		}
	}
	if !get(label) {
		t.Fatal("reader proxy did not deliver local HTTP")
	}
	key, stockLabel, err := ReaderIdentity()
	if err != nil {
		t.Fatal(err)
	}
	stock := fmt.Sprintf("serverAddr = \"127.0.0.1\"\nserverPort = %d\nloginFailExit = false\nmetadatas.reader_key = %q\ntransport.protocol = \"wss\"\ntransport.tcpMux = false\ntransport.tls.trustedCaFile = %q\nlog.to = \"/dev/null\"\n[[proxies]]\nname = %q\ntype = \"http\"\nlocalIP = \"127.0.0.1\"\nlocalPort = %d\nsubdomain = %q\n", tlsPort, key, ca, "reader-"+stockLabel, localPort, stockLabel)
	onDemand := os.Getenv("QA_READER_ON_DEMAND") == "1"
	delayNext.Store(onDemand)
	start(frpc, "-c", write("frpc.toml", stock))
	if onDemand {
		// A second ordinary client's slow startup must not delay the first.
		select {
		case <-joining:
		case <-time.After(5 * time.Second):
			t.Fatal("second reader did not connect")
		}
		served := get(label)
		close(resume)
		if !served {
			t.Fatal("existing reader stalled while another reader was joining")
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for !get(stockLabel) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !get(stockLabel) || !get(label) {
		t.Fatal("stock FRPC and reader did not both deliver local HTTP")
	}
}
