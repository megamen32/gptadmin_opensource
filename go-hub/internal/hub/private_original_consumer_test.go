//go:build gptadmin_v06_rehearsal

package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rt "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestPrivateOriginalConsumerReadsSignedLocalOfferAndDurableReceipt(t *testing.T) {
	checkPrivateOriginalConsumer(t, nil)
}

func checkPrivateOriginalConsumer(t *testing.T, child func(*testing.T, rt.Config, rt.V06RehearsalAnchor, privateOriginalOffer)) {
	// Only the explicitly enabled probe stops after the focused receipt result.
	focused := os.Getenv("GPTADMIN_1261_PRIVATE_BRIDGE_PROBE") == "1"
	stage := func(label string) {
		if focused {
			t.Log("1261 bridge stage:", label)
		}
	}
	probeContext := func(parent context.Context) (context.Context, context.CancelFunc) {
		if focused {
			return context.WithTimeout(parent, 10*time.Second)
		}
		return context.WithCancel(parent)
	}
	ctx := context.Background()
	hubDir := t.TempDir()
	stage("Hub constructor start")
	router := New(Config{ConfigDir: hubDir})
	stage("Hub constructor complete")
	defer func() { _ = router.Close() }()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := rt.Config{Name: "local", IdentityDir: dir, OutboxDir: filepath.Join(dir, "outbox"), OperationSequenceV1: true, DisableSelfUpdate: true}
	stage("executor constructor start")
	executor := rt.New(cfg)
	stage("executor constructor complete")
	name, id, err := executor.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("x", 32)
	if err := router.RegisterLocalExecutor(name, id, token); err != nil {
		t.Fatal(err)
	}
	owner, err := router.ensureTaskOwnerLocked()
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerSK, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorPub, authorSK, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor := rt.V06RehearsalAnchor{Domain: "local-test", Executor: id["server_id"], Owner: rt.V06RehearsalPublicKey(ownerPub)}
	rights := rt.V06RehearsalRights{Domain: anchor.Domain, Executor: anchor.Executor, Subject: rt.V06RehearsalPublicKey(authorPub), Version: 1,
		Allow: []rt.V06RehearsalPermission{{Tool: "fixture", Action: "create-once"}}, EffectClasses: []string{"idempotent"}}
	rightsBytes, err := rt.V06RehearsalRightsSigningBytes(rights)
	if err != nil {
		t.Fatal(err)
	}
	signedRights := rt.V06RehearsalSignedRights{Record: rights, Signature: ed25519.Sign(ownerSK, rightsBytes)}
	args := []byte(`{"marker":"present"}`)
	op := rt.V06RehearsalOperation{Domain: anchor.Domain, Executor: anchor.Executor, Subject: rights.Subject, ID: [16]byte{0x71}, ClientSequence: 1, Tool: "fixture", Action: "create-once", Arguments: args}
	op.CommandHash, err = rt.V06RehearsalCommandHash(op)
	if err != nil {
		t.Fatal(err)
	}
	opBytes, err := rt.V06RehearsalOperationSigningBytes(op)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(authorSK, opBytes)
	signed := rt.V06RehearsalEnvelope{Rights: signedRights, Operation: rt.V06RehearsalSignedOperation{Record: op, Signature: signature}}
	marker := filepath.Join(dir, "local-marker")
	effects := 0
	tool := rt.V06RehearsalTool{Tool: op.Tool, Action: op.Action, Arguments: args, Run: func(input []byte) (any, error) {
		effects++
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(input)
		if finish := f.Close(); err == nil {
			err = finish
		}
		return "local-effect", err
	}}
	consumer, err := executor.NewV06RehearsalConsumer(anchor, tool)
	if err != nil {
		t.Fatal(err)
	}
	if err := consumer.InstallLocalRights(signedRights); err != nil {
		t.Fatal(err)
	}
	if err := executor.Close(); err != nil {
		t.Fatal(err)
	}
	executor = rt.New(cfg)
	consumer, err = executor.NewV06RehearsalConsumer(anchor, tool)
	if err != nil {
		t.Fatal(err)
	}
	appendJob := func(id string, envelope rt.V06RehearsalEnvelope) privateOriginalOffer {
		t.Helper()
		wire, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		job := &shellJob{ID: id, OwnerID: owner, CreatedAt: nowFloat(), Server: name, ReceiptTarget: "shell:" + name, LocalExecutor: router.localShellIdentityLocked("shell:" + name), ToolName: "shell_exec", Status: "queued", RequestKey: privateOriginalCompletionKey(id, sha256.Sum256(wire)), originalCommand: wire}
		if _, err := router.reserveDurableTaskRequest(job.RequestKey, "fingerprint-"+id); err != nil {
			t.Fatal(err)
		}
		router.shellJobs[id] = job
		if err := router.saveTaskStateLocked(id); err != nil {
			t.Fatal(err)
		}
		stage("exact private offer read start")
		readCtx, cancel := probeContext(ctx)
		defer cancel()
		got, err := router.newPrivateOriginalPoll(name, token, id, sha256.Sum256(wire))(readCtx)
		stage("exact private offer read complete")
		if err != nil || got.ReceiptID != id || !bytes.Equal(got.Envelope, wire) {
			t.Fatalf("real sealed poll: %v", err)
		}
		return got
	}
	bad := signed
	bad.Operation.Signature = bytes.Clone(signature)
	bad.Operation.Signature[0] ^= 1
	denied := appendJob("local-denied", bad)
	if _, err := consumer.Consume(ctx, denied.ReceiptID, denied.Envelope); err == nil || effects != 0 {
		t.Fatal("bad signature admitted")
	}
	if _, err := os.Stat(filepath.Join(dir, "shellmcp-operations")); !os.IsNotExist(err) {
		t.Fatal("denied offer created a claim")
	}
	queued, err := router.readTaskRecords(denied.ReceiptID)
	if err != nil || queued.Shell[denied.ReceiptID].Status != "queued" || queued.Shell[denied.ReceiptID].StartedAt != 0 {
		t.Fatal("denial acknowledged original Hub Job")
	}
	stableOwner := router.localReadbackOwnerID()
	taskID, _ := router.newOwnerTaskID(stableOwner)
	valid := appendJob(taskID, signed)
	if child != nil {
		if err := executor.Close(); err != nil {
			t.Fatal(err)
		}
		child(t, cfg, anchor, valid)
		after, err := router.readTaskRecords(valid.ReceiptID)
		if err != nil || after.Shell[valid.ReceiptID].Status != "queued" ||
			after.Shell[valid.ReceiptID].StartedAt != 0 || len(after.Shell[valid.ReceiptID].SealedPending) == 0 {
			t.Fatal("executor-only rehearsal advanced the original Hub Job")
		}
		return
	}

	stage("original executor consume start")
	consumeCtx, endOriginal := probeContext(ctx)
	var result rt.V06RehearsalResult
	throughMesh := focused && os.Getenv("GPTADMIN_1261_MESH_FIXTURE") != ""
	if throughMesh {
		meshCtx, endMesh := context.WithTimeout(ctx, 32*time.Second)
		result, err = consumeThroughPrivateMeshFixture(t, meshCtx, valid, consumer.Consume)
		endMesh()
	} else {
		result, err = consumer.Consume(consumeCtx, valid.ReceiptID, valid.Envelope)
	}
	endOriginal()
	stage("original executor consume returned")
	if err != nil || result.ReceiptID != valid.ReceiptID || result.Result != "local-effect" || effects != 1 {
		t.Fatalf("valid local offer not durably consumed: %v, effects=%d", err, effects)
	}
	stage("executor restart start")
	if err := executor.Close(); err != nil {
		t.Fatal(err)
	}
	executor = rt.New(cfg)
	defer executor.Close()
	stage("executor restart complete")
	consumer, err = executor.NewV06RehearsalConsumer(anchor, tool)
	if err != nil {
		t.Fatal(err)
	}
	// Treat the direct consumer's response as lost. Re-enter through the
	// same authenticated private Hub journal, not a new job or selector.
	digestForRetry := sha256.Sum256(valid.Envelope)
	stage("foreign session read start")
	foreignCtx, endForeign := probeContext(ctx)
	_, deniedErr := router.newPrivateOriginalPoll(name, strings.Repeat("z", 32), valid.ReceiptID, digestForRetry)(foreignCtx)
	endForeign()
	stage("foreign session read returned")
	if deniedErr == nil {
		t.Fatal("foreign session could re-enter the private original poll")
	}
	stage("authorized exact re-read start")
	readCtx, endRead := probeContext(ctx)
	recovered, pollErr := router.newPrivateOriginalPoll(name, token, valid.ReceiptID, digestForRetry)(readCtx)
	endRead()
	stage("authorized exact re-read returned")
	if pollErr != nil || recovered.ReceiptID != valid.ReceiptID || !bytes.Equal(recovered.Envelope, valid.Envelope) {
		t.Fatalf("private Hub did not recover exact bound original: %v", pollErr)
	}
	stage("native original receipt recovery start")
	replayCtx, endReplay := probeContext(ctx)
	again, err := consumer.Consume(replayCtx, recovered.ReceiptID, recovered.Envelope)
	endReplay()
	stage("native original receipt recovery returned")
	markerData, markerErr := os.ReadFile(marker)
	if err != nil || (again.ReceiptID != result.ReceiptID || again.Result != result.Result) || effects != 1 || markerErr != nil || !bytes.Equal(markerData, args) {
		t.Fatalf("retry was not original durable receipt: %v", err)
	}
	if focused {
		stage("same native receipt and one effect verified")
		if throughMesh {
			stage("owner terminal publication start")
			// A new Hub lease may only publish terminal evidence, not reissue
			// the original offer or schedule another operation.
			oldOwner := owner
			if err := router.Close(); err != nil {
				t.Fatal(err)
			}
			router = New(Config{ConfigDir: hubDir})
			if err := router.RegisterLocalExecutor(name, id, token); err != nil {
				t.Fatal(err)
			}
			owner, err = router.ensureTaskOwnerLocked()
			if err != nil || owner == oldOwner || router.localReadbackOwnerID() != stableOwner {
				t.Fatal("Hub did not reopen under same stable owner and a distinct process lease")
			}
			readCtx, endPublish := probeContext(ctx)
			defer endPublish()
			if err := router.commitPrivateOriginalReceipt(readCtx, name, token, valid.ReceiptID, digestForRetry, again); err != nil {
				t.Fatalf("same owner terminal publication failed: %v", err)
			}
			readOwner := func() []byte {
				got, err := router.mcpTaskGet(valid.ReceiptID, "shell:"+name)
				if err != nil {
					t.Fatal(err)
				}
				out, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			firstRead, againRead := readOwner(), readOwner()
			if !bytes.Contains(firstRead, []byte("local-effect")) || !bytes.Equal(firstRead, againRead) || effects != 1 {
				t.Fatal("same terminal owner receipt and one effect not proven")
			}
			if _, err := router.mcpTaskGet(valid.ReceiptID, "shell:other"); err == nil {
				t.Fatal("wrong owner read the terminal receipt")
			}
			stage("same owner terminal receipt and one effect verified")
		}
		return
	}
	digest := sha256.Sum256(valid.Envelope)
	if evidence := again.BoundLocalTerminal(id["server_id"], "different-fingerprint", id["public_key"], valid.ReceiptID, digest); len(evidence) != 0 {
		t.Fatal("terminal proof matched a different key fingerprint for the same server id")
	}
	if evidence := again.BoundLocalTerminal(id["server_id"], id["fingerprint"], "different-pubkey", valid.ReceiptID, digest); len(evidence) != 0 {
		t.Fatal("terminal proof matched a different public key for the same server id")
	}

	for _, bad := range []struct {
		name, token, id string
		digest          [32]byte
		r               rt.V06RehearsalResult
	}{
		{name, token, denied.ReceiptID, digest, again},
		{name, token, valid.ReceiptID, sha256.Sum256(denied.Envelope), again},
		{name, strings.Repeat("y", 32), valid.ReceiptID, digest, again},
		{"other", token, valid.ReceiptID, digest, again},
		{name, token, valid.ReceiptID, digest, rt.V06RehearsalResult{ReceiptID: valid.ReceiptID, Result: "invented"}},
	} {
		if router.commitPrivateOriginalReceipt(ctx, bad.name, bad.token, bad.id, bad.digest, bad.r) == nil {
			t.Fatal("mismatched or unverified receipt acknowledged")
		}
	}

	// Lose delivery before the first Hub terminal commit, not merely its ACK.
	pending, err := router.readTaskRecords(valid.ReceiptID)
	if err != nil || pending.Shell[valid.ReceiptID].Status != "queued" ||
		pending.Shell[valid.ReceiptID].OwnerID != owner || len(pending.Shell[valid.ReceiptID].SealedPending) == 0 {
		t.Fatal("original pending work not durably journaled")
	}
	// Same disk and same stable identity do not trump a live old process lease.
	contender := New(Config{ConfigDir: hubDir})
	if err := contender.RegisterLocalExecutor(name, id, token); err != nil {
		t.Fatal(err)
	}
	if _, err := contender.ensureTaskOwnerLocked(); err != nil {
		t.Fatal(err)
	}
	if err := contender.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, again); err == nil {
		t.Fatal("terminal receipt replaced a Job owned by a live Hub process")
	}
	if err := contender.Close(); err != nil {
		t.Fatal(err)
	}
	foreign := New(Config{ConfigDir: t.TempDir()})
	if err := foreign.RegisterLocalExecutor(name, id, token); err != nil {
		t.Fatal(err)
	}
	if _, err := foreign.ensureTaskOwnerLocked(); err != nil {
		t.Fatal(err)
	}
	if err := foreign.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, again); err == nil {
		t.Fatal("terminal receipt crossed a different Hub journal")
	}
	if err := foreign.Close(); err != nil {
		t.Fatal(err)
	}
	if err := router.Close(); err != nil {
		t.Fatal(err)
	}
	router = New(Config{ConfigDir: hubDir})
	if err := router.RegisterLocalExecutor(name, id, token); err != nil {
		t.Fatal(err)
	}
	oldOwner := owner
	owner, err = router.ensureTaskOwnerLocked()
	if err != nil || oldOwner == owner || router.localReadbackOwnerID() != stableOwner {
		t.Fatal("Hub did not reopen under same stable owner and a distinct process lease")
	}
	// A mismatched logical Hub owner cannot settle even if the same local
	// storage is visible. No sealed offer may be reissued by the new lease.
	localID := router.authLocalID
	router.authLocalID = "different-stable-owner"
	if err := router.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, again); err == nil {
		t.Fatal("terminal receipt crossed a different stable owner")
	}
	router.authLocalID = localID
	if _, err := router.newPrivateOriginalPoll(name, token, valid.ReceiptID, digest)(ctx); err == nil {
		t.Fatal("restart reissued original pending work instead of terminal-only repair")
	}
	if err := router.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, again); err != nil {
		t.Fatalf("recovered executor receipt not committed after Hub restart before first terminal write: %v", err)
	}
	// A snapshot captured before another writer's terminal commit cannot
	// overwrite it, even with access to the old, now-unheld local lease.
	router.mu.Lock()
	staleErr := router.recoverPrivateOriginalTerminalLocked(ctx, pending.Shell[valid.ReceiptID], "stale result")
	router.mu.Unlock()
	if !errors.Is(staleErr, errTaskConflict) {
		t.Fatalf("stale revision did not fail CAS: %v", staleErr)
	}
	changed := again
	changed.Result = "different contents"
	if router.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, changed) == nil {
		t.Fatal("terminal receipt accepted altered presentation")
	}
	nextSigned := func(seq uint64) rt.V06RehearsalEnvelope {
		t.Helper()
		next := op
		next.ID = [16]byte{byte(seq + 0x71)}
		next.ClientSequence = seq
		signedBytes, err := rt.V06RehearsalOperationSigningBytes(next)
		if err != nil {
			t.Fatal(err)
		}
		return rt.V06RehearsalEnvelope{Rights: signedRights, Operation: rt.V06RehearsalSignedOperation{Record: next, Signature: ed25519.Sign(authorSK, signedBytes)}}
	}
	unknownRun := 0
	unknownTool := tool
	unknownTool.Run = func(data []byte) (any, error) {
		unknownRun++
		if err := os.WriteFile(filepath.Join(dir, "uncertain-marker"), data, 0600); err != nil {
			return nil, err
		}
		return nil, os.ErrInvalid
	}
	uncertainConsumer, err := executor.NewV06RehearsalConsumer(anchor, unknownTool)
	if err != nil {
		t.Fatal(err)
	}
	unknown := appendJob("local-unknown", nextSigned(2))
	for i := 0; i < 2; i++ {
		r, err := uncertainConsumer.Consume(ctx, unknown.ReceiptID, unknown.Envelope)
		if err == nil || router.commitPrivateOriginalReceipt(ctx, name, token, unknown.ReceiptID, sha256.Sum256(unknown.Envelope), r) == nil {
			t.Fatal("unknown executor effect became a terminal success")
		}
	}
	if unknownRun != 1 {
		t.Fatalf("unknown result replayed: %d effects", unknownRun)
	}
	revoke := rights
	revoke.Version = 2
	revoke.Allow = nil
	revokedBytes, err := rt.V06RehearsalRightsSigningBytes(revoke)
	if err != nil {
		t.Fatal(err)
	}
	if err := consumer.InstallLocalRights(rt.V06RehearsalSignedRights{Record: revoke, Signature: ed25519.Sign(ownerSK, revokedBytes)}); err != nil {
		t.Fatal(err)
	}
	revoked := appendJob("local-revoked", nextSigned(3))
	blocked, err := consumer.Consume(ctx, revoked.ReceiptID, revoked.Envelope)
	if err == nil || effects != 1 || router.commitPrivateOriginalReceipt(ctx, name, token, revoked.ReceiptID, sha256.Sum256(revoked.Envelope), blocked) == nil {
		t.Fatal("revocation before claim yielded an effect or Hub acknowledgement")
	}
	unsettled, err := router.readTaskRecords(unknown.ReceiptID, revoked.ReceiptID)
	if err != nil || unsettled.Shell[unknown.ReceiptID].Status != "queued" || unsettled.Shell[revoked.ReceiptID].Status != "queued" {
		t.Fatal("denied or uncertain Job mutated")
	}
	initial, err := router.readTaskRecords(valid.ReceiptID)
	if err != nil || initial.Shell[valid.ReceiptID].Status != "completed" || initial.Shell[valid.ReceiptID].Result != "local-effect" || initial.Shell[valid.ReceiptID].OwnerID != oldOwner {
		t.Fatal("terminal receipt missing")
	}
	if err := router.Close(); err != nil {
		t.Fatal(err)
	}
	router = New(Config{ConfigDir: hubDir})
	if err := router.RegisterLocalExecutor(name, id, token); err != nil {
		t.Fatal(err)
	}
	if _, err := router.ensureTaskOwnerLocked(); err != nil {
		t.Fatal(err)
	}
	if err := router.commitPrivateOriginalReceipt(ctx, name, token, valid.ReceiptID, digest, again); err != nil {
		t.Fatalf("lost completion reply was not idempotent after Hub restart: %v", err)
	}
	final, err := router.readTaskRecords(valid.ReceiptID)
	if err != nil || final.Shell[valid.ReceiptID].Status != "completed" || final.Shell[valid.ReceiptID].Result != "local-effect" ||
		final.Shell[valid.ReceiptID].DoneAt != initial.Shell[valid.ReceiptID].DoneAt || final.Shell[valid.ReceiptID].Revision != initial.Shell[valid.ReceiptID].Revision || effects != 1 {
		t.Fatal("terminal receipt or execution count changed after retry")
	}

	receive, readErr := router.mcpTaskGet(valid.ReceiptID, "shell:"+name)
	raw, err := json.Marshal(receive)
	if readErr != nil || err != nil || !bytes.Contains(raw, []byte("local-effect")) {
		t.Fatal("ordinary task read did not return terminal result")
	}
	if _, readErr := router.mcpTaskGet(valid.ReceiptID, "shell:other"); readErr == nil {
		t.Fatal("foreign owner could read terminal result")
	}

}
