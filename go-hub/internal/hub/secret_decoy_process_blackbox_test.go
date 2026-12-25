package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A real executor process takes the command from the Hub over HTTP. The
// command proves what it received by printing a digest, and the alarm is read
// the way an administrator reads it.
func TestDecoyReachesARealExecutorAndTheAdministratorSeesTheAlarm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture command needs a POSIX shell")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "shellmcp-go")
	if out, err := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-buildvcs=false", "-o", bin, "github.com/megamen32/gptadmin/go-shellmcp/cmd/shellmcp-go").CombinedOutput(); err != nil {
		t.Fatalf("build executor: %v %s", err, out)
	}
	s := decoyTestServer(t)
	addVaultSecret(t, s, "shared", "real-key", "real-value-1")
	addVaultSecret(t, s, "decoy", "old-root-key", "worthless-value-1")
	token, connection := vaultClient(t, s, "synthetic")
	web := httptest.NewServer(s.Handler())
	defer web.Close()

	log, err := os.Create(filepath.Join(dir, "executor.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	executor := exec.Command(bin)
	executor.Dir = dir
	executor.Stdout, executor.Stderr = log, log
	executor.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "HUB_URL=" + web.URL, "SHELL_TOKEN=shell",
		"SHELL_NAME=test", "SHELL_QUEUE=1", "SHELL_MODE=long_poll", "POLL_INTERVAL_S=1", "QUEUE_LONG_POLL_TIMEOUT_S=1", "HB_INTERVAL_S=1",
		"SHELL_DEFAULT_CWD=" + dir, "SHELL_IDENTITY_DIR=" + filepath.Join(dir, "identity"), "SHELL_SPILL_DIR=" + filepath.Join(dir, "spill"),
		"SHELL_SPOOL_DIR=" + filepath.Join(dir, "spool"), "SHELL_OUTBOX_DIR=" + filepath.Join(dir, "outbox"), "SHELLMCP_AUDIT_LOG=" + filepath.Join(dir, "audit.jsonl")}
	if err := executor.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = executor.Process.Kill(); _ = executor.Wait() }()

	request := func(method, path, bearer string, body any) string {
		t.Helper()
		raw, _ := json.Marshal(body)
		r, err := http.NewRequest(method, web.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 10 * time.Second}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, _ := io.ReadAll(response.Body)
		return string(answer)
	}
	alarms := func() string { return request("GET", "/admin/api/audit?name=decoy_secret_used", "ctl", nil) }
	receives := func(name, value string) {
		t.Helper()
		sum := sha256.Sum256([]byte(value))
		want, answer := hex.EncodeToString(sum[:]), ""
		call := map[string]any{"target": "shell:test", "timeout": 5, "secret_env": map[string]any{"KEY": name},
			"cmd": `python3 -c 'import hashlib,os;print(hashlib.sha256(os.environ["KEY"].encode()).hexdigest())'`}
		if os.Geteuid() == 0 {
			call["run_as_user"] = "root" // a root executor wants the user named
		}
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			answer = request("POST", "/mcp-relay/shell_exec", token, call)
			if strings.Contains(answer, value) {
				t.Fatalf("the answer shows the value of %s", name)
			}
			if strings.Contains(answer, want) {
				return
			}
		}
		executorLog, _ := os.ReadFile(log.Name())
		t.Fatalf("the executor never received %s: %s\n%s", name, answer, executorLog)
	}

	receives("real-key", "real-value-1")
	if seen := alarms(); strings.Contains(seen, connection) {
		t.Fatalf("a real secret raised an alarm: %s", seen)
	}
	receives("old-root-key", "worthless-value-1")
	if seen := alarms(); !strings.Contains(seen, "decoy_secret_used") || !strings.Contains(seen, connection) || strings.Contains(seen, "worthless-value-1") {
		t.Fatalf("the administrator must see who used the decoy, not its value: %s", seen)
	}
	receives("real-key", "real-value-1")
}
