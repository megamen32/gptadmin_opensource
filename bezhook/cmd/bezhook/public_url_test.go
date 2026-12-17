package main_test

// Black-box contract of the bezhook binary. The tests run the real command
// against a real frps child process and check the printed lines, exit code,
// working directory and served content. One opt-in test needs the live fleet.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const domain = "t.became.bezrabotnyi.com"

const onlineWait = 20 * time.Second

var (
	buildMu   sync.Mutex
	buildPath string
	buildDir  string
	buildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// bin builds the real command once per test run.
func bin(t *testing.T) string {
	t.Helper()
	buildMu.Lock()
	defer buildMu.Unlock()
	if buildPath == "" && buildErr == nil {
		buildDir, buildErr = os.MkdirTemp("", "bezhook-blackbox-")
		for _, target := range []struct{ name, pkg string }{{"bezhook", "."}, {"frps", "github.com/fatedier/frp/cmd/frps"}} {
			if buildErr != nil {
				break
			}
			path := filepath.Join(buildDir, target.name)
			if out, err := exec.Command("go", "build", "-tags=noweb", "-mod=readonly", "-o", path, target.pkg).CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("go build %s: %v\n%s", target.name, err, tail(string(out), 600))
			} else if target.name == "bezhook" {
				buildPath = path
			}
		}
	}
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return buildPath
}

func tail(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[len(text)-limit:]
}

// freePort reserves and releases a loopback port, away from the reader gates.
func freePort(t *testing.T) int {
	t.Helper()
	for range 20 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if port < 26470 || port > 26472 {
			return port
		}
	}
	t.Fatal("no free loopback port outside the reader range")
	return 0
}

// stand is one isolated fleet: a fixture origin, a real frps and the binary.
type stand struct {
	bin      string
	token    string
	bind     int
	vhost    int
	local    int
	sentinel string
}

func newStand(t *testing.T) *stand {
	st := newStoppedStand(t)
	st.startServer(t)
	return st
}

func newStoppedStand(t *testing.T) *stand {
	t.Helper()
	st := &stand{bin: bin(t)}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, st.sentinel)
	}))
	t.Cleanup(origin.Close)
	st.local = origin.Listener.Addr().(*net.TCPAddr).Port
	st.bind = freePort(t)
	for st.vhost == 0 || st.vhost == st.bind {
		st.vhost = freePort(t)
	}
	st.token = "blackbox-secret-" + strconv.Itoa(st.bind)
	st.sentinel = "bezhook-blackbox-" + strconv.Itoa(st.bind)
	return st
}

func (st *stand) startServer(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	config := fmt.Sprintf(`bindAddr = "127.0.0.1"
proxyBindAddr = "127.0.0.1"
bindPort = %d
vhostHTTPPort = %d
subDomainHost = %q
auth.method = "token"
auth.token = %q
log.to = "console"
`, st.bind, st.vhost, domain, st.token)
	path := filepath.Join(dir, "frps.toml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(buildDir, "frps"), "-c", path)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	deadline := time.Now().Add(15 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(st.bind)), 300*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("frps did not start listening")
		}
		select {
		case <-done:
			t.Fatal("frps exited before listening")
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestMixedGatewaysServeAndRelease(t *testing.T) {
	good, bad := newStand(t), newStand(t)
	endpoints := fmt.Sprintf("127.0.0.1:%d,127.0.0.1:%d", bad.bind, good.bind)
	p := good.start(t, "--endpoints", endpoints, "--sub", "mixed", "--token", good.token)
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("valid gateway did not come online: %s", p.out)
	}
	if !p.waitLine(t, "login rejected", onlineWait) || !strings.Contains(p.stderr.String(), fmt.Sprintf("[!!] 127.0.0.1:%d", bad.bind)) {
		t.Fatal("missing login rejection from the other gateway on stderr")
	}
	if !strings.Contains(p.out.String(), "URL:      https://mixed."+domain) {
		t.Fatalf("expected printed URL: %s", p.out)
	}
	if status, body := good.served(t, "mixed"); status != http.StatusOK || body != good.sentinel {
		t.Fatalf("valid gateway: HTTP %d %q", status, body)
	}
	if _, body := bad.served(t, "mixed"); body == good.sentinel {
		t.Fatal("gateway with a different token served the tunnel")
	}
	p.stop(t)
	if !good.released(t, "mixed") {
		t.Error("stopped tunnel did not release its name")
	}
	for _, secret := range []string{good.token, bad.token} {
		if strings.Contains(p.out.String(), secret) {
			t.Error("combined output disclosed a token")
		}
	}
}

func TestTransientInitialDisconnectRetries(t *testing.T) {
	st := newStoppedStand(t)
	var listener net.Listener
	for {
		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if listener.Addr().(*net.TCPAddr).Port != st.vhost {
			break
		}
		_ = listener.Close()
	}
	t.Cleanup(func() { _ = listener.Close() })
	st.bind = listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		_ = listener.Close()
		accepted <- err
	}()
	p := st.start(t, "--sub", "retry", "--token", st.token)
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(onlineWait):
		t.Fatal("client did not attempt the initial connection")
	}
	st.startServer(t)
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("client did not reconnect: %s", p.out)
	}
	if !strings.Contains(p.out.String(), "URL:      https://retry."+domain) {
		t.Fatalf("expected printed URL: %s", p.out)
	}
	if status, body := st.served(t, "retry"); status != http.StatusOK || body != st.sentinel {
		t.Fatalf("retried tunnel: HTTP %d %q", status, body)
	}
}

