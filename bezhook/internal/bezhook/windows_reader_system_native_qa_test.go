//go:build windows && readerintegration

package bezhook

import (
	"bytes"
	"context"
	"crypto/tls"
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
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var qaSystemLabelPattern = regexp.MustCompile(`^u-[0-9a-f]{32}$`)

// qaSystemEnvMarkers decides whether the activated node.env carries the SYSTEM activation contract.
func qaSystemEnvMarkers(data []byte, label string) bool {
	return bytes.Contains(data, []byte("PUBLIC_ORIGIN=https://"+label)) && bytes.Contains(data, []byte("BEZHANDS_MANAGED_READER_IDENTITY_DIR="))
}

// qaSystemTaskHit picks the machine task whose action points into the install dir and whose principal is SYSTEM.
func qaSystemTaskHit(report, install string) (name, principal string, ok bool) {
	for _, line := range strings.Split(report, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "|", 3)
		if len(parts) != 3 || !strings.Contains(strings.ToLower(parts[2]), strings.ToLower(install)) {
			continue
		}
		if parts[0] != "" && (parts[1] == "S-1-5-18" || strings.Contains(strings.ToUpper(parts[1]), "SYSTEM")) {
			return parts[0], parts[1], true
		}
	}
	return "", "", false
}

func TestWindowsReaderSystemNative(t *testing.T) {
	if os.Getenv("QA_WINDOWS_SYSTEM") != "1" {
		t.Fatal("SYSTEM activation fixture must be explicitly enabled")
	}
	install := os.Getenv("QA_SYSTEM_DIR")
	if install == "" {
		t.Fatal("QA_SYSTEM_DIR is not configured")
	}
	who := qaPS(t, `$id=[Security.Principal.WindowsIdentity]::GetCurrent(); if ($id.User.Value -ne 'S-1-5-18') { throw 'real SYSTEM principal required' }; $os=Get-CimInstance Win32_OperatingSystem; [Console]::WriteLine(('USER='+$id.Name+' SID='+$id.User.Value)); [Console]::WriteLine(('OS='+$os.Caption+' VERSION='+$os.Version+' BUILD='+$os.BuildNumber))`)
	qaLog(t, who)
	qaSystemScenario(t, install)
}

