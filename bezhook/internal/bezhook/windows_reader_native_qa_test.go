//go:build windows && readerintegration

package bezhook

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const qaSuffix = ".t.became.bezrabotnyi.com"

func qaPorts(t *testing.T, count int) []int {
	t.Helper()
	ports := make([]int, 0, count)
	listeners := make([]net.Listener, 0, count)
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()
	for len(ports) < count {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	return ports
}

func qaCommand(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s timed out after 20s", name)
	}
	if err != nil {
		t.Fatalf("%s failed: %v: %s", name, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCreateNativeFixtureCA(t *testing.T) {
	if os.Getenv("QA_PREPARE_CA") != "1" {
		t.Skip("fixture CA preparation not selected")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "Reader QA fixture root"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("QA_CA_CERT"), der, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("QA_CA_KEY"), keyDER, 0600); err != nil {
		t.Fatal(err)
	}
}

func qaLeaf(t *testing.T, dns []string, ips []net.IP) tls.Certificate {
	t.Helper()
	rootDER, err := os.ReadFile(os.Getenv("QA_CA_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := os.ReadFile(os.Getenv("QA_CA_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	rootKey, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "Reader QA fixture server"}, DNSNames: dns, IPAddresses: ips, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(45 * time.Minute), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der, rootDER}, PrivateKey: key}
}

func qaIssuer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(handler)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{qaLeaf(t, []string{"*" + qaSuffix}, nil)}}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func qaProxy(t *testing.T, target string) *httptest.Server {
	t.Helper()
	allowed := regexp.MustCompile(`^u-[0-9a-f]{32}\.t\.became\.bezrabotnyi\.com:443$`)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || !allowed.MatchString(r.Host) {
			http.Error(w, "invalid target", http.StatusForbidden)
			return
		}
		upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err != nil {
			http.Error(w, "edge unavailable", http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, client); upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); client.Close() }()
	}))
	t.Cleanup(s.Close)
	return s
}

func qaStart(t *testing.T, executable string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("relay process did not stop within 5s")
		}
	})
}

