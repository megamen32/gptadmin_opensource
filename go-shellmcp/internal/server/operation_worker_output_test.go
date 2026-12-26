//go:build linux || darwin

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// streamMask replaces values also where one is cut between two writes, as the
// Hub's own filter does.
func streamMask(values ...string) (func(string, bool) (string, int), func(any) (any, error)) {
	replace := func(text string) string {
		for _, v := range values {
			text = strings.ReplaceAll(text, v, "<secret>")
		}
		return text
	}
	chunk := func(input string, final bool) (string, int) {
		cut := len(input)
		for i := range input {
			for _, v := range values {
				if !final && len(input)-i < len(v) && strings.HasPrefix(v, input[i:]) {
					cut = min(cut, i)
				}
			}
		}
		return replace(input[:cut]), cut
	}
	return chunk, func(v any) (any, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var out any
		return out, errors.Join(json.Unmarshal([]byte(replace(string(raw))), &out), nil)
	}
}

// A command that ran in its own process answers exactly as one inside the
// daemon: same mask, same tail, same whole spill. The daemon that reads the
// answer may be a new one that knows the attached value only from the record.
func TestDetachedOutputEqualsOrdinaryOutput(t *testing.T) {
	const vault, attached, limit = "vault-value-123", "attached-value-456", 1024
	long := "i=0; while [ $i -lt 3000 ]; do echo line $i " + vault + " " + attached + "; i=$((i+1)); done"
	for name, command := range map[string]string{
		"short":            "printf '" + vault + " " + attached + "'; echo warn >&2; exit 3",
		"empty":            "true",
		"binary":           `printf '\377\000x'`,
		"long stdout":      long,
		"long both":        long + "; echo; (" + long + ") >&2",
		"mask outgrows it": "head -c 1000 /dev/zero | tr '\\0' x; printf 'vault-value-123vault-value-123'",
		"over 8 MiB":       "yes " + vault + " | head -c 9000000",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := t.TempDir()
			known := true
			cfg := Config{Name: "fixture", IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out"), SpillDir: filepath.Join(d, "spill"), LogLimit: limit}
			node := cfg
			node.OutputSecrets = func(string) ([]byte, error) { return json.Marshal(attached) }
			node.OutputFilter = func(id string, start ...[]byte) (func(string, bool) (string, int), func(any) (any, error), error) {
				values := []string{vault}
				for _, raw := range start {
					var value string
					if err := json.Unmarshal(raw, &value); err != nil {
						return nil, nil, err
					}
					values = append(values, value)
				}
				if known {
					values = append(values, attached)
				}
				chunk, value := streamMask(values...)
				return chunk, value, nil
			}
			daemon, worker := New(node), New(cfg)
			defer daemon.Close()
			defer worker.Close()
			req := shell.Request{Cmd: command, Cwd: d, SpillDir: cfg.SpillDir, Timeout: 30}
			ordinary := daemon.protectReceipt(daemon.runCallbackJob(t.Context(), "job", req))

			dir := filepath.Join(d, "op")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			run := workerRunIdentity{Operation: strings.Repeat("a", 64), Job: "job", Unit: "test.service", Boot: "boot"}
			if err := daemon.stageDetachedWorkerIntent(root, run, req, nil); err != nil {
				t.Fatal(err)
			}
			run.Invocation = "real"
			if err := worker.executeStagedDetachedWorker(t.Context(), root, run); err != nil {
				t.Fatal(err)
			}
			records, _ := filepath.Glob(filepath.Join(dir, "*"))
			for _, path := range records {
				if raw, err := os.ReadFile(path); err != nil || bytes.Contains(raw, []byte(vault)) || bytes.Contains(raw, []byte(attached)) {
					t.Fatalf("%s holds output in the clear (%v)", path, err)
				}
			}
			known = false
			for range 2 { // An interrupted recovery reads the answer again.
				terminal, err := daemon.readDetachedWorkerTerminal(root, run)
				if err != nil {
					t.Fatal(err)
				}
				if terminal.Receipt.Error != nil {
					t.Fatalf("answer lost: %v", terminal.Receipt.Error)
				}
				want, wantSpills := comparableOutput(t, ordinary.Result)
				got, gotSpills := comparableOutput(t, terminal.Receipt.Result)
				if want != got {
					t.Fatalf("answers differ\nordinary: %.400s\nseparate: %.400s", want, got)
				}
				if !slices.EqualFunc(wantSpills, gotSpills, bytes.Equal) {
					t.Fatal("whole streams differ")
				}
				for _, spill := range append(gotSpills, []byte(got)) {
					if bytes.Contains(spill, []byte(vault)) || bytes.Contains(spill, []byte(attached)) {
						t.Fatal("secret in the answer")
					}
				}
			}
		})
	}
}

