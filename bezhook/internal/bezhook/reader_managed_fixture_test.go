//go:build readerintegration

package bezhook

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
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
	"syscall"
	"testing"
	"time"

	"github.com/fatedier/frp/client"
	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	plugin "github.com/fatedier/frp/pkg/plugin/client"
	"github.com/megamen32/gptadmin/bezhook/readeridentity"
	"github.com/megamen32/gptadmin/bezhook/readertransport"
)

type categoryProbe struct{ plugin.Plugin }

func (p categoryProbe) Handle(ctx context.Context, info *plugin.ConnectionInfo) {
	category := "missing"
	if info != nil {
		if a, ok := info.SrcAddr.(*net.TCPAddr); ok && a.IP != nil {
			switch {
			case a.IP.IsLoopback():
				category = "loopback"
			case a.IP.IsPrivate():
				category = "private"
			default:
				category = "other"
			}
		}
	}
	fmt.Println("PEER_CATEGORY", category)
	p.Plugin.Handle(ctx, info)
}

func TestManagedReaderRealRelayFixture(t *testing.T) {
	if os.Getenv("BEZHOOK_NODE_FIXTURE_CHILD") == "1" {
		idDir := os.Getenv("BEZHOOK_FIXTURE_ID")
		id, err := readeridentity.Prepare(idDir, false)
		if err != nil {
			t.Fatal("identity unavailable")
		}
		reserved, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := reserved.Addr().(*net.TCPAddr).Port
		reserved.Close()
		root := filepath.Join(filepath.Dir(idDir), "actual-node")
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		origin := "https://" + id.Label + ".t.became.bezrabotnyi.com"
		node := exec.Command(os.Getenv("QA_NODE_BIN"))
		node.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root, "GPTADMIN_ROOT=" + root, "GPTADMIN_CONFIG_DIR=" + root, "GPTADMIN_ENV_FILE=" + filepath.Join(root, "node.env"), "GPTADMIN_HUB_HOST=127.0.0.1", "GPTADMIN_HUB_PORT=" + strconv.Itoa(port), "GPTADMIN_MESH_MODE=off", "GPTADMIN_AUTH_MODE=legacy", "SHELL_NAME=fixture-node", "SHELL_DEFAULT_HOME=" + root, "SHELL_TOKEN=synthetic-shell", "CTL_TOKEN=synthetic-ctl", "OAUTH_CLIENT_SECRET=synthetic-issuer", "PUBLIC_ORIGIN=" + origin, "MCP_RESOURCE=" + origin, "BEZHANDS_MANAGED_READER_IDENTITY_DIR=" + idDir, "BEZHANDS_READER_FIXTURE_TLS_PORT=" + os.Getenv("BEZHOOK_FIXTURE_TLS_PORT"), "SSL_CERT_FILE=" + os.Getenv("BEZHOOK_TEST_CA"), "SSL_CERT_DIR=/nonexistent", "HTTPS_PROXY=" + os.Getenv("BEZHOOK_TEST_PROXY")}
		if os.Getenv("QA_NODE_NO_READER") == "1" {
			filtered := node.Env[:0]
			for _, entry := range node.Env {
				if !strings.HasPrefix(entry, "BEZHANDS_MANAGED_READER_IDENTITY_DIR=") {
					filtered = append(filtered, entry)
				}
			}
			node.Env = filtered
		}
		// A disappearing test-parent log pipe must not kill the candidate.
		node.Stdout = nil
		node.Stderr = nil
		var provisional io.WriteCloser
		var provisionalOutput io.ReadCloser
		if os.Getenv("QA_PROVISIONAL") != "" {
			node.Env = append(node.Env, "BEZHANDS_READER_PROVISIONAL=1")
			provisional, err = node.StdinPipe()
			if err != nil {
				t.Fatal("provisional pipe unavailable")
			}
			provisionalOutput, err = node.StdoutPipe()
			if err != nil {
				t.Fatal("provisional acknowledgement pipe unavailable")
			}
		}
		if err = node.Start(); err != nil {
			t.Fatal("node start failed")
		}
		defer func() {
			if node.ProcessState == nil {
				_ = node.Process.Kill()
				_ = node.Wait()
			}
		}()
		local := fmt.Sprintf("http://127.0.0.1:%d/version", port)
		deadline := time.Now().Add(15 * time.Second)
		for {
			r, e := (&http.Client{Timeout: time.Second}).Get(local)
			if e == nil {
				r.Body.Close()
				if r.StatusCode == 200 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("node local version unavailable")
			}
			time.Sleep(25 * time.Millisecond)
		}
		fmt.Println("READY")
		if provisional != nil {
			fmt.Println("SYNTHETIC_NODE_PID", node.Process.Pid)
		}
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Scan()
		if provisional != nil {
			if scanner.Text() == "confirm" {
				_, _ = io.WriteString(provisional, "CONFIRM\n")
				ack := bufio.NewScanner(provisionalOutput)
				confirmed := false
				for ack.Scan() {
					if ack.Text() == "READER_CONFIRMED" {
						confirmed = true
						break
					}
				}
				if !confirmed {
					t.Fatal("provisional confirmation failed")
				}
				_ = provisional.Close()
				os.Exit(0)
			}
			os.Exit(17)
		}
		if err = node.Process.Signal(os.Interrupt); err != nil {
			t.Fatal("node stop signal failed")
		}
		if err = node.Wait(); err != nil {
			t.Fatal("node stop failed")
		}
		return
	}
	if os.Getenv("BEZHOOK_FANOUT_FIXTURE_CHILD") == "1" {
		installTestCA(t)
		id, err := readeridentity.Prepare(os.Getenv("BEZHOOK_FIXTURE_ID"), false)
		if err != nil {
			t.Fatal("identity unavailable")
		}
		port, _ := strconv.Atoi(os.Getenv("BEZHOOK_FIXTURE_TLS_PORT"))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ready := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- RunFanout(ctx, Options{ReaderKey: id.Key, LocalHost: "127.0.0.1", LocalPort: 1, Subdomain: id.Label, TLSServerName: "127.0.0.1", Endpoints: []Gateway{{Addr: "127.0.0.1", Port: port}}}, func(s GatewayState) {
				if s.Online {
					select {
					case ready <- struct{}{}:
					default:
					}
				}
			})
		}()
		select {
		case <-ready:
			fmt.Println("READY")
		case <-time.After(15 * time.Second):
			t.Fatal("fanout not ready")
		}
		bufio.NewScanner(os.Stdin).Scan()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("fanout cancellation timeout")
		}
		return
	}
	if os.Getenv("BEZHOOK_MANAGED_FIXTURE_CHILD") == "1" {
		installTestCA(t)
		id, err := readeridentity.Prepare(os.Getenv("BEZHOOK_FIXTURE_ID"), false)
		if err != nil {
			t.Fatal("identity unavailable")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		l, err := readertransport.Listen(ctx, "reader-"+id.Label)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		type provenanceKey struct{}
		s := &http.Server{ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			_, ok := c.RemoteAddr().(readertransport.UntrustedAddr)
			return context.WithValue(ctx, provenanceKey{}, ok)
		}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Context().Value(provenanceKey{}) != true || r.RemoteAddr != (readertransport.UntrustedAddr{}).String() {
				http.Error(w, "untrusted provenance missing", http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, "intended-handler-marker")
		})}
		defer s.Close()
		go s.Serve(l)
		plugin.Register("managed-fixture-probe", func(c plugin.PluginContext, o v1.ClientPluginOptions) (plugin.Plugin, error) {
			p, e := plugin.Create(readertransport.PluginType, c, o)
			if e != nil {
				return nil, e
			}
			return categoryProbe{p}, nil
		})
		port, _ := strconv.Atoi(os.Getenv("BEZHOOK_FIXTURE_TLS_PORT"))
		cfg := BuildClientConfig(Gateway{Addr: "127.0.0.1", Port: port}, Options{ReaderKey: id.Key, LocalHost: "127.0.0.1", LocalPort: 1, Subdomain: id.Label, TLSServerName: "127.0.0.1"})
		cfg.Proxies[0].ProxyConfigurer.GetBaseConfig().Plugin.Type = "managed-fixture-probe"
		configSource := source.NewConfigSource()
		if err := configSource.ReplaceAll([]v1.ProxyConfigurer{cfg.Proxies[0].ProxyConfigurer}, nil); err != nil {
			t.Fatal("config setup failed")
		}
		svc, err := client.NewService(client.ServiceOptions{Common: &cfg.ClientCommonConfig, ConfigSourceAggregator: source.NewAggregator(configSource), ConnectorCreator: newReaderConnector})
		if err != nil {
			t.Fatal("service setup failed")
		}
		done := make(chan error, 1)
		go func() { done <- svc.Run(ctx) }()
		timeout := time.NewTimer(15 * time.Second)
		tick := time.NewTicker(25 * time.Millisecond)
		defer timeout.Stop()
		defer tick.Stop()
		for {
			select {
			case <-timeout.C:
				t.Fatal("registration timeout")
			case <-tick.C:
				st, ok := svc.StatusExporter().GetProxyStatus("reader-" + id.Label)
				if ok && st.Phase == proxy.ProxyPhaseRunning {
					fmt.Println("READY")
					goto ready
				}
			case <-done:
				t.Fatal("service exited")
			}
		}
	ready:
		bufio.NewScanner(os.Stdin).Scan()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("service cancellation timed out")
		}
		return
	}
	gate, frps := os.Getenv("QA_READER_GATE"), os.Getenv("QA_FRPS")
	if gate == "" || frps == "" {
		t.Fatal("fixture requires locally built QA_READER_GATE and QA_FRPS")
	}
	root := t.TempDir()
	idDir := filepath.Join(root, "identity")
	id, err := readeridentity.Prepare(idDir, true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := readeridentity.Prepare(idDir, false)
	if err != nil || again.Label != id.Label {
		t.Fatal("identity did not survive restart")
	}
	var reservations []net.Listener
	reserve := func() int {
		for {
			l, e := net.Listen("tcp", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			p := l.Addr().(*net.TCPAddr).Port
			if p < 26470 || p > 26472 {
				reservations = append(reservations, l)
				return p
			}
			l.Close()
		}
	}
	gatePort, bindPort, httpPort := reserve(), reserve(), reserve()
	for _, l := range reservations {
		_ = l.Close()
	}
	if gatePort == bindPort || gatePort == httpPort || bindPort == httpPort {
		t.Fatal("fixture port collision")
	}
	write := func(name, text string) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	start := func(bin string, args ...string) *exec.Cmd {
		c := exec.Command(bin, args...)
		c.Stdout = io.Discard
		c.Stderr = io.Discard
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
		return c
	}
	start(gate, "-port", strconv.Itoa(gatePort))
	cfg := fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nproxyBindAddr = \"127.0.0.1\"\nvhostHTTPPort = %d\nsubDomainHost = \"t.became.bezrabotnyi.com\"\ntransport.tcpMux = false\nlog.to = \"/dev/null\"\n[[httpPlugins]]\nname = \"gate\"\naddr = \"127.0.0.1:%d\"\npath = \"/\"\nops = [\"Login\", \"NewProxy\"]\n", bindPort, httpPort, gatePort)
	start(frps, "-c", write("frps.toml", cfg))
	for _, port := range []int{gatePort, bindPort, httpPort} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			c, e := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 100*time.Millisecond)
			if e == nil {
				c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("fixture listener unavailable")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", bindPort))
	control := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(target))
	control.Config.ErrorLog = log.New(io.Discard, "", 0)
	control.StartTLS()
	defer control.Close()
	publicTarget, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", httpPort))
	publicProxy := httputil.NewSingleHostReverseProxy(publicTarget)
	publicProxy.ErrorLog = log.New(io.Discard, "", 0)
	edge := httptest.NewServer(publicProxy)
	defer edge.Close()
	for _, fixture := range []*httptest.Server{control, edge} {
		p := fixture.Listener.Addr().(*net.TCPAddr).Port
		if p >= 26470 && p <= 26472 {
			t.Fatal("fixture selected a reserved port")
		}
	}
	issuerHandler := http.Handler(publicProxy)
	if os.Getenv("QA_INSTALLER") == "mismatch" {
		issuerHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"issuer":"https://wrong.invalid"}`)
		})
	}
	issuerCA, issuerProxy := localIssuerProxy(t, id.Label, issuerHandler)
	defer issuerProxy.Close()
	ca := write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: control.Certificate().Raw}))+issuerCA)
	old, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unrelatedAddress := old.Addr().String()
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	unrelated, err := net.Listen("tcp", unrelatedAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer unrelated.Close()
	requestPath := func(path string) (int, []byte) {
		req, _ := http.NewRequest("GET", edge.URL+path, nil)
		req.Host = id.Label + ".t.became.bezrabotnyi.com"
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return 0, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return resp.StatusCode, body
	}
	request := func() (int, bool) {
		path := "/"
		if os.Getenv("QA_NODE_BIN") != "" {
			path = "/version"
		}
		status, body := requestPath(path)
		if os.Getenv("QA_NODE_BIN") != "" {
			return status, strings.Contains(string(body), `"name":"gptadmin-go-hub"`)
		}
		return status, string(body) == "intended-handler-marker"
	}
	if mode := os.Getenv("QA_INSTALLER"); mode != "" {
		exercisePowerShellInstaller(t, root, idDir, ca, issuerProxy.URL, control.Listener.Addr().(*net.TCPAddr).Port, mode, request)
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		child := exec.Command(os.Args[0], "-test.run=^TestManagedReaderRealRelayFixture$")
		mode := "BEZHOOK_MANAGED_FIXTURE_CHILD=1"
		if os.Getenv("QA_CHECK_FANOUT") == "1" {
			mode = "BEZHOOK_FANOUT_FIXTURE_CHILD=1"
		}
		if os.Getenv("QA_NODE_BIN") != "" {
			mode = "BEZHOOK_NODE_FIXTURE_CHILD=1"
		}
		child.Env = append(os.Environ(), mode, "BEZHOOK_FIXTURE_ID="+idDir, "BEZHOOK_TEST_CA="+ca, "BEZHOOK_TEST_PROXY="+issuerProxy.URL, "GODEBUG=x509usefallbackroots=1", "SSL_CERT_FILE=/nonexistent", "SSL_CERT_DIR=/nonexistent", fmt.Sprintf("BEZHOOK_FIXTURE_TLS_PORT=%d", control.Listener.Addr().(*net.TCPAddr).Port))
		var childError bytes.Buffer
		child.Stderr = &childError
		stdout, err := child.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := child.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if child.ProcessState == nil {
				_ = child.Process.Kill()
				_ = child.Wait()
			}
		})
		lines := make(chan string, 16)
		go func() {
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				lines <- sc.Text()
			}
			close(lines)
		}()
		wait := func(prefix string) string {
			deadline := time.After(20 * time.Second)
			for {
				select {
				case line, ok := <-lines:
					if !ok {
						t.Fatal("fixture child exited")
					}
					if strings.HasPrefix(line, prefix) {
						return line
					}
				case <-deadline:
					t.Fatal("fixture child timed out")
				}
			}
		}
		wait("READY")
		if os.Getenv("QA_PROVISIONAL") != "" {
			pidLine := wait("SYNTHETIC_NODE_PID ")
			pid, err := strconv.Atoi(strings.TrimPrefix(pidLine, "SYNTHETIC_NODE_PID "))
			if err != nil {
				t.Fatal("fixture process identifier invalid")
			}
			owned, err := os.FindProcess(pid)
			if err != nil {
				t.Fatal("fixture process unavailable")
			}
			t.Cleanup(func() { _ = owned.Kill() })
			deadline := time.Now().Add(10 * time.Second)
			status, marker := request()
			for !marker && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
				status, marker = request()
			}
			if status != 200 || !marker {
				t.Fatal("provisional fixture did not publish")
			}
			issuerStatus, body := requestPath("/.well-known/oauth-authorization-server")
			var metadata struct {
				Issuer string `json:"issuer"`
			}
			if issuerStatus != 200 || json.Unmarshal(body, &metadata) != nil || metadata.Issuer != "https://"+id.Label+".t.became.bezrabotnyi.com" {
				t.Fatal("fixture issuer mismatch")
			}
			mode := os.Getenv("QA_PROVISIONAL")
			_, _ = io.WriteString(stdin, mode+"\n")
			_ = stdin.Close()
			err = child.Wait()
			if mode == "abort" {
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 17 {
					t.Fatal("fixture parent did not terminate abruptly")
				}
			} else if err != nil {
				t.Fatal("fixture parent exit failed")
			}
			if mode == "abort" {
				deadline = time.Now().Add(5 * time.Second)
				for {
					status, marker = request()
					if !marker && owned.Signal(syscall.Signal(0)) != nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("unconfirmed Reader remained published after parent exit")
					}
					time.Sleep(25 * time.Millisecond)
				}
			} else {
				status, marker = request()
				if status != 200 || !marker {
					t.Fatal("confirmed Reader did not survive parent exit")
				}
			}
			return
		}
		if os.Getenv("QA_NODE_NO_READER") == "1" {
			if status, marker := request(); status == 200 || marker {
				t.Fatal("default node published Reader")
			}
			_, _ = io.WriteString(stdin, "stop\n")
			_ = stdin.Close()
			if err := child.Wait(); err != nil {
				t.Fatal("default node shutdown failed")
			}
			return
		}
		if os.Getenv("QA_CHECK_FANOUT") == "1" {
			_, _ = io.WriteString(stdin, "stop\n")
			_ = stdin.Close()
			if err := child.Wait(); err != nil {
				kind := "other"
				if strings.Contains(childError.String(), "DATA RACE") {
					kind = "data-race"
					for _, line := range strings.Split(childError.String(), "\n") {
						if strings.Contains(line, "Read at ") {
							t.Log("race-access read")
						}
						if strings.Contains(line, "Write at ") {
							t.Log("race-access write")
						}
						if strings.Contains(line, "Previous read at ") {
							t.Log("race-access previous-read")
						}
						if strings.Contains(line, "Previous write at ") {
							t.Log("race-access previous-write")
						}
						if strings.Contains(line, "github.com/fatedier/frp/client.(*Service).") || strings.Contains(line, "github.com/megamen32/gptadmin/bezhook/internal/bezhook.") {
							t.Log("race-function", strings.TrimSpace(line))
						}
						fields := strings.Fields(line)
						if len(fields) != 0 && strings.Contains(fields[0], ".go:") {
							t.Log("race-site", filepath.Base(fields[0]))
						}
					}
				}
				t.Fatalf("production fanout shutdown failed: %v (%s)", err, kind)
			}
			return
		}
		status, marker := request()
		if os.Getenv("QA_NODE_BIN") != "" {
			deadline := time.Now().Add(10 * time.Second)
			for !marker && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
				status, marker = request()
			}
		}
		if os.Getenv("QA_NODE_BIN") != "" && (status != 200 || !marker) {
			t.Fatalf("real node /version not available through relay: HTTP %d; marker=%t", status, marker)
		}
		if os.Getenv("QA_NODE_BIN") != "" {
			issuerStatus, issuerBody := requestPath("/.well-known/oauth-authorization-server")
			var metadata struct {
				Issuer string `json:"issuer"`
			}
			if issuerStatus != http.StatusOK || json.Unmarshal(issuerBody, &metadata) != nil || metadata.Issuer != "https://"+id.Label+".t.became.bezrabotnyi.com" {
				t.Fatal("real node public metadata issuer mismatch")
			}
			if status, _ := requestPath("/_gptadmin/ingress-readyz"); status != http.StatusNotFound {
				t.Fatal("proxied Reader gained local readiness access")
			}
			if status, _ := requestPath("/admin/api/overview"); status != http.StatusUnauthorized {
				t.Fatalf("uncredentialed Reader admin status %d", status)
			}
			_, _ = io.WriteString(stdin, "stop\n")
			_ = stdin.Close()
			if err := child.Wait(); err != nil {
				t.Fatal("node fixture shutdown failed")
			}
			if status, marker = request(); status == 200 || marker {
				t.Fatal("node route not withdrawn")
			}
			continue
		}
		category := wait("PEER_CATEGORY ")
		t.Log(category)
		if category != "PEER_CATEGORY loopback" || status != 200 || !marker {
			t.Fatalf("unexpected fixture result: category=%s HTTP=%d marker=%t", category, status, marker)
		}
		t.Logf("managed request: HTTP %d; marker delivered=true", status)
		_, _ = io.WriteString(stdin, "stop\n")
		_ = stdin.Close()
		if err := child.Wait(); err != nil {
			kind := "other"
			if strings.Contains(childError.String(), "DATA RACE") {
				kind = "data-race"
				for _, line := range strings.Split(childError.String(), "\n") {
					if strings.Contains(line, "Read at ") {
						t.Log("race-access read")
					}
					if strings.Contains(line, "Write at ") {
						t.Log("race-access write")
					}
					if strings.Contains(line, "Previous read at ") {
						t.Log("race-access previous-read")
					}
					if strings.Contains(line, "Previous write at ") {
						t.Log("race-access previous-write")
					}
					if strings.Contains(line, "github.com/fatedier/frp/client.(*Service).") {
						t.Log("race-function", strings.TrimSpace(line))
					}
					fields := strings.Fields(line)
					if len(fields) != 0 && strings.Contains(fields[0], ".go:") {
						t.Log("race-site", filepath.Base(fields[0]))
					}
				}
			}
			if strings.Contains(childError.String(), "panic:") {
				kind = "panic"
			}
			t.Fatalf("fixture child shutdown failed: %v (%s)", err, kind)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, marker = request()
			if !marker {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("managed route did not withdraw")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if status == 200 {
			t.Fatal("withdrawn route returned success")
		}
	}
	_ = unrelated.(*net.TCPListener).SetDeadline(time.Now().Add(150 * time.Millisecond))
	if conn, err := unrelated.Accept(); err == nil {
		conn.Close()
		t.Fatal("unrelated port received a connection")
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatal(err)
	}
}
