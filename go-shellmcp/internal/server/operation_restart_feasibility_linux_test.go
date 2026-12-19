package server

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// This establishes a host capability, not product acceptance. Independent
// systemd user services retain their own cgroups after the daemon is stopped.
func TestNativeDetachedOperationFeasibility(t *testing.T) {
	if os.Getenv("GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART") != "1" {
		t.Skip("requires an explicitly opted-in local systemd user manager")
	}
	d := t.TempDir()
	digest := sha256.Sum256([]byte(d))
	daemon := fmt.Sprintf("gptadmin-fixture-daemon-%x.service", digest[:12])
	worker := fmt.Sprintf("gptadmin-fixture-work-%x.service", digest[:12])
	ctl := func(args ...string) error {
		return exec.Command("systemctl", append([]string{"--user"}, args...)...).Run()
	}
	start := func(unit string, argv ...string) {
		t.Helper()
		args := append([]string{"--user", "--collect", "--unit=" + unit, "--property=KillMode=control-group", "--property=TimeoutStopSec=3s", "--property=RuntimeMaxSec=20s", "--working-directory=" + d}, argv...)
		if out, err := exec.Command("systemd-run", args...).CombinedOutput(); err != nil {
			t.Fatalf("start %s: %v: %s", unit, err, out)
		}
	}
	t.Cleanup(func() { _ = ctl("stop", worker); _ = ctl("stop", daemon) })
	start(daemon, "/bin/sleep", "15")
	start(worker, "/bin/sh", "-eu", "-c", "umask 077; touch ready; while [ ! -e release ]; do sleep 0.05; done; printf 'x\\n' >> effect; printf 'completed\\n' > stdout; printf '7\\n' > .exit.tmp; mv .exit.tmp exit; exit 7")
	await := func(name string) []byte {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			b, err := os.ReadFile(filepath.Join(d, name))
			if err == nil {
				return b
			}
			if time.Now().After(deadline) {
				t.Fatalf("wait for %s: %v", name, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	await("ready")
	if err := ctl("stop", daemon); err != nil {
		t.Fatal(err)
	}
	if err := ctl("is-active", "--quiet", worker); err != nil {
		t.Fatalf("worker stopped with daemon: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d, "exit")); !os.IsNotExist(err) {
		t.Fatalf("premature status: %v", err)
	}
	if err := os.WriteFile(filepath.Join(d, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if rc := string(await("exit")); rc != "7\n" {
		t.Fatalf("wrong status %q", rc)
	}
	if out := string(await("stdout")); out != "completed\n" {
		t.Fatalf("wrong stdout %q", out)
	}
	if effect := string(await("effect")); effect != "x\n" {
		t.Fatalf("effect not performed once: %q", effect)
	}
}
