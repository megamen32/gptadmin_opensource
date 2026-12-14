package hub

// executorAuthority is what a hub knows about its own part in the mesh.
type executorAuthority struct {
	Raft             bool // this process holds the Raft handle
	Ordered          bool // this process runs an ordered control store
	Coordinator      bool // the mesh view names this node coordinator
	StandaloneWriter bool // legacy writer without a mesh control store
}

// servesExecutorQueues decides whether this hub owns the durable executor
// queues that members poll. Each mesh mode has exactly one such hub: the Raft
// leader and the ordered coordinator. A reader never answers for them, and an
// ordered node without a view that names it stays silent even when its write
// gate happens to be open.
func servesExecutorQueues(a executorAuthority) bool {
	return a.Raft || (a.Ordered && a.Coordinator) || (!a.Ordered && a.StandaloneWriter)
}

// The caller reads the two role sources and applies the decision.
func (s *Server) executorAuthorityNow() executorAuthority {
	a := executorAuthority{Raft: s.quorumNode != nil}
	if s.ordered != nil {
		a.Ordered = true
		a.Coordinator = s.ordered.coordinator()
	}
	if s.quorumNode == nil && s.ordered == nil {
		a.StandaloneWriter = s.cfg.AuthMode != "reader"
	}
	return a
}

func (s *Server) servesExecutorQueues() bool {
	return servesExecutorQueues(s.executorAuthorityNow())
}

// localExecutorSharesQueue says whether a locally registered executor may keep
// its queue name while a member row owns the same name: only when this hub is
// that member, or when the row is the one a nonvoter auto-created for the
// executor's own UUID.
func localExecutorSharesQueue(localID, ownerNodeID, executorID string, voter bool) bool {
	return ownerNodeID == localID || (!voter && ownerNodeID == executorID)
}

// localExecutorAuthorityID is the mesh identity under which this hub's own
// executor is enrolled. It is empty for a hub in neither mesh mode.
func (s *Server) localExecutorAuthorityID() string {
	if s.quorumNode != nil {
		return s.quorumNode.Status().NodeID
	}
	if s.ordered != nil {
		return s.ordered.id
	}
	return ""
}