func qaPackage(t *testing.T, root string) string {
	t.Helper()
	name := filepath.Join(root, "package.zip")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for _, entry := range [][2]string{{"bin/gptadmin-node.exe", "QA_NODE"}, {"bin/gptadmin-reader-identity.exe", "QA_IDENTITY"}, {"bin/bezhook.exe", "QA_HOOK"}} {
		data, err := os.ReadFile(os.Getenv(entry[1]))
		if err != nil {
			t.Fatal(err)
		}
		w, err := z.Create(entry[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return name
}

func qaPS(t *testing.T, script string, env ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal("PowerShell command timed out after 20s")
	}
	if err != nil {
		t.Fatalf("PowerShell failed: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func qaCleanupPS(t *testing.T, script string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("PowerShell cleanup failed or timed out: %v: %s", err, out)
	}
}

type qaChild struct {
	cmd    *exec.Cmd
	done   chan error
	cancel context.CancelFunc
}

func qaWait(t *testing.T, child *qaChild, limit time.Duration, operation string) error {
	t.Helper()
	select {
	case err := <-child.done:
		return err
	case <-time.After(limit):
		child.cancel()
		t.Fatalf("%s timed out after %s", operation, limit)
		return nil
	}
}

func qaLog(t *testing.T, text string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(os.Getenv("QA_EVIDENCE"), "reader-observations.txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintln(f, text)
	t.Log(text)
}

func TestWindowsReaderNative(t *testing.T) {
	if os.Getenv("QA_WINDOWS_NATIVE") != "1" {
		t.Fatal("native fixture must be explicitly enabled")
	}
	who := qaPS(t, `$id=[Security.Principal.WindowsIdentity]::GetCurrent(); $p=New-Object Security.Principal.WindowsPrincipal($id); if ($p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'ordinary user required' }; $os=Get-CimInstance Win32_OperatingSystem; [Console]::WriteLine(('USER='+$id.Name+' SID='+$id.User.Value+' ADMIN=False')); [Console]::WriteLine(('OS='+$os.Caption+' VERSION='+$os.Version+' BUILD='+$os.BuildNumber))`)
	qaLog(t, who)
	for _, mode := range []string{"confirm", "mismatch", "abort"} {
		if !t.Run(mode, func(t *testing.T) { qaNativeScenario(t, mode) }) {
			t.FailNow()
		}
	}
}

func qaNativeScenario(t *testing.T, mode string) {
	scenario := mode
	root := t.TempDir()
	ports := qaPorts(t, 5)
	gatePort, frpsPort, httpPort, hubPort, shellPort := ports[0], ports[1], ports[2], ports[3], ports[4]
	qaStart(t, os.Getenv("QA_GATE"), "-port", strconv.Itoa(gatePort))
	conf := fmt.Sprintf("bindAddr = \"127.0.0.1\"\nbindPort = %d\nproxyBindAddr = \"127.0.0.1\"\nvhostHTTPPort = %d\nsubDomainHost = \"t.became.bezrabotnyi.com\"\ntransport.tcpMux = false\nlog.to = \"console\"\n[[httpPlugins]]\nname = \"gate\"\naddr = \"127.0.0.1:%d\"\npath = \"/\"\nops = [\"Login\", \"NewProxy\"]\n", frpsPort, httpPort, gatePort)
	config := filepath.Join(root, "frps.toml")
	if err := os.WriteFile(config, []byte(conf), 0600); err != nil {
		t.Fatal(err)
	}
	qaStart(t, os.Getenv("QA_FRPS"), "-c", config)
	for _, port := range []int{gatePort, frpsPort, httpPort} {
		until := time.Now().Add(10 * time.Second)
		for {
			c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 100*time.Millisecond)
			if err == nil {
				c.Close()
				break
			}
			if time.Now().After(until) {
				t.Fatal("local relay unavailable")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	frpURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", frpsPort))
	control := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(frpURL))
	control.TLS = &tls.Config{Certificates: []tls.Certificate{qaLeaf(t, nil, []net.IP{net.ParseIP("127.0.0.1")})}}
	control.StartTLS()
	t.Cleanup(control.Close)
	publicURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", httpPort))
	public := httputil.NewSingleHostReverseProxy(publicURL)
	block := make(chan struct{})
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(block) }) }
	issuer := qaIssuer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scenario == "abort" {
			<-block
		}
		if scenario == "mismatch" {
			_, _ = io.WriteString(w, `{"issuer":"https://wrong.invalid"}`)
			return
		}
		public.ServeHTTP(w, r)
	}))
	t.Cleanup(release)
	proxy := qaProxy(t, issuer.Listener.Addr().String())
	archive := qaPackage(t, root)
	install := filepath.Join(root, "install")
	key := filepath.Join(install, "config", "reader", "reader.key")
	installer := os.Getenv("QA_INSTALLER")
	localScript := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, installer) }))
	t.Cleanup(localScript.Close)
	oldPath := qaPS(t, `[Console]::Write([Environment]::GetEnvironmentVariable('Path','User'))`)
	t.Cleanup(func() { qaCleanupPS(t, `[Environment]::SetEnvironmentVariable('Path',$env:QA_OLD_PATH,'User')`) })
	_ = os.Setenv("QA_OLD_PATH", oldPath)
	cleanup := `Get-Process -Name gptadmin-node -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $env:QA_INSTALLED_NODE } | ForEach-Object { Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue }; $s=Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\Startup\gptadmin-node.cmd'; if ((Test-Path $s) -and (Get-Content -Raw $s).Contains($env:QA_INSTALL_DIR)) { Remove-Item $s -Force }`
	t.Cleanup(func() { qaCleanupPS(t, cleanup) })
	_ = os.Setenv("QA_INSTALLED_NODE", filepath.Join(install, "bin", "gptadmin-node.exe"))
	_ = os.Setenv("QA_INSTALL_DIR", install)
	env := append(os.Environ(), "PACKAGE_URL="+archive, "GPTADMIN_DIR="+install, "GPTADMIN_INSTALL_ROLE=node", "GPTADMIN_HUB_PORT="+strconv.Itoa(hubPort), "SHELLMCP_PORT="+strconv.Itoa(shellPort), "SHELLMCP_BIND=127.0.0.1", "GPTADMIN_MESH_MODE=off", "GPTADMIN_AUTH_MODE=legacy", "BEZHANDS_READER_FIXTURE_TLS_PORT="+strconv.Itoa(control.Listener.Addr().(*net.TCPAddr).Port), "HTTPS_PROXY="+proxy.URL, "NO_PROXY=127.0.0.1,localhost", "PUBLIC_ORIGIN=", "MCP_RESOURCE=", "GPTADMIN_NODE_PUBLIC_URL=")
	launch := func() *qaChild {
		log, err := os.Create(filepath.Join(root, "installer-"+mode+"-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `iwr -UseBasicParsing $env:QA_INSTALL_URL | iex`)
		cmd.WaitDelay = 2 * time.Second
		cmd.Env = append(env, "QA_INSTALL_URL="+localScript.URL+"/install_win.ps1")
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		child := &qaChild{cmd: cmd, done: make(chan error, 1), cancel: cancel}
		go func() { child.done <- cmd.Wait(); close(child.done) }()
		t.Cleanup(func() {
			cancel()
			select {
			case <-child.done:
			case <-time.After(5 * time.Second):
				t.Error("installer process did not stop within 5s")
			}
		})
		return child
	}
	child := launch()
	until := time.Now().Add(40 * time.Second)
	label := ""
	for time.Now().Before(until) {
		if _, err := os.Stat(key); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			inspect := exec.CommandContext(ctx, os.Getenv("QA_IDENTITY"), "inspect", filepath.Dir(key))
			inspect.WaitDelay = 2 * time.Second
			out, err := inspect.Output()
			timedOut := ctx.Err() != nil
			cancel()
			if timedOut {
				t.Fatal("identity inspection timed out after 5s")
			}
			if err == nil {
				label = strings.TrimSpace(string(out))
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if label == "" {
		t.Fatal("installer did not prepare Reader identity")
	}
	original, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(original)
	qaLog(t, fmt.Sprintf("%s IDENTITY_SHA256_BEFORE=%x", mode, hash))
	request := func() bool {
		req, _ := http.NewRequest(http.MethodGet, publicURL.String()+"/version", nil)
		req.Host = label + qaSuffix
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode == 200 && bytes.Contains(body, []byte(`"name":"gptadmin-go-hub"`))
	}
	until = time.Now().Add(30 * time.Second)
	for !request() {
		if time.Now().After(until) {
			t.Fatal("Reader did not publish via local relay")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mode == "abort" {
		_ = child.cmd.Process.Kill()
		_ = qaWait(t, child, 5*time.Second, "interrupted installer shutdown")
		release()
	} else {
		err := qaWait(t, child, 115*time.Second, "installer")
		if (mode == "mismatch") == (err == nil) {
			t.Fatalf("unexpected installer exit: %v", err)
		}
	}
	if mode != "confirm" {
		until = time.Now().Add(15 * time.Second)
		for request() {
			if time.Now().After(until) {
				t.Fatal("unconfirmed Reader remained published")
			}
			time.Sleep(100 * time.Millisecond)
		}
		if _, err := os.Stat(filepath.Join(install, "config", "reader.confirmed")); !os.IsNotExist(err) {
			t.Fatal("unverified Reader was promoted")
		}
		if mode == "mismatch" {
			data, err := os.ReadFile(filepath.Join(install, "node.env"))
			if err != nil || bytes.Contains(data, []byte("BEZHANDS_MANAGED_READER_IDENTITY_DIR=")) {
				t.Fatal("failed verification did not restore configuration")
			}
		}
		qaLog(t, mode+" WITHDRAWAL=PASS")
		if mode == "mismatch" {
			return
		}
		mode = "retry"
		child = launch()
		if err := qaWait(t, child, 115*time.Second, "retry"); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		until = time.Now().Add(15 * time.Second)
		for !request() {
			if time.Now().After(until) {
				t.Fatal("retry did not publish")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !request() {
		t.Fatal("confirmed Reader did not survive installer exit")
	}
	newKey, err := os.ReadFile(key)
	if err != nil || !bytes.Equal(original, newKey) {
		t.Fatal("Reader identity changed")
	}
	after := sha256.Sum256(newKey)
	qaLog(t, fmt.Sprintf("%s IDENTITY_SHA256_AFTER=%x", mode, after))
	path := qaPS(t, `[Console]::Write([Environment]::GetEnvironmentVariable('Path','User'))`)
	qaLog(t, mode+" PERSISTED_USER_PATH="+path)
	resolved := qaPS(t, `$env:Path=[Environment]::GetEnvironmentVariable('Path','Machine')+';'+[Environment]::GetEnvironmentVariable('Path','User'); (Get-Command bezhook.exe -CommandType Application).Source`)
	if !strings.EqualFold(resolved, filepath.Join(install, "bin", "bezhook.exe")) {
		t.Fatal("fresh PowerShell did not resolve installed BezHook")
	}
	qaLog(t, mode+" FRESH_PS_RESOLUTION=bezhook.exe")
	qaLog(t, mode+" FRESH_PS_SOURCE="+resolved)
	version := qaCommand(t, resolved, "--version")
	qaLog(t, mode+" BEZHOOK_VERSION="+version)
	qaLog(t, mode+" FRESH_PS_VERSION="+version)
	qaLog(t, mode+" FRESH_PS_PATH="+qaPS(t, `$env:Path=[Environment]::GetEnvironmentVariable('Path','Machine')+';'+[Environment]::GetEnvironmentVariable('Path','User'); [Console]::Write($env:Path)`))
	if mode == "confirm" {
		child = launch()
		if err := qaWait(t, child, 115*time.Second, "rerun"); err != nil {
			t.Fatalf("rerun failed: %v", err)
		}
		until = time.Now().Add(20 * time.Second)
		for !request() {
			if time.Now().After(until) {
				t.Fatal("rerun Reader unavailable")
			}
			time.Sleep(100 * time.Millisecond)
		}
		rerun, err := os.ReadFile(key)
		if err != nil || !bytes.Equal(original, rerun) {
			t.Fatal("rerun changed identity")
		}
		digest := sha256.Sum256(rerun)
		qaLog(t, fmt.Sprintf("rerun IDENTITY_SHA256_AFTER=%x", digest))
		metadata := struct {
			Issuer string `json:"issuer"`
		}{}
		req, _ := http.NewRequest(http.MethodGet, publicURL.String()+"/.well-known/oauth-authorization-server", nil)
		req.Host = label + qaSuffix
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(resp.Body).Decode(&metadata)
		resp.Body.Close()
		if err != nil || metadata.Issuer != "https://"+label+qaSuffix {
			t.Fatal("issuer differs from identity")
		}
		qaLog(t, "CONFIRMED_RERUN=PASS")
	}
}