func qaSystemScenario(t *testing.T, install string) {
	root := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(install) })
	t.Cleanup(func() {
		qaCleanupPS(t, `foreach ($t in Get-ScheduledTask -ErrorAction SilentlyContinue) { foreach ($a in @($t.Actions)) { if ((([string]$a.Execute)+' '+([string]$a.Arguments)) -like ('*'+$env:QA_SYSTEM_DIR+'*')) { Unregister-ScheduledTask -TaskName $t.TaskName -Confirm:$false -ErrorAction SilentlyContinue; break } } }`)
	})
	t.Cleanup(func() {
		qaCleanupPS(t, `Get-Process -Name gptadmin-node -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq (Join-Path $env:QA_SYSTEM_DIR 'bin\gptadmin-node.exe') } | Stop-Process -Force -ErrorAction SilentlyContinue`)
	})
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
	issuer := qaIssuer(t, http.HandlerFunc(httputil.NewSingleHostReverseProxy(publicURL).ServeHTTP))
	proxy := qaProxy(t, issuer.Listener.Addr().String())
	archive := qaPackage(t, root)
	env := append(os.Environ(), "PACKAGE_URL="+archive, "GPTADMIN_DIR="+install, "GPTADMIN_INSTALL_ROLE=node", "GPTADMIN_HUB_PORT="+strconv.Itoa(hubPort), "SHELLMCP_PORT="+strconv.Itoa(shellPort), "SHELLMCP_BIND=127.0.0.1", "GPTADMIN_MESH_MODE=off", "GPTADMIN_AUTH_MODE=legacy", "BEZHANDS_READER_FIXTURE_TLS_PORT="+strconv.Itoa(control.Listener.Addr().(*net.TCPAddr).Port), "HTTPS_PROXY="+proxy.URL, "NO_PROXY=127.0.0.1,localhost", "PUBLIC_ORIGIN=", "MCP_RESOURCE=", "GPTADMIN_NODE_PUBLIC_URL=")
	log, err := os.Create(filepath.Join(os.Getenv("QA_EVIDENCE"), "system-installer.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", os.Getenv("QA_INSTALLER"), "-System", "-Role", "node", "-InstallDir", install, "-PackageUrl", archive, "-NoBrowserUse", "-NoComputerUse", "-NoSecrets")
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = env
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
			t.Error("SYSTEM installer process did not stop within 5s")
		}
	})
	if err := qaWait(t, child, 3*time.Minute, "SYSTEM installer"); err != nil {
		qaLog(t, "SYSTEM INSTALLER_TAIL_BEGIN")
		if tail, readErr := os.ReadFile(log.Name()); readErr == nil {
			lines := strings.Split(string(tail), "\n")
			if len(lines) > 40 {
				lines = lines[len(lines)-40:]
			}
			qaLog(t, strings.TrimRight(strings.Join(lines, "\n"), "\r\n"))
		}
		qaLog(t, "SYSTEM INSTALLER_TAIL_END")
		t.Fatalf("SYSTEM installer failed: %v", err)
	}
	qaLog(t, "SYSTEM INSTALLER_EXIT=0")
	label := qaCommand(t, os.Getenv("QA_IDENTITY"), "inspect", filepath.Join(install, "config", "reader"))
	if !qaSystemLabelPattern.MatchString(label) {
		t.Fatalf("identity inspect did not report a Reader label: %q", label)
	}
	qaLog(t, "SYSTEM IDENTITY_LABEL="+label)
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
	until := time.Now().Add(30 * time.Second)
	for !request() {
		if time.Now().After(until) {
			t.Fatal("SYSTEM Reader did not publish via local relay")
		}
		time.Sleep(100 * time.Millisecond)
	}
	qaLog(t, "SYSTEM RELAY_VERSION=PASS")
	data, err := os.ReadFile(filepath.Join(install, "node.env"))
	if err != nil || !qaSystemEnvMarkers(data, label) {
		t.Fatalf("activated node.env is missing SYSTEM activation markers: %v", err)
	}
	qaLog(t, "SYSTEM NODE_ENV_ORIGIN=https://"+label)
	qaLog(t, "SYSTEM NODE_ENV_IDENTITY_DIR=SET")
	if _, err := os.Stat(filepath.Join(install, "config", "reader.confirmed")); err != nil {
		t.Fatalf("reader confirmation marker is missing: %v", err)
	}
	qaLog(t, "SYSTEM READER_CONFIRMED=PASS")
	report := qaPS(t, `$dir=$env:QA_SYSTEM_DIR; $lines=@(); foreach ($t in Get-ScheduledTask) { foreach ($a in @($t.Actions)) { $s=([string]$a.Execute)+' '+([string]$a.Arguments); if ($s -like ('*'+$dir+'*')) { $lines += ($t.TaskName+'|'+[string]$t.Principal.UserId+'|'+$s) } } }; [Console]::Write([string]::Join([char]10, $lines))`)
	name, principal, ok := qaSystemTaskHit(report, install)
	if !ok {
		t.Fatalf("no machine task with a SYSTEM principal points into the install dir; report=%q", report)
	}
	qaLog(t, "SYSTEM TASK_NAME="+name)
	qaLog(t, "SYSTEM TASK_PRINCIPAL="+principal)
	ownerScript := `$exe=Join-Path $env:QA_SYSTEM_DIR 'bin\gptadmin-node.exe'; $p=Get-CimInstance Win32_Process -Filter "Name='gptadmin-node.exe'" | Where-Object { $_.ExecutablePath -eq $exe } | Select-Object -First 1; if (-not $p) { [Console]::WriteLine('OWNER_SID=PENDING'); exit 0 }; $o=Invoke-CimMethod -InputObject $p -MethodName GetOwnerSid; if ($o.ReturnValue -ne 0 -or -not $o.Sid) { [Console]::WriteLine('OWNER_SID=PENDING'); exit 0 }; [Console]::WriteLine('OWNER_SID='+$o.Sid)`
	var owner string
	until = time.Now().Add(20 * time.Second)
	for {
		owner = strings.TrimSpace(qaPS(t, ownerScript))
		if owner != "OWNER_SID=PENDING" {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no gptadmin-node process of this install dir was found")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if strings.TrimPrefix(owner, "OWNER_SID=") != "S-1-5-18" {
		t.Fatalf("node process owner is not SYSTEM: %q", owner)
	}
	qaLog(t, "SYSTEM PROCESS_OWNER_SID=S-1-5-18")
	qaLog(t, "SYSTEM PASS")
}
