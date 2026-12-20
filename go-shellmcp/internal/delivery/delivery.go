package delivery

// Operation is the authorized immutable request. Payload is the exact encoded
// application envelope, not transport metadata.
type Operation struct{ Target, OperationID, Payload string }

type Route uint8

const (
	NoRoute Route = iota
	DirectMesh
	ExistingHub
)

type Outcome uint8

const (
	NotSent Outcome = iota + 1 // Only if transport proves no admission was possible.
	Unknown
	Received
)

type Receipt struct{ Target, OperationID, Encoded string }
type Decision struct {
	Route     Route
	Operation Operation
	Receipt   Receipt
}
type SharingProof struct {
	Direct, Hub        Operation
	SameDurableJournal bool
}

// Begin deliberately remains opt-in; callers that do not enable MeshD use the
// existing Hub route unchanged.
func Begin(op Operation, enabled bool) Decision {
	if !valid(op) {
		return Decision{}
	}
	route := ExistingHub
	if enabled {
		route = DirectMesh
	}
	return Decision{Route: route, Operation: op}
}

func valid(op Operation) bool { return op.Target != "" && op.OperationID != "" && op.Payload != "" }

// AfterDirect returns only an explicit next action; it sends nothing. A zero
// route means stop, not "try a default." A verified original receipt is terminal.
func AfterDirect(d Decision, outcome Outcome, receipt Receipt, proof SharingProof) Decision {
	if d.Route != DirectMesh || !valid(d.Operation) {
		return Decision{}
	}
	op := d.Operation
	switch outcome {
	case Received:
		if receipt.Target == op.Target && receipt.OperationID == op.OperationID && receipt.Encoded != "" {
			return Decision{Receipt: receipt}
		}
	case NotSent:
		return Decision{Route: ExistingHub, Operation: op}
	case Unknown:
		if proof.SameDurableJournal && proof.Direct == op && proof.Hub == op {
			return Decision{Route: ExistingHub, Operation: op}
		}
	}
	return Decision{}
}
