//go:build linux && kernelnet

package blackbox_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestDisposableKernelNetwork(t *testing.T) {
	cmd := exec.Command("sudo", "-n", "unshare", "--mount", "--net", "--", "sh", "-c", "exec sh < testdata/kernel_namespace.sh")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated namespace proof: %v\n%s", err, out)
	}
	for _, marker := range []string{
		"HTTP before stop: PASS", "mesh stopped, CLI route preserved: PASS",
		"HTTP after heal: PASS", "overlap refused: PASS", "heal conflict refused: PASS", "namespace cleanup: PASS",
	} {
		if !strings.Contains(string(out), marker) {
			t.Fatalf("missing %q:\n%s", marker, out)
		}
	}
	t.Logf("%s", out)
}
