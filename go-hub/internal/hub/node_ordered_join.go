package hub

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
)

func orderedJoinKey(key string) bool {
	return len(key) == 64 && strings.TrimLeft(key, "0123456789abcdef") == ""
}

// Read the writer's configured trust anchor, independently of publish output.
func (s *Server) orderedJoinRoot() (string, error) {
	raw, err := os.ReadFile(s.cfg.OrderedConfigFile)
	if err != nil {
		return "", err
	}
	var cfg orderedConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", err
	}
	if cfg.ObserverConfig == "" {
		return "", errors.New("ordered observer unavailable")
	}
	files, err := orderedRosterFiles(cfg)
	if err != nil {
		return "", err
	}
	pin := strings.TrimSpace(files.Pin)
	if !orderedJoinKey(pin) {
		return "", errors.New("invalid ordered domain key")
	}
	return pin, nil
}

// A distinct route keeps old writers from interpreting a probe as enrollment.
func (s *Server) orderedJoinPreflight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "POST required"})
		return
	}
	if s.writerRedirect(w, r) {
		return
	}
	secret, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var req nodeJoinRequest
	if !bearer || secret == "" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "join grant and node identity required"})
		return
	}
	s.membershipMu.Lock()
	g := s.membership.Grants[nodeGrantIndex(secret, false)]
	member := s.membership.Nodes[req.NodeID]
	valid := s.membershipLoadErr == nil && g != nil && g.Name == req.Name && s.now().Before(g.ExpiresAt) &&
		(member == nil || member.KeyHash == hashNodeSecret(req.NodeKey)) &&
		(!g.Used || pendingOrderedJoin(g, member, req) || (g.FRPRelayIPv4 != "" && g.UsedBy == req.NodeID && member != nil))
	relay := valid && g.FRPRelayIPv4 != ""
	s.membershipMu.Unlock()
	if !valid {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "invalid or consumed grant"})
		return
	}
	if relay || s.cfg.MeshMode != "ordered" {
		writeJSON(w, http.StatusOK, map[string]any{"ordered": false})
		return
	}
	pin, err := s.orderedJoinRoot()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "ordered domain pin unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ordered": true, "ordered_domain_pubkey": pin})
}

func orderedJoinBinding(member *nodeMember, req nodeJoinRequest) string {
	return hashNodeSecret(string(orderedJSON([]any{member.Generation, req.NodeID, req.Name,
		hashNodeSecret(req.NodeKey), req.OrderedNodeID, req.OrderedRoot})))
}

func pendingOrderedJoin(g *nodeJoinGrant, member *nodeMember, req nodeJoinRequest) bool {
	return member != nil && g.Used && g.UsedBy == req.NodeID && member.State != nodeStateDisabled &&
		member.Name == req.Name && member.KeyHash == hashNodeSecret(req.NodeKey) &&
		g.PendingInvitation != "" && g.PendingInvitation == orderedJoinBinding(member, req)
}

// Commit the one-use reservation before publishing. Once publication succeeds,
// a new roster may already be required to confirm subsequent writes.
func (s *Server) setInvitationRetryLocked(grant *nodeJoinGrant, binding string) error {
	next, updated := *s.membership, *grant
	updated.PendingInvitation = binding
	next.Grants = maps.Clone(next.Grants)
	next.Grants[grant.SecretHash] = &updated
	if err := s.persistMembershipStateLocked(&next); err != nil {
		return err
	}
	s.membership = &next
	return nil
}

// A retry can only finish the saved enrollment. It never rewrites member fields.
func (s *Server) finishOrderedJoin(w http.ResponseWriter, r *http.Request, req nodeJoinRequest, member *nodeMember, writerID, writerURL string, revision uint64, bearer string) {
	if req.OrderedNodeID == "" {
		s.writeNodeJoinResponse(w, member, writerID, writerURL, revision, "")
		return
	}
	invitation, err := s.orderedInvitation(r.Context(), req.OrderedNodeID, member.Name)
	if err != nil || invitation == "" {
		s.membershipMu.Lock()
		g := s.membership.Grants[nodeGrantIndex(bearer, false)]
		current := s.membership.Nodes[req.NodeID]
		retryable := false
		if g != nil && g.Used && g.UsedBy == member.NodeID && current != nil &&
			current.Generation == member.Generation && current.State != nodeStateDisabled && s.now().Before(g.ExpiresAt) {
			retryable = s.setInvitationRetryLocked(g, orderedJoinBinding(member, req)) == nil
		}
		s.membershipMu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "membership saved but ordered invitation unavailable", "membership_revision": revision, "retryable": retryable})
		return
	}
	s.writeNodeJoinResponse(w, member, writerID, writerURL, revision, invitation)
}
