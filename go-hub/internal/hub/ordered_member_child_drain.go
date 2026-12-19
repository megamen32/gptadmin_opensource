package hub

// lockOrderedMemberAdmissionLocked serializes queue publication with the
// authoritative member record when it describes an exact enrolled remote
// executor. s.mu is held by the caller. A local executor always keeps its
// local admission rules; a sibling is not fenced by another member's drain.
func (s *Server) lockOrderedMemberAdmissionLocked(target string) (bool, func()) {
	noop := func() {}
	if s.ordered == nil || s.quorumNode != nil || s.localExecutors[target] != nil {
		return false, noop
	}
	s.membershipMu.Lock()
	if s.membership == nil {
		s.membershipMu.Unlock()
		return false, noop
	}
	return s.orderedMemberAdmissionFencedBothLocked(target), s.membershipMu.Unlock
}

// orderedMemberAdmissionFencedBothLocked reuses the same gate when the caller
// already holds both s.mu and membershipMu for sequence admission.
func (s *Server) orderedMemberAdmissionFencedBothLocked(target string) bool {
	if s.ordered == nil || s.quorumNode != nil || s.localExecutors[target] != nil || s.membership == nil {
		return false
	}
	var member *nodeMember
	for id, candidate := range s.membership.Nodes {
		if candidate == nil || candidate.Name != target || id == s.membership.WriterID {
			continue
		}
		if id != candidate.NodeID || member != nil {
			// Ambiguous exact ownership cannot authorize a durable remote write.
			return true
		}
		member = candidate
	}
	if member == nil || member.KeyHash == "" || member.LocalID == "" || member.LocalFingerprint == "" ||
		!containsString(member.Capabilities, "executor") || !member.LeaseExpires.After(s.now()) {
		return false
	}
	return member.State == nodeStateDraining
}

func (s *Server) orderedChildWriteFenced(agent Agent) bool {
	if !isChildMCPAgent(agent) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fenced, unlock := s.lockOrderedMemberAdmissionLocked(firstString(agent.Meta, "parent_server_id"))
	unlock()
	return fenced
}
