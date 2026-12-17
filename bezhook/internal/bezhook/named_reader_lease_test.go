package bezhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
)

// Each fixture gets a new network namespace and binds this port first.
const fixtureReaderPort = "18443"

// The child and every process it starts share a network namespace with only
// loopback, so even the CLI's hardcoded public defaults cannot reach the fleet.
func TestFreshNamedReaderHTTPSLease(t *testing.T) {
	if os.Getenv("BEZHOOK_NAMED_CHILD") == "1" {
		testNamedReaderLease(t)
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("network namespace fixture requires Linux")
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Fatal("network namespace fixture requires bwrap")
	}
	root := t.TempDir()
	sandbox := []string{"--unshare-user", "--unshare-net", "--uid", "0", "--gid", "0", "--cap-drop", "ALL", "--ro-bind", "/", "/", "--dev", "/dev", "--bind", root, root}
	probe := exec.Command("bwrap", append(append([]string{}, sandbox...), "/bin/true")...)
	if out, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("network namespace unavailable: %v: %s", err, out)
	}
	module, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(root, "bezhook")
	frps := filepath.Join(root, "frps")
	build := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = module
		// A clean runner needs the pinned relay module before network isolation.
		cmd.Env = append(os.Environ(), "GOFLAGS=-tags=noweb")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture build: %v\n%s", err, out)
		}
	}
	build("go", "build", "-ldflags", "-X main.readerPort="+fixtureReaderPort, "-o", cli, "./cmd/bezhook")
	build("python3", "build_reader_frps.py", frps)
	hosts := filepath.Join(root, "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost became.bezrabotnyi.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := append(sandbox, "--ro-bind", hosts, "/etc/hosts", os.Args[0], "-test.run=^TestFreshNamedReaderHTTPSLease$", "-test.v")
	cmd := exec.Command("bwrap", args...)
	cmd.Env = append(os.Environ(), "BEZHOOK_NAMED_CHILD=1", "FIXTURE_CLI="+cli, "FIXTURE_FRPS="+frps, "FIXTURE_ROOT="+root, "TMPDIR="+root)
	out, err := cmd.CombinedOutput()
	t.Logf("isolated fixture:\n%s", out)
	if err != nil {
		t.Fatalf("isolated reader test: %v", err)
	}
}

type namedReaderFixture struct {
	start         func(string, ...string) *readerProcess
	readMarker    func(string, string) bool
	openStream    func(string) (*http.Response, error)
	selectGateway func(int)
	firstStop     <-chan func()
}

type readerProcess struct {
	cmd  *exec.Cmd
	log  string
	done <-chan error
}

