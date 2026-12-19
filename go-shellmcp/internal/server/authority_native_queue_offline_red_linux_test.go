package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Deliberately red until native queue and the executor-local signed authority
// mode coexist. Passing the startup boundary would still need the queue
// receipt/effect test; a standalone positive is not native evidence.
func TestNativeQueueOfflineAuthorityAdmissionPrerequisite(t *testing.T) {
	if os.Getenv("GPTADMIN_TEST_NATIVE_QUEUE_OFFLINE_RED") != "1" {
		t.Skip("explicitly opt in to the currently red native queue gate")
	}
	if _, err := exec.LookPath("strace"); err != nil {
		t.Fatal("strace is required for witnessed native queue acceptance")
	}
	cfg, _ := prepareOfflineSignedAuthorityFixture(t)
	startOfflineShellProcess(t, cfg, "")()
	statePath := filepath.Join(cfg.IdentityDir, "owner-policy-fence", "state.json")
	installed, err := os.ReadFile(statePath)
	if err != nil || len(installed) == 0 {
		t.Fatal("executor-local signed authority was not installed before restart")
	}

	// Select the actual native executor run loop, not an HTTP /exec request.
	// No writer or coordinator listens. The local queue callback cannot help
	// until the ShellMCP process can activate queue mode with existing rights.
	cfg.QueueEnabled = true
	cfg.Mode = "long_poll"
	cfg.HubURL = "http://" + vacantOfflineAddress(t)
	cfg.QueueTimeout = 1
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	shell, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(cfg.IdentityDir, "native-syscalls")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "strace", "-f", "-qq", "-s", "0", "-e", "trace=connect,sendto,sendmsg,sendmmsg",
		"-o", trace, shell, "-test.run=^TestOfflineStandaloneExecutorChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), offlineProcessEnv+"="+string(raw), "GOMAXPROCS=2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second

	// Inspect only the fixed startup diagnostic, never print raw child output.
	out, startErr := cmd.CombinedOutput()
	if state, err := os.ReadFile(statePath); err != nil || !bytes.Equal(state, installed) {
		t.Fatal("queue startup changed the installed authority state")
	}
	syscalls, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal("external syscall observation did not start")
	}
	attempts := countIPAttempts(syscalls)
	if startErr != nil && ctx.Err() == nil && bytes.Contains(out, []byte(errStandaloneAuthority.Error())) {
		t.Fatalf("native queue and installed policy cannot coexist: restarted executor refused before original command admission (%s, outgoing IP attempts=%d)", errStandaloneAuthority, attempts)
	}
	t.Fatalf("native queue startup behavior changed; add the original authenticated queue request and no-network receipt/effect assertions before judging acceptance (outgoing IP attempts=%d)", attempts)
}
