package server

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// The native transport proof exercises the actual audited body and receipt
// store, but an explicit test harness (not the product) places it in a unit.
func TestNativeDetachedAuditedWorkerPersistsReceipt(t *testing.T) {
	const helper = "GPTADMIN_NATIVE_AUDITED_WORKER_FIXTURE"
	const daemonHelper = "GPTADMIN_NATIVE_AUDITED_WORKER_DAEMON_FIXTURE"
	const job = "native-job"
	op := strings.Repeat("e", 64)
	sequenced := os.Getenv("GPTADMIN_NATIVE_WORKER_SEQUENCE_FIXTURE") == "1"
	storage := "shellmcp-workers"
	if sequenced {
		op = "seq1." + strings.Repeat("a", 64) + ".9007199254740993." + strings.Repeat("b", 64)
		storage = "shellmcp-sequence-workers"
	}
	cfg := func(d string) Config {
		return Config{OperationSequenceV1: sequenced, Name: "fixture", IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out"), LogLimit: 1024}
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	base := func(d string) string {
		sum := sha256.Sum256([]byte(d))
		return fmt.Sprintf("gptadmin-audit-fixture-%x", sum[:12])
	}
	if d := os.Getenv(daemonHelper); d != "" {
		s := New(cfg(d))
		defer s.Close()
		s.performOperation(op, hub.TaskResult{ID: job}, "native fixture", func() hub.TaskResult {
			plan := workerRunIdentity{Operation: op, Job: job, Unit: base(d) + "-worker.service", Boot: strings.TrimSpace(string(boot))}
			if err := s.bindDetachedOperation(plan, time.Now().Add(5*time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "journal-bound"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(22 * time.Second)
			return operationFailure(hub.TaskResult{ID: job}, "fixture must be stopped before completion")
		})
		return
	}

	if d := os.Getenv(helper); d != "" {
		if err := os.MkdirAll(cfg(d).IdentityDir, 0700); err != nil {
			t.Fatal(err)
		}
		s := New(cfg(d))
		defer s.Close()
		dir, err := s.openWorkerOperationStorage(op, false)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		inv := os.Getenv("INVOCATION_ID")
		id := workerRunIdentity{Operation: op, Job: job, Unit: base(d) + "-worker.service", Boot: strings.TrimSpace(string(boot)), Invocation: inv}

		if err := s.executeStagedDetachedWorker(t.Context(), dir, id); err != nil {
			t.Fatal(err)
		}
		return
	}
	if os.Getenv("GPTADMIN_TEST_NATIVE_EXECUTOR_RESTART") != "1" || os.Geteuid() == 0 {
		t.Skip("requires explicit systemd user fixture on an unprivileged Linux host")
	}
	d := t.TempDir()
	daemon, worker := base(d)+"-daemon.service", base(d)+"-worker.service"
	ctl := func(args ...string) ([]byte, error) {
		return exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	}
	start := func(unit string, args ...string) {
		t.Helper()
		envName := helper
		if unit == daemon {
			envName = daemonHelper
		}
		a := []string{"--user", "--collect", "--unit=" + unit, "--property=KillMode=control-group", "--property=RuntimeMaxSec=25s", "--setenv=" + envName + "=" + d}
		if sequenced {
			a = append(a, "--setenv=GPTADMIN_NATIVE_WORKER_SEQUENCE_FIXTURE=1")
		}
		a = append(a, args...)
		if out, err := exec.Command("systemd-run", a...).CombinedOutput(); err != nil {
			t.Fatalf("fixture start: %v: %s", err, out)
		}
	}
	t.Cleanup(func() { _, _ = ctl("stop", worker, daemon) })
	await := func(name string) []byte {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for {
			data, err := os.ReadFile(filepath.Join(d, name))
			if err == nil {
				return data
			}
			if time.Now().After(until) {
				t.Fatalf("missing %s: %v", name, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg(d).IdentityDir, 0700); err != nil {
		t.Fatal(err)
	}
	planner := New(cfg(d))
	defer planner.Close()
	root, err := planner.openWorkerOperationStorage(op, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	public, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	req := shell.Request{Cmd: "touch ready; while [ ! -e release ]; do sleep 0.05; done; printf 'x\\n' >> effect; printf 'completed\\n'; exit 7",
		Cwd: d, SpillDir: filepath.Join(d, "spill"), Timeout: 15, OutputKey: public.PublicKey().Bytes()}
	planned := workerRunIdentity{Operation: op, Job: job, Unit: worker, Boot: strings.TrimSpace(string(boot))}
	if err := planner.stageDetachedWorkerIntent(root, planned, req, nil); err != nil {
		t.Fatal(err)
	}
	if err := planner.stageDetachedWorkerIntent(root, planned, req, nil); !os.IsExist(err) {
		t.Fatalf("duplicate intent not refused: %v", err)
	}

	start(daemon, exe, "-test.run=^TestNativeDetachedAuditedWorkerPersistsReceipt$")
	await("journal-bound")
	start(worker, exe, "-test.run=^TestNativeDetachedAuditedWorkerPersistsReceipt$")
	await("ready")
	if out, err := ctl("stop", daemon); err != nil {
		t.Fatalf("stop daemon: %v: %s", err, out)
	}
	if out, err := ctl("is-active", "--quiet", worker); err != nil {
		t.Fatalf("worker stopped: %v: %s", err, out)
	}
	s := New(cfg(d))
	defer s.Close()
	location, _, valid := operationAddress(op)
	if !valid {
		t.Fatal("invalid fixture operation ID")
	}
	if err := s.pruneOperationLocation(location, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg(d).OutboxDir, job+".json")); !os.IsNotExist(err) {
		t.Fatal("restart finalized a provably running operation")
	}

	inv, err := ctl("show", "-p", "InvocationID", "--value", worker)
	if err != nil || len(strings.TrimSpace(string(inv))) != 32 {
		t.Fatal("worker invocation unavailable", err)
	}
	if err := os.WriteFile(filepath.Join(d, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	await(filepath.Join("identity", storage, op, "result.sealed"))
	if err := s.pruneOperationLocation(location, time.Now()); err != nil {
		t.Fatal(err)
	}
	var recovered outboxReceipt
	if err := readOperationJSON(filepath.Join(cfg(d).OutboxDir, job+".json"), maxWorkerFrame, &recovered); err != nil {
		t.Fatal("original outbox was not restored", err)
	}
	var original hub.TaskResult
	if err := json.Unmarshal(recovered.Payload, &original); err != nil || original.ID != job || original.OperationID != op || len(original.SealedOutput) == 0 {
		t.Fatal("original outbox has wrong receipt or ID", err)
	}
	dir, err := s.openWorkerOperationStorage(op, false)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	id := workerRunIdentity{Operation: op, Job: job, Unit: worker, Boot: strings.TrimSpace(string(boot)), Invocation: strings.TrimSpace(string(inv))}
	receipt, err := s.readDetachedWorkerTerminal(dir, id)
	if err != nil || receipt.Receipt.ID != job || len(receipt.Receipt.SealedOutput) == 0 {
		t.Fatal("original terminal unavailable", err)
	}
	a, err := s.handoffCipher()
	if err != nil {
		t.Fatal(err)
	}
	claim, err := readDetachedLaunchClaim(dir, a, planned)
	if err != nil || claim.Abandoned || claim.Invocation != id.Invocation {
		t.Fatal("terminal receipt did not have the original supervisor-verified claim", err)
	}

	plain, err := openPortableReceipt(a, receipt.Portable)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := plain.Result.(map[string]any)
	if !ok || m["stdout"] != "completed\n" || m["returncode"] != float64(7) || string(await("effect")) != "x\n" {
		t.Fatal("terminal receipt did not match the one execution")
	}
	id.Invocation = strings.Repeat("0", 32)
	if _, err := s.readDetachedWorkerTerminal(dir, id); err == nil {
		t.Fatal("receipt accepted for reused unit")
	}
	if sequenced {
		if err := s.ackOperation(original); err != nil {
			t.Fatal(err)
		}
		if err := s.pruneOperationLocation(location, time.Now().Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		reopened := New(cfg(d))
		defer reopened.Close()
		reopened.performOperation(op, hub.TaskResult{ID: "worker-repeat"}, "native fixture", func() hub.TaskResult {
			t.Fatal("retired detached worker would run again")
			return hub.TaskResult{}
		})
		if err := reopened.operationLocationShard(location, false, func(_ string, b *operationShard) (bool, error) {
			_, e, _ := operationAddress(op)
			if !b.Retired[e.Stream].tooOld(e.Sequence) {
				t.Fatal("recovered detached receipt did not retire atomically")
			}
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
