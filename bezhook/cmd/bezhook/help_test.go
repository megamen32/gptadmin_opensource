package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpExplainsFreshReaderDefaults(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bezhook")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	out, err := exec.Command(bin, "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("help: %v: %s", err, out)
	}
	for _, want := range []string{"t.became.bezrabotnyi.com", "assigned", "72h", "available", "named reader"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("help missing %q: %s", want, out)
		}
	}
	if strings.Contains(string(out), "default: random u-fNNNNNNN") {
		t.Error("help incorrectly describes fresh reader names")
	}
}

func TestNamedReaderStatusDoesNotPromiseUnlimitedOrRelease(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("network namespace unavailable")
	}
	args := []string{"--unshare-user", "--unshare-net", "--ro-bind", "/", "/", "--dev", "/dev"}
	if err := exec.Command("bwrap", append(append([]string{}, args...), "/bin/true")...).Run(); err != nil {
		t.Skip("network namespace unavailable")
	}
	bin := filepath.Join(t.TempDir(), "bezhook")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	cmd := exec.Command("bwrap", append(args, bin, "3000", "--sub", "MyApp", "--ttl", "1ns")...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "named reader maximum 72h") || strings.Contains(string(out), "--ttl 0") || strings.Contains(string(out), "subdomain released") {
		t.Fatalf("misleading named reader status: %s", out)
	}
}
