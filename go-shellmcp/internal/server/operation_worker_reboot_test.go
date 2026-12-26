//go:build linux || darwin

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// Worker records are not flushed. After a power cut a missing or broken one may
// not be read as proof that the command never ran.
func TestRebootTrustsOnlyReadableRecords(t *testing.T) {
	boot, err := currentWorkerBoot()
	if err != nil {
		t.Fatal(err)
	}
	lose := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	empty := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.Truncate(filepath.Join(dir, name), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		boot    string
		abandon bool
		damage  func(*testing.T, string)
		want    workerRecovery
	}{
		"same boot, nothing claimed": {boot, false, lose("launch.sealed"), workerNeverStarted},
		"answer kept":                {"before", false, nil, workerReplayTerminal},
		"never launched":             {"before", true, nil, workerNeverStarted},
		"claim lost":                 {"before", false, lose("launch.sealed"), workerOutcomeUnknown},
		"claim empty":                {"before", false, empty("launch.sealed"), workerOutcomeUnknown},
		"answer lost":                {"before", false, lose("result.sealed"), workerOutcomeUnknown},
		"answer empty":               {"before", false, empty("result.sealed"), workerOutcomeUnknown},
		"everything lost": {"before", false, func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}, workerOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			s := New(Config{IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out"), SpillDir: filepath.Join(d, "spill"), LogLimit: 1024})
			defer s.Close()
			op := strings.Repeat("a", 64)
			root, err := s.openWorkerOperationStorage(op, true)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			plan := workerRunIdentity{Operation: op, Job: "job", Unit: "test.service", Boot: c.boot}
			if err := s.stageDetachedWorkerIntent(root, plan, shell.Request{Cmd: "true", Cwd: d, Timeout: 5}, nil); err != nil {
				t.Fatal(err)
			}
			if c.abandon {
				a, err := s.handoffCipher()
				if err != nil {
					t.Fatal(err)
				}
				if err := fenceDetachedWorkerLaunch(root, a, plan); err != nil {
					t.Fatal(err)
				}
			} else {
				run := plan
				run.Invocation = "real"
				if err := s.executeStagedDetachedWorker(t.Context(), root, run); err != nil {
					t.Fatal(err)
				}
			}
			if c.damage != nil {
				c.damage(t, filepath.Join(s.cfg.IdentityDir, "shellmcp-workers", op))
			}
			_, state, err := s.reconcileDetachedOperation(operationRecord{Key: op, Job: "job", Worker: &workerReservation{PreparedUnit: plan, StartDeadline: 1}}, time.Now())
			if err != nil || state != c.want {
				t.Fatalf("state %d, want %d: %v", state, c.want, err)
			}
		})
	}
}