func withNamedReaderFixture(t *testing.T, exercise func(namedReaderFixture)) {
	root := os.Getenv("FIXTURE_ROOT")
	l, err := net.Listen("tcp", "127.0.0.1:"+fixtureReaderPort)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	listen := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	policy := readergate.Secure("1MB")
	firstStop := make(chan func(), 1)
	var logins, proxies, work, user, ping, closes atomic.Int64
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("op") {
		case "Login":
			logins.Add(1)
		case "NewProxy":
			proxies.Add(1)
		case "NewWorkConn":
			work.Add(1)
		case "NewUserConn":
			user.Add(1)
		case "Ping":
			ping.Add(1)
		case "CloseProxy":
			if closes.Add(1) == 1 {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error("failed to record owner stop")
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				policy.ServeHTTP(w, r)
				endpoint := "http://" + r.Host + r.URL.RequestURI()
				firstStop <- func() {
					resp, err := http.Post(endpoint, "application/json", bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
				}
				return
			}
		}
		policy.ServeHTTP(w, r)
	}))
	defer gate.Close()
	defer func() {
		t.Logf("gate operations: login=%d proxy=%d work=%d user=%d ping=%d close=%d", logins.Load(), proxies.Load(), work.Load(), user.Load(), ping.Load(), closes.Load())
	}()
	gateURL, _ := url.Parse(gate.URL)
	var control, public [2]*httputil.ReverseProxy
	for i := range control {
		bind, web := listen(), listen()
		bindPort, webPort := bind.Addr().(*net.TCPAddr).Port, web.Addr().(*net.TCPAddr).Port
		bind.Close()
		web.Close()
		config := fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nproxyBindAddr = \"127.0.0.1\"\nvhostHTTPPort = %d\nsubDomainHost = \"t.became.bezrabotnyi.com\"\ntransport.tcpMux = false\n[[httpPlugins]]\nname = \"gate\"\naddr = %q\npath = \"/\"\nops = [\"Login\", \"NewProxy\", \"CloseProxy\", \"NewWorkConn\", \"NewUserConn\"]\n", bindPort, webPort, gateURL.Host)
		configPath := filepath.Join(root, fmt.Sprintf("frps-%d.toml", i))
		if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		logPath := filepath.Join(root, fmt.Sprintf("frps-%d.log", i))
		logFile, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		frps := exec.Command(os.Getenv("FIXTURE_FRPS"), "-c", configPath)
		frps.Stdout, frps.Stderr = logFile, logFile
		if err := frps.Start(); err != nil {
			t.Fatal(err)
		}
		logFile.Close()
		defer func() { _ = frps.Process.Kill(); _ = frps.Wait() }()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(30 * time.Millisecond) {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", bindPort), 100*time.Millisecond)
			if err == nil {
				c.Close()
				break
			}
			if time.Now().After(deadline) {
				data, _ := os.ReadFile(logPath)
				t.Fatalf("frps unavailable: %s", data)
			}
		}
		controlURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", bindPort))
		webURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", webPort))
		control[i], public[i] = httputil.NewSingleHostReverseProxy(controlURL), httputil.NewSingleHostReverseProxy(webURL)
		control[i].ErrorLog, public[i].ErrorLog = log.New(io.Discard, "", 0), log.New(io.Discard, "", 0)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fixture"}, DNSNames: []string{"became.bezrabotnyi.com", "*.t.became.bezrabotnyi.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	ca := filepath.Join(root, "ca.pem")
	if err := os.WriteFile(ca, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	var selected atomic.Int32
	edge := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gateway := selected.Load()
		if r.URL.Path == "/~!frp" {
			control[gateway].ServeHTTP(w, r)
		} else {
			public[gateway].ServeHTTP(w, r)
		}
	}), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	go edge.ServeTLS(l, "", "")
	defer edge.Close()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, l.Addr().String())
	}}}
	start := func(marker string, args ...string) *readerProcess {
		t.Helper()
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, marker)
			if r.URL.Path == "/stream" {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		}))
		t.Cleanup(origin.Close)
		originURL, _ := url.Parse(origin.URL)
		_, port, _ := net.SplitHostPort(originURL.Host)
		home, err := os.MkdirTemp(root, "home-")
		if err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(root, fmt.Sprintf("cli-%d.log", time.Now().UnixNano()))
		f, err := os.Create(output)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Getenv("FIXTURE_CLI"), append([]string{port}, args...)...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=/nonexistent"}
		cmd.Stdout, cmd.Stderr = f, f
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		f.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		return &readerProcess{cmd: cmd, log: output, done: done}
	}
	readMarker := func(address, marker string) bool {
		req, _ := http.NewRequest("GET", address, nil)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == 200 && string(b) == marker
	}
	streamClient := &http.Client{Transport: client.Transport}
	exercise(namedReaderFixture{start: start, readMarker: readMarker, openStream: streamClient.Get, firstStop: firstStop, selectGateway: func(i int) { selected.Store(int32(i)) }})
	if user.Load() == 0 {
		t.Fatal("named HTTP traffic did not check the live lease at connection use")
	}
}

