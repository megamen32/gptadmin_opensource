package server

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

func TestDetachedWorkerBodyRunsOneProtectedEffect(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("same-user worker explicitly excludes root")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "identity")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Name: "detached-fixture", IdentityDir: state, OutboxDir: filepath.Join(dir, "out"), LogLimit: 1024})
	defer s.Close()
	outputKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := workerRunIdentity{Operation: strings.Repeat("a", 64), Job: "job", Unit: "test.service", Boot: "boot", Invocation: "inv"}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	req := shell.Request{Cmd: "printf 'x\\n' >> effect; printf '%s\\n' \"$WORKER_PROTECTED_VALUE\"; exit 7", Cwd: dir, SpillDir: filepath.Join(dir, "spill"), Timeout: 5,
		Env: map[string]string{"WORKER_PROTECTED_VALUE": "must-not-persist"}, ReceiptRedaction: &receiptredaction.Policy{Version: receiptredaction.Version, EnvNames: []string{"WORKER_PROTECTED_VALUE"}}, OutputKey: outputKey.PublicKey().Bytes()}
	if err := s.executeDetachedWorker(t.Context(), root, id, req, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.executeDetachedWorker(t.Context(), root, id, req, nil); !os.IsExist(err) {
		t.Fatalf("expected second claim refusal, got %v", err)
	}
	effect, err := os.ReadFile(filepath.Join(dir, "effect"))
	if err != nil || string(effect) != "x\n" {
		t.Fatalf("effect %q: %v", effect, err)
	}
	if files, err := os.ReadDir(req.SpillDir); err != nil || len(files) != 0 {
		t.Fatalf("unsealed spill found, or unusable spill directory: %v", err)
	}
	terminal, err := s.readDetachedWorkerTerminal(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Receipt.Result != nil || len(terminal.Receipt.SealedOutput) == 0 {
		t.Fatal("unsealed result or missing result")
	}
	a, err := s.handoffCipher()
	if err != nil {
		t.Fatal(err)
	}
	portable, err := openPortableReceipt(a, terminal.Portable)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := portable.Result.(map[string]any)
	if !ok || m["returncode"] != float64(7) || m["stdout"] != "***\n" {
		t.Fatalf("unexpected protected terminal result: %v", portable.Result)
	}
	data, err := readWorkerFrame(root, "result.sealed")
	if err != nil || bytes.Contains(data, []byte("must-not-persist")) {
		t.Fatal("plaintext worker output persisted", err)
	}
}

func TestDetachedWorkerCancellationIsDurable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("same-user worker explicitly excludes root")
	}
	for _, before := range []bool{true, false} {
		name := "while_running"
		if before {
			name = "before_start"
		}
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			state := filepath.Join(d, "identity")
			if err := os.MkdirAll(state, 0700); err != nil {
				t.Fatal(err)
			}
			cfg := Config{Name: "cancel-fixture", IdentityDir: state, OutboxDir: filepath.Join(d, "out"), LogLimit: 1024}
			worker, controller := New(cfg), New(cfg)
			defer worker.Close()
			defer controller.Close()
			dir, err := os.OpenRoot(d)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			pub, err := ecdh.X25519().GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			planned := workerRunIdentity{Operation: strings.Repeat("a", 64), Job: "job", Unit: "test.service", Boot: "boot"}
			req := shell.Request{Cmd: "touch ready; while [ ! -e release ]; do sleep 0.05; done; printf x >> effect", Cwd: d, SpillDir: filepath.Join(d, "spill"), Timeout: 5, OutputKey: pub.PublicKey().Bytes()}
			if err := worker.stageDetachedWorkerIntent(dir, planned, req, nil); err != nil {
				t.Fatal(err)
			}
			actual := planned
			actual.Invocation = "real"
			if before {
				if err := controller.stageDetachedWorkerCancel(dir, planned); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- worker.executeStagedDetachedWorker(t.Context(), dir, actual) }()
			if !before {
				deadline := time.Now().Add(2 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(d, "ready")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("command did not start")
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := controller.stageDetachedWorkerCancel(dir, planned); err != nil {
					t.Fatal(err)
				}
				if err := controller.stageDetachedWorkerCancel(dir, planned); err != nil {
					t.Fatal("cancel retry did not read immutable proof", err)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not honour cancellation")
			}
			result, err := controller.readDetachedWorkerTerminal(dir, actual)
			if err != nil {
				t.Fatal(err)
			}
			if before {
				m, ok := result.Receipt.Error.(map[string]any)
				if !ok || m["code"] != "cancelled" {
					t.Fatalf("missing pre-start cancellation: %v", result.Receipt.Error)
				}
				if _, err := os.Stat(filepath.Join(d, "ready")); !os.IsNotExist(err) {
					t.Fatal("pre-cancelled worker began the command")
				}
			} else {
				a, err := controller.handoffCipher()
				if err != nil {
					t.Fatal(err)
				}
				portable, err := openPortableReceipt(a, result.Portable)
				if err != nil {
					t.Fatal(err)
				}
				m, ok := portable.Result.(map[string]any)
				if !ok || m["error"] != "cancelled" {
					t.Fatalf("missing cancellation receipt: %v", portable.Result)
				}
			}
			if _, err := os.Stat(filepath.Join(d, "effect")); !os.IsNotExist(err) {
				t.Fatal("cancelled worker performed the effect")
			}
		})
	}
}

func TestDetachedLaunchFenceRejectsLateWorker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("same-user worker explicitly excludes root")
	}
	d := t.TempDir()
	state := filepath.Join(d, "identity")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Name: "fenced-fixture", IdentityDir: state, OutboxDir: filepath.Join(d, "out"), LogLimit: 1024})
	defer s.Close()
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	planned := workerRunIdentity{Operation: strings.Repeat("a", 64), Job: "job", Unit: "test.service", Boot: "boot"}
	req := shell.Request{Cmd: "touch effect", Cwd: d, SpillDir: filepath.Join(d, "spill"), Timeout: 5, OutputKey: key.PublicKey().Bytes()}
	if err := s.stageDetachedWorkerIntent(root, planned, req, nil); err != nil {
		t.Fatal(err)
	}
	a, err := s.handoffCipher()
	if err != nil {
		t.Fatal(err)
	}
	if err := fenceDetachedWorkerLaunch(root, a, planned); err != nil {
		t.Fatal(err)
	}
	actual := planned
	actual.Invocation = "late"
	if err := s.executeStagedDetachedWorker(t.Context(), root, actual); !os.IsExist(err) {
		t.Fatalf("fenced worker did not refuse: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d, "effect")); !os.IsNotExist(err) {
		t.Fatal("fenced worker executed")
	}
	observed, err := readDetachedLaunchClaim(root, a, planned)
	if err != nil || !observed.Abandoned || observed.Invocation != "" {
		t.Fatal("durable launch fence missing", err)
	}
}
