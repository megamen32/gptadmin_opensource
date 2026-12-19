package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

const offlineProcessEnv = "GPTADMIN_TEST_OFFLINE_PROCESS_CONFIG"
const offlineTestEnv = "GPTADMIN_TEST_OFFLINE_IP_OBSERVER"

func TestOfflineStandaloneExecutorChild(t *testing.T) {
	value := os.Getenv(offlineProcessEnv)
	if value == "" {
		t.Skip("subprocess only")
	}
	var cfg Config
	if err := json.Unmarshal([]byte(value), &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := New(cfg)
	defer s.Close()
	if err := s.ListenAndServeContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func vacantOfflineAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func waitOfflineListener(t *testing.T, addr string) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		c, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("isolated ShellMCP listener did not start")
}

func startOfflineShellProcess(t *testing.T, cfg Config, trace string) func() {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestOfflineStandaloneExecutorChild$", "-test.count=1"}
	cmd := exec.Command(binary, args...)
	if trace != "" {
		// No command bytes, response bytes, credential payloads or buffer
		// contents: strace truncates strings to zero and traces only attempts.
		traceArgs := []string{"-f", "-qq", "-s", "0", "-e", "trace=connect,sendto,sendmsg,sendmmsg", "-o", trace, binary}
		cmd = exec.Command("strace", append(traceArgs, args...)...)
	}
	cmd.Env = append(os.Environ(), offlineProcessEnv+"="+string(raw), "GOMAXPROCS=2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Avoid printing any process configuration or trace into CI.
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			t.Error("isolated ShellMCP did not stop in time")
		}
	}
	t.Cleanup(stop)
	waitOfflineListener(t, cfg.Addr)
	return stop
}

var outboundIP = regexp.MustCompile("(?:connect|sendto|sendmsg|sendmmsg)\\(.*sa_family=AF_INET6?[,}]")

func countIPAttempts(trace []byte) int {
	return len(outboundIP.FindAll(trace, -1))
}

func TestOfflineStandaloneExecutorMakesNoOutgoingIPAttempts(t *testing.T) {
	if os.Getenv(offlineTestEnv) != "1" {
		t.Skip("native Linux process tracing is explicitly opted in")
	}
	if _, err := exec.LookPath("strace"); err != nil {
		t.Fatal("strace is required for witnessed offline acceptance")
	}
	cfg, coordKey := prepareOfflineSignedAuthorityFixture(t)
	dir := cfg.IdentityDir
	startOfflineShellProcess(t, cfg, "")()
	durablePath := filepath.Join(dir, "owner-policy-fence", "state.json")
	installed, err := os.ReadFile(durablePath)
	if err != nil || len(installed) == 0 {
		t.Fatal("addressed policy and fence were not persisted before restart")
	}
	// No writer or coordinator process, listener, or published endpoint is
	// started. The previous coordinator key only signs the prebuilt input.
	requestStamp := strconv.FormatInt(time.Now().Unix(), 10)
	effect := filepath.Join(dir, "effect")
	command := fmt.Sprintf("printf effect >> %q; printf offline-receipt", effect)
	if os.Getenv("GPTADMIN_TEST_OFFLINE_FORCE_CONNECT") == "1" {
		_, port, err := net.SplitHostPort(vacantOfflineAddress(t))
		if err != nil {
			t.Fatal(err)
		}
		command = fmt.Sprintf("bash -c 'exec 3<>/dev/tcp/127.0.0.1/%s' 2>/dev/null || :; %s", port, command)
	}
	raw, err := json.Marshal(map[string]any{"cmd": command, "authority_epoch": 1,
		"authority_request_id": "t1_" + requestStamp + "_00000000000000000000000000000001"})
	if err != nil {
		t.Fatal(err)
	}
	nonce := "offline-standalone-fixture-once"
	signature := security.B64(ed25519.Sign(coordKey, security.Canonical(http.MethodPost, "/exec", requestStamp, nonce, raw)))
	trace := filepath.Join(dir, "syscalls")
	cfg.Addr = vacantOfflineAddress(t)
	stop := startOfflineShellProcess(t, cfg, trace)
	req, err := http.NewRequest(http.MethodPost, "http://"+cfg.Addr+"/exec", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-GPTAdmin-Timestamp", requestStamp)
	req.Header.Set("X-GPTAdmin-Nonce", nonce)
	req.Header.Set("X-GPTAdmin-Signature", signature)
	// Never use a host-configured HTTP proxy for this isolated request.
	client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	reply, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Stdout     string
		ReturnCode int
	}
	err = json.NewDecoder(reply.Body).Decode(&result)
	reply.Body.Close()
	stop()
	if reply.StatusCode != http.StatusOK || err != nil || !strings.Contains(result.Stdout, "offline-receipt") {
		t.Fatalf("authorized offline request had no receipt: HTTP %d (%v)", reply.StatusCode, err)
	}
	if raw, err := os.ReadFile(effect); err != nil || string(raw) != "effect" {
		t.Fatal("expected exactly one local effect")
	}
	if raw, err := os.ReadFile(durablePath); err != nil || !bytes.Equal(installed, raw) {
		t.Fatal("offline restart replaced the installed validated authority state")
	}
	records, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal("missing external network syscall evidence")
	}
	if n := countIPAttempts(records); n != 0 {
		t.Fatalf("offline executor made %d outgoing IP syscall attempt(s)", n)
	}
}

func prepareOfflineSignedAuthorityFixture(t *testing.T) (Config, ed25519.PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	identity, err := security.LoadIdentity(dir, "offline-fixture-executor")
	if err != nil {
		t.Fatal(err)
	}
	// In this standalone path the executor already has an installed public
	// identity and does not need its private key or an enrollment service.
	if err := os.Remove(filepath.Join(dir, "shellmcp_ed25519")); err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	coordPub, coordKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	configPath, signedPath := filepath.Join(dir, "authority.json"), filepath.Join(dir, "signed.json")
	write(configPath, map[string]any{"owner": "owner", "executor": identity.ServerID, "subject": "client",
		"owner_public_key": security.B64(ownerPub), "coordinators": []string{"coordinator"},
		"legacy_coordinator": "coordinator", "signed_state_file": signedPath})
	policy := authority.Policy{Owner: "owner", Executor: identity.ServerID, Subject: "client", Version: 1, Rights: []string{"shell.exec"}}
	fence := authority.Fence{Owner: "owner", Executor: identity.ServerID, Coordinator: "coordinator", Epoch: 1}
	p, err := authority.PolicySigningBytes(policy)
	if err != nil {
		t.Fatal(err)
	}
	f, err := authority.FenceSigningBytes(fence)
	if err != nil {
		t.Fatal(err)
	}
	write(signedPath, map[string]any{"policy": authority.SignedPolicy{Record: policy, Signature: ed25519.Sign(ownerKey, p)},
		"fence": authority.SignedFence{Record: fence, Signature: ed25519.Sign(ownerKey, f)}})
	cfg := Config{Addr: vacantOfflineAddress(t), IdentityDir: dir, SpillDir: dir, LogLimit: 8192, ExecTimeout: 4, NonceTTL: time.Minute,
		HubPublicKey: security.B64(coordPub), LocalAuthorityConfig: configPath, DisableSelfUpdate: true}
	return cfg, coordKey
}
