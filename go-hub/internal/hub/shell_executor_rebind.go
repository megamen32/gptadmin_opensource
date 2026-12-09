package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

// Staging is intentionally local and temporary. Only a proven replacement is
// persisted and replicated in the existing enrollment record.
type shellExecutorRebind struct {
	previous  shellRefreshPin
	digest    string
	challenge string
	expires   time.Time
}

func (s *Server) adminShellExecutorRebind(w http.ResponseWriter, r *http.Request, action string, args map[string]any) {
	if !s.ownerMayGrantFullInspection(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required"})
		return
	}
	if cookieAdminSessionPresent(r, s) && !sameOriginAdminMutation(r, adminRequestOrigin(r)) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "same-origin admin request required"})
		return
	}
	target := firstString(args, "agent_id")
	fingerprint := firstString(args, "fingerprint")
	digest := firstString(args, "credential_sha256")
	if action == "cancel_executor_rebind" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if pending, ok := s.shellExecutorRebinds[target]; ok && pending.digest == digest && pending.previous.fingerprint == fingerprint {
			delete(s.shellExecutorRebinds, target)
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled_if_staged"})
		return
	}
	raw, err := hex.DecodeString(digest)
	if err != nil || len(raw) != 32 || digest != strings.ToLower(digest) || fingerprint == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "a fingerprint and lowercase SHA-256 of a fresh device credential are required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	agent := s.agents[target]
	pin := pendingShellPin(agent)
	if !s.standaloneExecutorRebindAllowedLocked(target, agent) || pin.fingerprint != fingerprint {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "target is not the expected approved standalone executor"})
		return
	}
	if digest == pin.credentialHash || !s.uniqueReceiptCredentialLocked(target, "", digest) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "replacement credential must be fresh and device scoped"})
		return
	}
	if pending, ok := s.shellExecutorRebinds[target]; ok && time.Now().Before(pending.expires) {
		if pending.digest != digest || pending.previous != pin {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "another replacement is staged"})
			return
		}
	} else {
		if s.shellExecutorRebinds == nil {
			s.shellExecutorRebinds = make(map[string]shellExecutorRebind)
		}
		s.shellExecutorRebinds[target] = shellExecutorRebind{pin, digest, rand.Text(), time.Now().Add(10 * time.Minute)}
		s.addAuditLocked("shell_executor_rebind_staged", map[string]any{"agent_id": target})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "awaiting_device_proof", "agent_id": target})
}

func (s *Server) standaloneExecutorRebindAllowedLocked(target string, agent *Agent) bool {
	name, ok := strings.CutPrefix(target, "shell:")
	if !ok || name == "" || name != canonicalShellQueueName(name) || strings.ContainsAny(name, "/\\") ||
		agent == nil || agent.Kind != "virtual_shell" || agent.Status == "disabled" || agent.Status == "awaiting_approval" ||
		!truthyAny(agent.Meta["approved"]) || agent.Transport != "long_poll" || s.localExecutors[target] != nil ||
		s.quorumNode != nil || (s.ordered != nil && s.ordered.writable() != nil) ||
		(s.authContinuityEnabled() && s.effectiveAuthMode() != "writer") {
		return false
	}
	pin := pendingShellPin(agent)
	if pin.id == "" || pin.key == "" || pin.fingerprint == "" {
		return false
	}
	s.membershipMu.Lock()
	defer s.membershipMu.Unlock()
	if s.membership != nil {
		for _, member := range s.membership.Nodes {
			if member != nil && member.State != nodeStateDisabled && (member.Name == target || member.LocalFingerprint == pin.fingerprint) {
				return false
			}
		}
	}
	return true
}

func (s *Server) handleShellExecutorRebindLocked(w http.ResponseWriter, r *http.Request, target string) bool {
	pending, ok := s.shellExecutorRebinds[target]
	if !ok {
		return false
	}
	if !time.Now().Before(pending.expires) {
		delete(s.shellExecutorRebinds, target)
		return false
	}
	credential := shellEnrollmentToken(r)
	if !hmac.Equal([]byte(shellTokenHash(credential)), []byte(pending.digest)) {
		return false
	}
	q := r.URL.Query()
	id, fingerprint := executorPollIdentity(r)
	agent := s.agents[target]
	if pendingShellPin(agent) != pending.previous || id != pending.previous.id || fingerprint != pending.previous.fingerprint ||
		q.Get("public_key") != pending.previous.key || !s.standaloneExecutorRebindAllowedLocked(target, agent) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "executor identity did not match the approved enrollment"})
		return true
	}
	if q.Get("identity_refresh") == "1" && !q.Has("identity_reply") {
		writeJSON(w, http.StatusOK, map[string]any{"identity_challenge": pending.challenge})
		return true
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(credential)
	if err != nil || len(key) != 32 || q.Get("identity_reply") != pending.challenge || !verifyShellIdentitySignature(r, pending.previous.key) ||
		!s.uniqueReceiptCredentialLocked(target, "", pending.digest) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "invalid executor rebind proof"})
		return true
	}
	previous := *agent
	previousToken := s.localExecutorTokens[target]
	agent.Meta = cloneMap(agent.Meta)
	agent.Meta[shellTokenHashMetaKey] = pending.digest
	agent.Meta["self_enrolled"] = true
	s.markAgentOnlineLocked(agent, nowFloat())
	delete(s.localExecutorTokens, target)
	if err := s.saveRegistryStateLocked(); err != nil {
		log.Printf("executor rebind persistence failed for %s: %v", target, err)
		// Ordered enrollment may have committed before its local projection failed.
		if !s.orderedExecutorRebindCommitted(target, pending.digest) {
			*agent = previous
			if previousToken != "" {
				s.localExecutorTokens[target] = previousToken
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "executor rebind could not be persisted"})
			return true
		}
	}
	delete(s.shellExecutorRebinds, target)
	s.cond.Broadcast()
	s.addAuditLocked("shell_executor_rebound", map[string]any{"agent_id": target})
	writeJSON(w, http.StatusOK, map[string]any{"identity_accepted": true})
	return true
}

func (s *Server) orderedExecutorRebindCommitted(target, digest string) bool {
	if s.ordered == nil {
		return false
	}
	record, ok, err := s.ordered.Get(context.Background(), "enrollment", target)
	var enrollment orderedEnrollment
	return err == nil && ok && json.Unmarshal(record.Value, &enrollment) == nil &&
		pendingShellPin(&enrollment.Agent).credentialHash == digest
}
