//go:build readerintegration

package bezhook

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func exercisePowerShellInstaller(t *testing.T, root, identity, ca, proxy string, relayPort int, mode string, request func() (int, bool)) {
	t.Helper()
	port := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	fixture, err := filepath.Abs("../../../tests/e2e/install/windows_reader_live_fixture.ps1")
	if err != nil {
		t.Fatal(err)
	}
	helper := os.Getenv("QA_READER_HELPER")
	if helper == "" {
		t.Fatal("QA_READER_HELPER is required")
	}
	cmd := exec.Command("pwsh", "-NoProfile", "-File", fixture, "-Root", filepath.Join(root, "powershell"), "-IdentityDir", identity, "-Node", os.Getenv("QA_NODE_BIN"), "-Helper", helper, "-HubPort", strconv.Itoa(port()), "-ShellPort", strconv.Itoa(port()), "-Mode", mode)
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+ca, "SSL_CERT_DIR=/nonexistent", "HTTPS_PROXY="+proxy, "GODEBUG=x509usefallbackroots=1", fmt.Sprintf("BEZHANDS_READER_FIXTURE_TLS_PORT=%d", relayPort))
	logFile, err := os.Create(filepath.Join(root, "powershell-installer.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	cmd.Stderr = logFile
	logs := func() string { data, _ := os.ReadFile(logFile.Name()); return string(data) }
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	lines := make(chan string, 64)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	var pid int
	deadline := time.After(30 * time.Second)
	for pid == 0 {
		select {
		case line, ok := <-lines:
			if !ok {
				err := cmd.Wait()
				t.Fatalf("installer exited before candidate: %v: %s", err, logs())
			}
			if strings.HasPrefix(line, "CANDIDATE_PID ") {
				pid, _ = strconv.Atoi(strings.TrimPrefix(line, "CANDIDATE_PID "))
			}
		case <-deadline:
			t.Fatal("installer did not start candidate")
		}
	}
	owned, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owned.Kill() })
	until := time.Now().Add(20 * time.Second)
	for {
		status, ok := request()
		if status == 200 && ok {
			break
		}
		if time.Now().After(until) {
			t.Fatal("installer candidate did not publish")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if mode == "abort" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	} else if mode == "mismatch" {
		if err := cmd.Wait(); err == nil {
			t.Fatal("mismatching issuer was accepted")
		}
	} else if err := cmd.Wait(); err != nil {
		t.Fatalf("installer failed: %v: %s", err, logs())
	}
	marker := filepath.Join(root, "powershell", "install", "config", "reader.confirmed")
	if mode == "abort" || mode == "mismatch" {
		until = time.Now().Add(8 * time.Second)
		for {
			_, ok := request()
			if !ok && owned.Signal(syscall.Signal(0)) != nil {
				break
			}
			if time.Now().After(until) {
				t.Fatal("interrupted installer did not withdraw candidate")
			}
			time.Sleep(25 * time.Millisecond)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("interrupted installer promoted candidate")
		}
		if mode == "mismatch" {
			config, err := os.ReadFile(filepath.Join(root, "powershell", "install", "node.env"))
			if err != nil || bytes.Contains(config, []byte("BEZHANDS_MANAGED_READER_IDENTITY_DIR=")) {
				t.Fatal("failed issuer did not restore configuration")
			}
		}
		if mode == "abort" {
			exercisePowerShellInstaller(t, root, identity, ca, proxy, relayPort, "retry", request)
			original, originalErr := os.ReadFile(filepath.Join(identity, "reader.key"))
			retried, retryErr := os.ReadFile(filepath.Join(root, "powershell", "install", "config", "reader", "reader.key"))
			if originalErr != nil || retryErr != nil || !bytes.Equal(original, retried) {
				t.Fatal("retry changed the Reader identity")
			}
		}
	} else {
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("installer did not commit verified Reader")
		}
		if status, ok := request(); status != 200 || !ok {
			t.Fatal("confirmed Reader did not survive installer exit")
		}
	}
}
