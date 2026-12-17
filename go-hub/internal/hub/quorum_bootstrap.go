package hub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// quorumBootstrapLoop seeds the control state exactly once,
// before any quorum-enabled Hub route becomes ready. If another voter wins the
// initial election, it transfers leadership to the configured bootstrapper;
// public reachability alone never authorizes a baseline.
func (s *Server) quorumBootstrapLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		node := s.quorumNode
		if node == nil {
			return
		}
		status := node.Status()
		if status.Leader {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			record, found, err := node.ReadRecord(ctx, "cluster_meta", "task_baseline")
			cancel()
			if err == nil && found && !record.Deleted {
				return
			}
			if err == nil && !found && !s.quorumLegacyReopen {
				if status.NodeID != s.quorumBootstrapperID {
					if err := node.TransferLeadershipTo(s.quorumBootstrapperID); err != nil {
						log.Printf("quorum initial baseline waits for bootstrapper leadership: %v", err)
					}
				} else {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
					err := s.seedTaskQuorumBaseline(ctx)
					cancel()
					if err == nil {
						log.Printf("quorum initial task baseline committed cluster=%s", s.quorumClusterID)
						return
					}
					log.Printf("quorum initial task baseline not ready: %v", err)
				}
			}
		}
		select {
		case <-s.taskRuntimeStop:
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) seedTaskQuorumBaseline(ctx context.Context) error {
	if s.quorumNode == nil || s.quorumNode.Status().NodeID != s.quorumBootstrapperID {
		return errors.New("only the enrolled bootstrapper can seed the initial task baseline")
	}
	if err := s.quorumNode.VerifyLeader(ctx); err != nil {
		return err
	}
	if s.quorumControlOnly() {
		return s.seedControlBaseline(ctx)
	}
	if s.quorumLegacyReopen {
		return errors.New("cannot reseed unmarked legacy Raft state")
	}
	if err := s.withTaskDatabase(func(*taskTransaction) error { return nil }); err != nil {
		return err
	}
	var taskChainSequence uint64
	if err := s.withTaskReadDatabase(func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT COALESCE(sequence,0) FROM task_quorum_chain WHERE id=1`).Scan(&taskChainSequence); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	s.taskQuorumBaselineSeeding.Store(true)
	defer s.taskQuorumBaselineSeeding.Store(false)
	// An older SQLite checkpoint may predate a fresh log. Preserve its sequence
	// using control-only fences, never the old operations or their keys.
	if taskChainSequence > s.quorumNode.ExternalAppliedIndex() {
		s.taskQuorumInitialTaskReplay.Store(true)
		defer s.taskQuorumInitialTaskReplay.Store(false)
		var digest [32]byte
		for seq := uint64(1); seq <= taskChainSequence; seq++ {
			batch := []quorum.Mutation{{Namespace: "control_checkpoint", Key: s.quorumClusterID, External: true, Record: quorum.Record{Revision: seq, Deleted: true}}}
			if seq > s.quorumNode.ExternalAppliedIndex() {
				if err := s.quorumNode.ApplyBatch(ctx, batch); err != nil {
					return err
				}
			}
			d, err := quorumBatchDigest(batch)
			if err != nil {
				return err
			}
			digest = taskQuorumChainStep(digest, seq, d)
		}
		if err := s.withTaskDatabase(func(t *taskTransaction) error {
			_, err := t.tx.Exec(`UPDATE task_quorum_chain SET digest=? WHERE id=1 AND sequence=?`, digest[:], taskChainSequence)
			return err
		}); err != nil {
			return err
		}
		s.taskQuorumInitialTaskReplay.Store(false)
	}

	if err := s.seedQuorumAuthorityBaseline(ctx); err != nil {
		return fmt.Errorf("seed quorum authority state: %w", err)
	}
	// The marker covers the complete baseline including authority. Even an
	// ordinary installation with no tasks now has a real committed chain.
	var committedDigest []byte
	if err := s.withTaskReadDatabase(func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT sequence,digest FROM task_quorum_chain WHERE id=1`).Scan(&taskChainSequence, &committedDigest)
	}); err != nil {
		return err
	}
	if taskChainSequence != s.quorumNode.ExternalAppliedIndex() || len(committedDigest) != sha256.Size {
		return errors.New("initial quorum checkpoint is not at the committed sequence")
	}
	manifest, err := json.Marshal(map[string]any{
		"cluster_id":        s.quorumClusterID,
		"control_source_id": s.authLocalID,
		"records":           0,
		"controls":          0,
		"requests":          0,
		"sha256":            hex.EncodeToString(sha256.New().Sum(nil)),
		"authority_domains": quorumRequiredAuthorityDomains,
		"chain_sequence":    taskChainSequence,
		"chain_digest":      hex.EncodeToString(committedDigest),
	})
	if err != nil {
		return err
	}
	err = s.quorumNode.ApplyRecord(ctx, "cluster_meta", "task_baseline", quorum.Record{Revision: 1, Value: manifest})
	s.taskQuorumBaselineSeeding.Store(false)
	return err
}