// output is everything the command printed so far.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *output) writer() io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.text.Write(p)
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

type proc struct {
	cmd     *exec.Cmd
	out     *output
	stderr  *output
	dir     string
	done    chan struct{}
	mu      sync.Mutex
	exited  error
	stopped bool
}

// start runs bezhook against this stand's frps, with no inherited settings.
func (st *stand) start(t *testing.T, args ...string) *proc {
	t.Helper()
	base := []string{
		strconv.Itoa(st.local), "--host", "127.0.0.1",
		"--config", filepath.Join(t.TempDir(), "absent.toml"),
		"--domain", domain, "--endpoints", "127.0.0.1:" + strconv.Itoa(st.bind),
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BEZHOOK_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			env = append(env, kv)
		}
	}
	home := t.TempDir()
	return launch(t, st.bin, append(base, args...), append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config")))
}

// launch starts the real command with the given environment and captures
// everything it prints.
func launch(t *testing.T, binPath string, args, env []string) *proc {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = env
	cmd.Dir = t.TempDir()
	out := &output{}
	stderr := &output{}
	cmd.Stdout, cmd.Stderr = out.writer(), io.MultiWriter(stderr.writer(), out.writer())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{cmd: cmd, out: out, stderr: stderr, dir: cmd.Dir, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exited = err
		p.mu.Unlock()
		close(p.done)
	}()
	t.Cleanup(func() { p.stop(t) })
	return p
}

func (p *proc) checkNoDefaultLog(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(p.dir, "default.log")); err == nil {
		t.Error("bezhook must not create default.log in its working directory")
	} else if !os.IsNotExist(err) {
		t.Errorf("check default.log: %v", err)
	}
}

// waitLine reports whether a line containing needle appears before the limit.
func (p *proc) waitLine(t *testing.T, needle string, limit time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if strings.Contains(p.out.String(), needle) {
			return true
		}
		select {
		case <-p.done:
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}

// waitExit waits for the command to end on its own and returns its exit code.
func (p *proc) waitExit(t *testing.T, limit time.Duration) int {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(limit):
		t.Fatalf("bezhook did not stop within %s; output:\n%s", limit, p.out)
	}
	return p.code()
}

func (p *proc) code() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var exit *exec.ExitError
	if errors.As(p.exited, &exit) {
		return exit.ExitCode()
	}
	return 0
}

// stop ends the command once; later calls return at once.
func (p *proc) stop(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	already := p.stopped
	p.stopped = true
	p.mu.Unlock()
	if already {
		return
	}
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// served asks frps for a subdomain the way a gateway does: by Host header.
func (st *stand) served(t *testing.T, sub string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(st.vhost)+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = sub + "." + domain
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, "transport error: " + err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(body)
}

// released waits until the name no longer reaches the fixture origin.
func (st *stand) released(t *testing.T, sub string) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, body := st.served(t, sub); body != st.sentinel {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func TestPrintedURLServesLocalPortWhileOnline(t *testing.T) {
	st := newStand(t)
	p := st.start(t, "--sub", "demo", "--token", st.token)
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("no gateway reported online within %s; output:\n%s", onlineWait, p.out)
	}
	if want := "URL:      https://demo." + domain; !strings.Contains(p.out.String(), want) {
		t.Fatalf("the printed URL must be %q; output:\n%s", want, p.out)
	}
	status, body := st.served(t, "demo")
	if status != http.StatusOK || body != st.sentinel {
		t.Fatalf("the printed URL must serve the local port: got HTTP %d %q, want %q", status, body, st.sentinel)
	}
	if _, body := st.served(t, "other"); body == st.sentinel {
		t.Fatal("another subdomain reached the same local port")
	}
	p.stop(t)
	p.checkNoDefaultLog(t)
	if !st.released(t, "demo") {
		t.Fatal("after bezhook stops the subdomain must be released")
	}
}

func TestUnauthenticatedTunnelEndsWithError(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"wrong token", []string{"--token", "not-the-fleet-secret"}},
		{"no token", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newStand(t)
			p := st.start(t, append([]string{"--sub", "orphan"}, tc.args...)...)
			exited := false
			select {
			case <-p.done:
				exited = true
			case <-time.After(onlineWait):
				t.Errorf("unauthenticated tunnel stayed up for %s without a gateway online", onlineWait)
				p.stop(t)
			}
			if exited && p.code() == 0 {
				t.Error("an unauthenticated tunnel must end with a non-zero exit code")
			}
			gateway := "127.0.0.1:" + strconv.Itoa(st.bind)
			text := p.stderr.String()
			if !strings.Contains(text, "[!!]") || !strings.Contains(text, gateway) || !regexp.MustCompile(`(?i)token|auth|login`).MatchString(text) || !regexp.MustCompile(`(?i)reject|fail|invalid|incorrect|mismatch|denied|error`).MatchString(text) {
				t.Errorf("stderr must contain [!!], gateway %s, and a login or token rejection", gateway)
			}
			for _, secret := range []string{st.token, "not-the-fleet-secret"} {
				if strings.Contains(p.out.String(), secret) {
					t.Error("CLI output must not disclose a token")
				}
			}
			p.checkNoDefaultLog(t)
		})
	}
}