// comparableOutput drops what differs between two runs and reads the spills.
func comparableOutput(t *testing.T, result any) (string, [][]byte) {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	var spills [][]byte
	for _, key := range []string{"stdout_path", "stderr_path"} {
		if path, _ := m[key].(string); path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			spills = append(spills, data)
			m[key] = "path"
		}
	}
	delete(m, "duration_ms")
	delete(m, "files")
	raw, _ = json.Marshal(m)
	return string(raw), spills
}

// The hub's redaction policy still runs after the mask, with the original env.
func TestDetachedOutputKeepsReceiptPolicy(t *testing.T) {
	d := t.TempDir()
	cfg := Config{Name: "fixture", IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "out"), SpillDir: filepath.Join(d, "spill"), LogLimit: 1024}
	node := cfg
	node.OutputFilter = func(string, ...[]byte) (func(string, bool) (string, int), func(any) (any, error), error) {
		return nil, nil, nil
	}
	daemon, worker := New(node), New(cfg)
	defer daemon.Close()
	defer worker.Close()
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	run := workerRunIdentity{Operation: strings.Repeat("a", 64), Job: "job", Unit: "test.service", Boot: "boot"}
	req := shell.Request{Cmd: `echo "$PIN"`, Cwd: d, SpillDir: cfg.SpillDir, Timeout: 5, Env: map[string]string{"PIN": "policy-value"},
		ReceiptRedaction: &receiptredaction.Policy{Version: receiptredaction.Version, EnvNames: []string{"PIN"}}}
	if err := daemon.stageDetachedWorkerIntent(root, run, req, nil); err != nil {
		t.Fatal(err)
	}
	run.Invocation = "real"
	if err := worker.executeStagedDetachedWorker(t.Context(), root, run); err != nil {
		t.Fatal(err)
	}
	terminal, err := daemon.readDetachedWorkerTerminal(root, run)
	m, _ := terminal.Receipt.Result.(map[string]any)
	if err != nil || terminal.Receipt.RedactionVersion != receiptredaction.Version || m["stdout"] != "***\n" {
		t.Fatalf("policy not applied: %v %v", err, terminal.Receipt)
	}
}

func TestWorkerSpoolRefusesCutOrMovedPieces(t *testing.T) {
	d := t.TempDir()
	s := New(Config{IdentityDir: filepath.Join(d, "identity")})
	defer s.Close()
	a, err := s.handoffCipher()
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	run := workerRunIdentity{Operation: "op", Job: "job", Unit: "u", Boot: "b", Invocation: "i"}
	whole := bytes.Repeat([]byte("0123456789"), 100_000)
	w, err := createWorkerSpool(root, a, run, "stdout")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(whole); err != nil || w.Close() != nil {
		t.Fatal("spool not written", err)
	}
	read := func(run workerRunIdentity, stream string) ([]byte, error) {
		r, err := openWorkerSpool(root, a, run, stream)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		return io.ReadAll(r)
	}
	if got, err := read(run, "stdout"); err != nil || !bytes.Equal(got, whole) {
		t.Fatalf("read %d bytes: %v", len(got), err)
	}
	path := filepath.Join(d, "stdout.spool")
	sealed, _ := os.ReadFile(path)
	if err := os.WriteFile(filepath.Join(d, "stderr.spool"), sealed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(run, "stderr"); err == nil {
		t.Fatal("another stream accepted")
	}
	first := 5 + a.NonceSize() + workerSpoolPiece + a.Overhead()
	for name, data := range map[string][]byte{"last piece missing": sealed[:first], "cut": sealed[:first+100], "first piece missing": sealed[first:]} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := read(run, "stdout"); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// The process of one command knows neither the limit set for the daemon nor
// what it protects, so it must not count or delete the executor's files.
func TestCommandProcessLeavesStorageToTheDaemon(t *testing.T) {
	backups := t.TempDir()
	t.Setenv("SHELLMCP_FILE_BACKUP_ROOT", backups)
	backup := filepath.Join(backups, "interrupted", "artifact")
	if err := os.Mkdir(filepath.Dir(backup), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, make([]byte, 100), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(backup, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Name: "fixture", SpillDir: t.TempDir(), StorageLimitBytes: 1})
	defer s.Close()
	s.runShell(t.Context(), shell.Request{Cmd: "true", RunAsUser: "root"})
	if s.storageEffectiveLimit.Load() != 0 {
		t.Fatal("the command's process counted the files")
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.keepStorage(t.Context())) // only the daemon runs this
	s.storageUrgent()
	eventually(t, "the daemon did not enforce its limit", func() bool {
		_, err := os.Stat(backup)
		return errors.Is(err, os.ErrNotExist)
	})
}