var quorumRequiredAuthorityDomains = []string{
	"auth", "membership", "registry", "virtual_mcp", "instruction_sets_named",
	"instruction_sets_default", "secret_ingress", "webhooks", "webhook_routes", "security", "webauthn",
}

var quorumRequiredAuthorityRecords = map[string]string{
	"auth":                     "bundle",
	"membership":               "writer",
	"registry":                 "current",
	"virtual_mcp":              "current",
	"instruction_sets_named":   "current",
	"instruction_sets_default": "current",
	"secret_ingress":           "current",
	"webhooks":                 "current",
	"webhook_routes":           "current",
	"security":                 "settings",
	"webauthn":                 "credentials",
}

func (s *Server) seedQuorumAuthorityBaseline(ctx context.Context) error {
	if s.quorumNode == nil {
		return errors.New("quorum node is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.authMu.RLock()
	s.mu.Lock()
	if !s.authInitialized {
		s.mu.Unlock()
		s.authMu.RUnlock()
		return errors.New("auth continuity is not initialized")
	}
	authBundle, err := s.readAuthSlot(s.authState)
	if err == nil {
		s.excludeSnapshotControlCredentials(&authBundle)
	}
	s.mu.Unlock()
	s.authMu.RUnlock()
	if err != nil {
		return fmt.Errorf("read authoritative auth bundle: %w", err)
	}
	if err := s.commitQuorumAuthorityState("auth", "bundle", authBundle); err != nil {
		return err
	}

	s.membershipMu.Lock()
	membership := membershipQuorumAuthorityState(s.membership)
	s.membershipMu.Unlock()
	if membership == nil {
		return errors.New("authoritative node membership is not initialized")
	}
	if s.quorumControlOnly() {
		// Preserve the original authority before any promotion changes its
		// physical writer. The membership image is already sealed and replicated.
		membership.ControlSourceID = authBundle.WriterID
	}
	if err := s.commitQuorumAuthorityState("membership", "writer", membership); err != nil {
		return err
	}

	s.mu.Lock()
	if err := s.saveRegistryStateLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.saveVirtualMCPStateLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	var webhookRoutes map[string]WebhookRoute
	if !s.quorumControlOnly() {
		if err := s.saveWebhookStateLocked(); err != nil {
			s.mu.Unlock()
			return err
		}
		webhookRoutes = make(map[string]WebhookRoute, len(s.webhookRoutes))
		for id, route := range s.webhookRoutes {
			webhookRoutes[id] = route
		}
	}
	security := s.security
	webauthn := s.webauthnState
	s.mu.Unlock()
	if err := s.commitQuorumAuthorityState("webhook_routes", "current", webhookRoutes); err != nil {
		return err
	}
	if err := s.commitQuorumAuthorityState("security", "settings", security); err != nil {
		return err
	}
	if err := s.commitQuorumAuthorityState("webauthn", "credentials", webauthn); err != nil {
		return err
	}

	s.instructionSetsMu.RLock()
	namedInstructions := instructionSetsState{Sets: cloneInstructionSets(s.instructionSets)}
	s.instructionSetsMu.RUnlock()
	if err := s.commitQuorumAuthorityState("instruction_sets_named", "current", namedInstructions); err != nil {
		return err
	}
	if err := s.commitQuorumAuthorityState("instruction_sets_default", "current", s.instructionSetSnapshot()); err != nil {
		return err
	}
	if s.quorumControlOnly() {
		return nil
	}
	if s.secretStore == nil || s.secretStoreErr != nil {
		return errors.New("secret ingress authority is unavailable")
	}
	secretState, err := s.secretStore.quorumAuthorityState()
	if err != nil {
		return err
	}
	if err := s.commitQuorumAuthorityState("secret_ingress", "current", secretState); err != nil {
		return err
	}
	return nil
}
