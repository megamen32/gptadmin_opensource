package delivery

// PrivateOwnerBinding is local evidence, never MCP parameters or routing data.
// Its source must authenticate the enrolled executor and current owner lease
// and prove the same durable journal for both adapters before setting Verified.
type PrivateOwnerBinding struct {
	Operation              Operation
	ExecutorID             string
	ExecutorKeyFingerprint string
	JournalID              string
	StableOwnerID          string
	LeaseID                string
	Verified               bool
}

type ownerPin struct {
	executor, key, journal, owner, lease string
}

func (b PrivateOwnerBinding) pin() ownerPin {
	return ownerPin{b.ExecutorID, b.ExecutorKeyFingerprint, b.JournalID, b.StableOwnerID, b.LeaseID}
}
func (p ownerPin) complete() bool {
	return p.executor != "" && p.key != "" && p.journal != "" && p.owner != "" && p.lease != ""
}

// TerminalLookup is an opaque plan for a single authorized, read-only query.
// It does not expose a send path or request payload.
type TerminalLookup struct {
	original Operation
	pin      ownerPin
}

func (q TerminalLookup) Scope() (target, operationID, owner, lease string) {
	return q.original.Target, q.original.OperationID, q.pin.owner, q.pin.lease
}

// PlanPrivateTerminalLookup never authorizes submission, including after an
// unknown direct outcome. Nil means the request remains unresolved.
func PlanPrivateTerminalLookup(enabled bool, direct Decision, outcome Outcome, local, hub PrivateOwnerBinding) *TerminalLookup {
	if !enabled || direct.Route != DirectMesh || outcome != Unknown || !valid(direct.Operation) {
		return nil
	}
	p := local.pin()
	if !local.Verified || !hub.Verified || !p.complete() || hub.pin() != p ||
		local.Operation != direct.Operation || hub.Operation != direct.Operation {
		return nil
	}
	return &TerminalLookup{original: direct.Operation, pin: p}
}

// PrivateTerminalAnswer is an internal result from the existing owner read.
// The owner adapter sets Allowed only after its current ACL and lease checks.
type PrivateTerminalAnswer struct {
	Binding           PrivateOwnerBinding
	Receipt           Receipt
	Allowed, Terminal bool
}

func AcceptPrivateTerminalAnswer(q *TerminalLookup, answer PrivateTerminalAnswer) *Receipt {
	if q == nil || !q.pin.complete() || !valid(q.original) ||
		!answer.Allowed || !answer.Terminal || !answer.Binding.Verified ||
		answer.Binding.pin() != q.pin || answer.Binding.Operation != q.original ||
		answer.Receipt.Target != q.original.Target || answer.Receipt.OperationID != q.original.OperationID ||
		answer.Receipt.Encoded == "" {
		return nil
	}
	receipt := answer.Receipt
	return &receipt
}
