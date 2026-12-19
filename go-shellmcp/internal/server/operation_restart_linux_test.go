package server

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// Manual native gate: the old daemon runs in a real, disposable systemd user unit.
// A default-control-group stop followed by a fresh executor must recover the
// original result, not claim it was lost while also running the effect twice.
func TestNativeExecutorRestartReceipt(t *testing.T) {
	const helper = "GPTADMIN_TEST_EXECUTOR_RESTART_DIR"
	const gate = "GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART"
	const binaryEnv = "GPTADMIN_TEST_DETACHED_SHELLMCP_BINARY"
	const keyEnv = "GPTADMIN_TEST_DETACHED_SHELLMCP_KEY"
	const job = "original-job"
	binary := os.Getenv(binaryEnv)
	publicKey := os.Getenv(keyEnv)
	op := strings.Repeat("c", 64)
	config := func(dir string) Config {
		return Config{Name: "restart-fixture", IdentityDir: dir, OutboxDir: filepath.Join(dir, "out"), DefaultCwd: dir, ReplayWindow: time.Minute, LogLimit: 1024}
	}
	request := func(dir string) shell.Request {
		req := shell.Request{Cmd: "touch ready; while [ ! -e release ]; do sleep 0.05; done; printf 'x\\n' >> effect; printf 'completed:%s\\n' \"$GPTADMIN_NATIVE_PARENT_ONLY\"; exit 7", DefaultCwd: dir, Timeout: 20}
		if publicKey != "" {
			req.OutputKey, _ = base64.StdEncoding.DecodeString(publicKey)
			req.SpillDir = filepath.Join(dir, "spill")
		}
		return req
	}
	if dir := os.Getenv(helper); dir != "" {
		s := New(config(dir))
		defer s.Close()
		if binary != "" {
			s.SetDetachedWorkerExecutable(binary)
			if err := s.stageQueueOffer(hub.QueueJob{ID: job, OperationID: op, ToolName: "shell_exec", DurableOffer: true}); err != nil {
				t.Fatal(err)
			}
		}
		s.operationShellCallback(op, job, request(dir))(context.Background())
		return
	}
	if os.Getenv(gate) != "1" {
		t.Skip("requires an explicitly opted-in local systemd user manager")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if binary != "" {
		outKey, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		publicKey = base64.StdEncoding.EncodeToString(outKey.PublicKey().Bytes())
	}
	unit := fmt.Sprintf("gptadmin-restart-fixture-%x.service", sha256.Sum256([]byte(dir)))
	if output, err := exec.Command("systemd-run", "--user", "--collect", "--unit="+unit, "--property=KillMode=control-group", "--property=TimeoutStopSec=3s", "--setenv="+helper+"="+dir, "--setenv="+binaryEnv+"="+binary, "--setenv="+keyEnv+"="+publicKey, "--setenv=GPTADMIN_NATIVE_PARENT_ONLY=from-daemon", exe, "-test.run=^TestNativeExecutorRestartReceipt$").CombinedOutput(); err != nil {
		t.Fatalf("fixture start: %v: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon never dispatched the fixture")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopArgs := []string{"--user", "stop", unit}
	if os.Getenv("GPTADMIN_TEST_DETACHED_KILL") == "1" {
		stopArgs = []string{"--user", "kill", "--kill-who=main", "--signal=KILL", unit}
	}
	if output, err := exec.Command("systemctl", stopArgs...).CombinedOutput(); err != nil {
		t.Fatalf("fixture stop: %v: %s", err, output)
	}

	s := New(config(dir))
	defer s.Close()
	shard := sha256.Sum256([]byte(op))
	if binary != "" {
		if err := s.pruneOperations(shard[0], time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "out", job+".json")); !os.IsNotExist(err) {
			t.Fatal("worker was not still running after daemon stop", err)
		}
	}
	cancelDetached := binary != "" && os.Getenv("GPTADMIN_TEST_DETACHED_CANCEL") == "1"
	if cancelDetached {
		s.cancelCallbackJob(job)
	} else if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s.operationShellCallback(op, job, request(dir))(ctx)
	if binary != "" {
		deadline := time.Now().Add(4 * time.Second)
		for {
			if err := s.pruneOperations(shard[0], time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "out", job+".json")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("executor did not reconcile detached receipt")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "out", job+".json"))
	if err != nil {
		t.Fatalf("original receipt was not recovered: %v", err)
	}
	var receipt outboxReceipt
	var result hub.TaskResult
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(receipt.Payload, &result); err != nil {
		t.Fatal(err)
	}
	effect, _ := os.ReadFile(filepath.Join(dir, "effect"))
	if binary != "" {
		a, err := s.handoffCipher()
		if err != nil {
			t.Fatal(err)
		}
		var terminal map[string]any
		if err := s.operationShard(shard[0], false, func(_ string, b *operationShard) (bool, error) {
			for _, r := range b.Slots {
				if r.Key == op && r.Job == job {
					p, err := openPortableReceipt(a, r.Portable)
					if err != nil {
						return false, err
					}
					terminal, _ = p.Result.(map[string]any)
					break
				}
			}
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
		if cancelDetached {
			if result.ID != job || result.OperationID != op || len(result.SealedOutput) == 0 ||
				terminal["error"] != "cancelled" || len(effect) != 0 {
				t.Fatalf("cancelled detach did not retain original protected receipt: %+v %+v effect=%q", result.Error, terminal, effect)
			}
			return
		}
		if result.ID != job || result.OperationID != op || len(result.SealedOutput) == 0 || terminal["returncode"] != float64(7) || terminal["stdout"] != "completed:from-daemon\n" || terminal["cwd_effective"] != dir || string(effect) != "x\n" {
			t.Fatalf("unexpected recovered operation: %+v %+v effect=%q", result.Error, terminal, effect)
		}
		return
	}
	if result.ID != job || strings.Contains(string(receipt.Payload), "task_outcome_unknown") || !strings.Contains(string(receipt.Payload), "completed") || string(effect) != "x\n" {
		t.Fatalf("did not recover exactly one completed operation: receipt=%s effect=%q", receipt.Payload, effect)
	}
}
