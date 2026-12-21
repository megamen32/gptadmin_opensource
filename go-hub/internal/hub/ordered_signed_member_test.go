package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	operation "github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/v1"
)

const orderedFixtureDomain = "ordered-member-test"

func orderedFixtureKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Use the offline operator CLI against a new identity before starting the poller.
func orderedSignedWorker(t *testing.T, dir string, cfg shell.Config, author ed25519.PublicKey) shell.Config {
	t.Helper()
	if err := os.Mkdir(cfg.IdentityDir, 0700); err != nil {
		t.Fatal(err)
	}
	bootstrap := shell.New(cfg)
	_, identity, err := bootstrap.LocalIdentity()
	bootstrap.Close()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "shellmcp-go")
	run := func(cmd *exec.Cmd) []byte {
		t.Helper()
		out, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("%s: %v: %s", cmd.Args[1], err, exit.Stderr)
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run(exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", bin, "github.com/megamen32/gptadmin/go-shellmcp/cmd/shellmcp-go"))
	owner := orderedFixtureKey(t)
	seed, rights := filepath.Join(dir, "owner-seed"), filepath.Join(dir, "rights.json")
	if err := os.WriteFile(seed, owner.Seed(), 0600); err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	raw := run(exec.Command(bin, "issue-v06-rights", "--owner-seed-file", seed, "--domain", orderedFixtureDomain,
		"--executor", identity["server_id"], "--subject", b64(author), "--version", "1",
		"--allow", "shell_exec/bza-native-v1:literal_argv", "--effect-class", "unknown"))
	if err := os.WriteFile(rights, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run(exec.Command(bin, "install-v06-rights", "--identity-dir", cfg.IdentityDir, "--domain", orderedFixtureDomain,
		"--owner-public-key", b64(owner.Public().(ed25519.PublicKey)), "--signed-rights", rights))
	cfg.V06AuthorityAnchor = filepath.Join(cfg.IdentityDir, "v06-authority-anchor.json")
	return cfg
}

func orderedSignedProof(t *testing.T, b SequenceBinding, author ed25519.PrivateKey) *sequenceAdmissionSnapshot {
	t.Helper()
	image, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := handoffFileDigest(image)
	if err != nil {
		t.Fatal(err)
	}
	path := SequenceOwnerPath{Path: image, Machine: "h" + sha256Hex([]byte(image)), ArtifactSHA256: digest}
	now := time.Now().Unix()
	m := SequenceManifest{Domain: orderedFixtureDomain, Generation: 1, RestoreEpoch: "fresh", IssuedAt: now, ExpiresAt: now + 300,
		Owners:   []SequenceOwnerEvidence{{Role: "current", SequenceOwnerPath: path, Reachable: true, OfferEnforced: true}},
		Bindings: []SequenceSignedBinding{{Binding: b, Signature: ed25519.Sign(author, []byte(b.Selector()))}}}
	verifier := orderedFixtureKey(t)
	fence := SequenceQueueFence{Domain: m.Domain, Generation: m.Generation, RestoreEpoch: m.RestoreEpoch,
		LocalRole: "current", LocalPath: image, LocalMachine: path.Machine, ManifestSHA256: m.Digest(),
		Verifier: verifier.Public().(ed25519.PublicKey), Inventory: map[string][]SequenceOwnerPath{
			"current": {path}, "promotable": {}, "recovery": {}, "rollback": {}, "offline_restore": {}},
		Current: func(domain string, generation uint64, epoch, digest string) bool {
			return domain == m.Domain && generation == m.Generation && epoch == m.RestoreEpoch && digest == m.Digest()
		}}
	signed := SignedSequenceManifest{Manifest: m, Signature: ed25519.Sign(verifier, m.SigningBytes())}
	if runtime.GOOS != "linux" {
		// Only Linux has /proc/self/exe. Verify the same signed plan against
		// the fixture executable without enabling non-Linux deployment.
		plan, err := sequencePlan(fence, signed, digest, now)
		if err != nil {
			t.Fatal(err)
		}
		plan.current = func() bool {
			at := time.Now().Unix()
			return at >= m.IssuedAt && at < m.ExpiresAt && fence.Current(m.Domain, m.Generation, m.RestoreEpoch, fence.ManifestSHA256)
		}
		return &sequenceAdmissionSnapshot{provisioned: plan}
	}
	proof, err := sequenceDeployment(signed, fence)
	if err != nil {
		t.Fatal(err)
	}
	return proof
}

func TestOrderedSignedPendingSurvivesOwnerRestart(t *testing.T) {
	dir := t.TempDir()
	key := orderedFixtureKey(t)
	b := SequenceBinding{Subject: "admin", Client: "client", Connection: "connection", Author: key.Public().(ed25519.PublicKey),
		Target: "shell:mac", Machine: "h" + sha256Hex([]byte("mac"))}
	proof := orderedSignedProof(t, b, key)
	meta, args := orderedSignedArgs(t, key, "mac", b.Selector(), "printf restart-canary")
	original, err := base64.StdEncoding.DecodeString(firstString(args, "original_b64"))
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"sub": b.Subject, "client_id": b.Client, "connection_id": b.Connection}
	binding, err := nativeOperationSequence(meta, claims, true, b.Target, b.Machine)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ConfigDir: dir, OperationSequenceV1: true, QuorumConfigFile: filepath.Join(dir, "absent.json")}
	s := New(cfg)
	defer s.Close()
	s.sequenceAdmissionBindings = proof
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := &shellJob{ID: "signed-pending", OwnerID: owner, Server: "mac", ReceiptTarget: b.Target, MachineID: b.Machine,
		Caller: &taskCaller{Subject: b.Subject, ClientID: b.Client, ConnectionID: b.Connection}, ToolName: "shell_exec",
		Status: "queued", CreatedAt: nowFloat(), RequestKey: binding.operation, sequenceAdmissionSelector: b.Selector(), originalCommand: original}
	s.shellJobs[job.ID] = job
	if err := s.saveTaskStateLocked(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := os.ReadFile(s.taskDatabasePath())
	if err != nil || bytes.Contains(db, original) || bytes.Contains(db, []byte(firstString(args, "original_b64"))) {
		t.Fatal("missing database or unsealed pending original")
	}
	next := New(cfg)
	defer next.Close()
	next.sequenceAdmissionBindings = proof
	if err := next.loadTaskState(); err != nil {
		t.Fatal(err)
	}
	if err := next.recoverQuorumPendingShellLocked(context.Background(), job.Server); err != nil {
		t.Fatal(err)
	}
	got := next.shellJobs[job.ID]
	if got == nil || len(next.shellQueues[job.Server]) != 1 || got.RequestKey != binding.operation || !bytes.Equal(got.originalCommand, original) ||
		got.sequenceAdmissionSelector != b.Selector() || !proof.matches(b.Selector(), b.Target, got.MachineID, got.Caller) || got.Cmd != "" || len(got.Arguments) != 0 {
		t.Fatal("restart lost the signed original or its admission binding")
	}
}

func orderedSignedArgs(t *testing.T, author ed25519.PrivateKey, executor, selector, command string) (map[string]any, map[string]any) {
	t.Helper()
	journal := t.TempDir()
	if err := os.Chmod(journal, 0700); err != nil {
		t.Fatal(err)
	}
	client, err := operation.Open(journal, orderedFixtureDomain, executor, author)
	if err != nil {
		t.Fatal(err)
	}
	op, err := client.Prepare([]string{"/bin/sh", "-c", command})
	if err != nil {
		t.Fatal(err)
	}
	params, err := op.Dispatch(context.Background(), selector, "", func(_ context.Context, params map[string]any) (map[string]any, error) { return params, nil })
	if err != nil {
		t.Fatal(err)
	}
	return mapValue(params["_meta"]), mapValue(mapValue(params["arguments"])[nativeBoundSequencedArgumentsField])
}

// The SDK deliberately never reuses an ID for a new operation. Re-sign the
// SDK's canonical record to simulate a conflicting delivery from the same author.
func orderedConflictArgs(t *testing.T, author ed25519.PrivateKey, args, meta map[string]any) map[string]any {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(firstString(args, "original_b64"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Record    []byte `json:"operation_b64"`
		Signature []byte `json:"signature_b64"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire.Record, &fields); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"id": firstString(meta, "com.gptadmin/operationID"), "client_seq": firstString(meta, nativeOperationSequenceField)} {
		prefix := `"` + key + `":`
		wire.Record = bytes.Replace(wire.Record, []byte(prefix+string(fields[key])), []byte(prefix+mustJSONString(value)), 1)
	}
	wire.Signature = ed25519.Sign(author, wire.Record)
	raw, err = json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shell.DecodeNativeIngress(raw); err != nil {
		t.Fatal(err)
	}
	return map[string]any{"original_b64": base64.StdEncoding.EncodeToString(raw)}
}