func testNamedReaderLease(t *testing.T) {
	withNamedReaderFixture(t, func(f namedReaderFixture) {
		const namedURL = "https://myapp.t.became.bezrabotnyi.com"
		urlPattern := regexp.MustCompile(`https://[a-zA-Z0-9.-]+`)
		plainPattern := regexp.MustCompile(`^https://u-[a-f0-9]+\.t\.became\.bezrabotnyi\.com$`)
		logs := func(p *readerProcess) string { b, _ := os.ReadFile(p.log); return string(b) }
		waitServing := func(p *readerProcess, expected, marker string) string {
			t.Helper()
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				text := logs(p)
				urls := urlPattern.FindAllString(text, -1)
				if len(urls) > 0 {
					if len(urls) != 1 || (expected != "" && urls[0] != expected) || (expected == "" && !plainPattern.MatchString(urls[0])) {
						t.Fatalf("unexpected advertised URL: %q; output: %s", urls, text)
					}
					if f.readMarker(urls[0], marker) {
						return urls[0]
					}
				}
				select {
				case err := <-p.done:
					t.Fatalf("reader exited before serving: %v; output: %s", err, text)
				default:
				}
			}
			t.Fatalf("reader did not serve %q over verified HTTPS: %s", marker, logs(p))
			return ""
		}
		waitExit := func(p *readerProcess, nonzero bool) {
			t.Helper()
			select {
			case err := <-p.done:
				if (err != nil) != nonzero {
					t.Fatalf("unexpected exit %v: %s", err, logs(p))
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("reader did not exit promptly: %s", logs(p))
			}
		}
		reject := func(name string) {
			t.Helper()
			p := f.start("rejected-"+name, "--sub", name, "--ttl", "30s")
			waitExit(p, true)
			if urls := urlPattern.FindAllString(logs(p), -1); len(urls) != 0 {
				t.Fatalf("rejected %q advertised URL %q", name, urls)
			}
		}
		plain := f.start("plain-origin", "--ttl", "0")
		plainURL := waitServing(plain, "", "plain-origin")
		t.Logf("plain reader served its own marker over verified HTTPS: %s", plainURL)
		owner := f.start("owner-origin", "--sub", "myapp", "--ttl", "60s")
		waitServing(owner, namedURL, "owner-origin")
		if f.readMarker(namedURL, "plain-origin") {
			t.Fatal("named reader reached plain origin")
		}
		// Switch only after the owner has served; revert before checking it again.
		f.selectGateway(1)
		reject("MyApp")
		reject("admin")
		reject("u-" + strings.Repeat("a", 32))
		f.selectGateway(0)
		if !f.readMarker(namedURL, "owner-origin") {
			t.Fatal("owner stopped serving after competing registration")
		}
		if err := owner.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(owner, false)
		var staleStop func()
		select {
		case staleStop = <-f.firstStop:
		case <-time.After(5 * time.Second):
			t.Fatal("gateway did not confirm owner stop")
		}
		if f.readMarker(namedURL, "owner-origin") {
			t.Fatal("owner still served after stop")
		}
		f.selectGateway(1)
		second := f.start("second-origin", "--sub", "myapp", "--ttl", "8s")
		waitServing(second, namedURL, "second-origin")
		staleStop()
		f.selectGateway(0)
		reject("myapp")
		f.selectGateway(1)
		if !f.readMarker(namedURL, "second-origin") {
			t.Fatal("stale stop removed the replacement")
		}
		waitExit(second, false)
		if f.readMarker(namedURL, "second-origin") {
			t.Fatal("second owner still served after expiry")
		}
		f.selectGateway(0)
		third := f.start("third-origin", "--sub", "myapp", "--ttl", "60s")
		waitServing(third, namedURL, "third-origin")
		if err := third.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(third, false)

		started := time.Now()
		streamOwner := f.start("stream-origin", "--sub", "myapp", "--ttl", "12s")
		waitServing(streamOwner, namedURL, "stream-origin")
		resp, err := f.openStream(namedURL + "/stream")
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		defer resp.Body.Close()
		marker := make([]byte, len("stream-origin"))
		if _, err := io.ReadFull(resp.Body, marker); err != nil || resp.StatusCode != http.StatusOK || string(marker) != "stream-origin" {
			t.Fatalf("stream did not deliver origin bytes: status=%d marker=%q error=%v", resp.StatusCode, marker, err)
		}
		if time.Since(started) >= 10*time.Second {
			t.Fatal("stream started too late to test expiry")
		}
		// The fixture only runs inside Linux bwrap; stop the CLI, not the relay.
		if err := streamOwner.cmd.Process.Signal(syscall.Signal(19)); err != nil {
			t.Fatalf("freeze reader: %v", err)
		}
		closed := make(chan error, 1)
		go func() { _, err := io.Copy(io.Discard, resp.Body); closed <- err }()
		select {
		case err := <-closed:
			t.Fatalf("stream closed before lease expiry: %v", err)
		case <-time.After(time.Until(started.Add(11 * time.Second))):
		}
		select {
		case err := <-closed:
			if err != nil && err != io.ErrUnexpectedEOF {
				t.Fatalf("stream ended with an unexpected error: %v", err)
			}
		case <-time.After(time.Until(started.Add(20 * time.Second))):
			t.Fatal("relay did not close the frozen reader's stream at lease expiry")
		}
		f.selectGateway(1)
		replacement := f.start("stream-replacement", "--sub", "myapp", "--ttl", "60s")
		waitServing(replacement, namedURL, "stream-replacement")
		t.Log("verified named HTTPS: exclusive across gateways, reserved denial, stop, stale stop, expiry and reclaim")
	})
}
