package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/fatedier/frp/pkg/util/xlog"
)

func TestReaderRejectsNonLoopbackWithoutPublishing(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestReaderCLIHelper", "--", "3000", "--host", "0.0.0.0", "--ttl", "100ms")
	cmd.Env = []string{"BEZHOOK_TEST_HELPER=1", "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(out), "https://") || !strings.Contains(string(out), "loopback") {
		t.Fatalf("expected loopback rejection without public URL, exit=%v output=%q", err, out)
	}
}
func TestNamedReaderRejectsInvalidInput(t *testing.T) {
	for _, args := range [][]string{{"--sub", ""}, {"--sub", "bad.name"}, {"--sub", "valid", "--ttl", "0"}, {"--sub", "valid", "--ttl", "73h"}, {"--sub", "valid", "--host", "0.0.0.0"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=TestReaderCLIHelper", "--", "3000"}, args...)...)
			cmd.Env = []string{"BEZHOOK_TEST_HELPER=1", "HOME=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			if err == nil || strings.Contains(string(out), "https://") {
				t.Fatalf("expected rejection before publishing, exit=%v output=%q", err, out)
			}
		})
	}
}

func TestReaderDoesNotLogCapabilities(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestReaderCLIHelper", "--", "3000", "--ttl", "1ns")
	cmd.Env = []string{"BEZHOOK_TEST_HELPER=1", "BEZHOOK_TEST_LOG=1", "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.Contains(string(out), "test-sensitive-capability") {
		t.Fatal("reader FRP logs expose a capability")
	}
}

func TestReaderCLIHelper(t *testing.T) {
	if os.Getenv("BEZHOOK_TEST_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"bezhook"}, os.Args[i+1:]...)
			main()
			if os.Getenv("BEZHOOK_TEST_LOG") == "1" {
				xlog.New().AppendPrefix("test-sensitive-capability").Warnf("warning")
			}
			return
		}
	}
}