func TestLeaseExpiryStopsAndReleasesName(t *testing.T) {
	st := newStand(t)
	p := st.start(t, "--sub", "short", "--token", st.token, "--ttl", "6s")
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("no gateway reported online within %s; output:\n%s", onlineWait, p.out)
	}
	if status, body := st.served(t, "short"); status != http.StatusOK || body != st.sentinel {
		t.Fatalf("lease must serve the local port: got HTTP %d %q", status, body)
	}
	started := time.Now()
	if code := p.waitExit(t, 40*time.Second); code != 0 {
		t.Fatalf("a lease that expires ends cleanly, got exit code %d; output:\n%s", code, p.out)
	}
	if time.Since(started) > 30*time.Second {
		t.Fatalf("the lease outlived its ttl by far: %s", time.Since(started))
	}
	if !st.released(t, "short") {
		t.Fatal("an expired lease must release the subdomain")
	}
	p.checkNoDefaultLog(t)
}

// TestLiveFleetServesPrintedURL checks the real fleet. Every gateway can be
// "online" while the public entry still answers with something else, so the
// only proof is the page the printed URL returns.
func TestLiveFleetServesPrintedURL(t *testing.T) {
	config := os.Getenv("BEZHOOK_LIVE_CONFIG")
	if config == "" {
		t.Skip("set BEZHOOK_LIVE_CONFIG to a protected TOML with the fleet token; " +
			"BEZHOOK_LIVE_ENTRIES=ip,ip lists entries that must serve the URL (default: where the domain resolves)")
	}
	sentinel := "bezhook-live-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, sentinel)
	}))
	t.Cleanup(origin.Close)

	var key [4]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	sub := "qa-" + hex.EncodeToString(key[:])
	port := origin.Listener.Addr().(*net.TCPAddr).Port
	p := launch(t, bin(t), []string{
		strconv.Itoa(port), "--config", config, "--sub", sub, "--ttl", "10m",
	}, os.Environ())
	if !p.waitLine(t, "online", onlineWait) {
		t.Fatalf("no gateway reported online within %s; output:\n%s", onlineWait, p.out)
	}

	host := sub + "." + domain
	entries := strings.FieldsFunc(os.Getenv("BEZHOOK_LIVE_ENTRIES"), func(r rune) bool { return r == ',' || r == ' ' })
	if len(entries) == 0 {
		var err error
		if entries, err = net.LookupHost(domain); err != nil {
			t.Fatalf("resolve %s or set BEZHOOK_LIVE_ENTRIES: %v", domain, err)
		}
	}
	for _, entry := range entries {
		status, body, err := fetchThrough(entry, host)
		if err != nil || status != http.StatusOK || body != sentinel {
			t.Errorf("entry %s does not serve the printed URL %s: HTTP %d, error %v, body %q",
				entry, "https://"+host, status, err, tail(body, 120))
		}
	}
	p.stop(t)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, body, _ := fetchThrough(entries[0], host); body != sentinel {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("after bezhook stops the entry %s still serves the page", entries[0])
}

// fetchThrough sends one HTTP/1.1 request to an entry address with the
// hostname as SNI, the way a browser reaches it through that entry.
func fetchThrough(entry, host string) (int, string, error) {
	transport := &http.Transport{
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := &net.Dialer{}
			return tls.DialWithDialer(d, "tcp", net.JoinHostPort(entry, "443"), &tls.Config{ServerName: host})
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 12 * time.Second}
	resp, err := client.Get("https://" + host + "/")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(body), nil
}
