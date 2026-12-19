package hub

// nativeOriginalLocalBinding is the comparable tuple for one exact
// owner-provisioned standalone route. A nil binding keeps the route off.
// It is not a request schema, a provisioning source, or a permission grant.
type nativeOriginalLocalBinding struct {
	Subject, Client, Connection, Profile  string
	ProfileRevision                       int64
	Domain, Executor, ExecutorFingerprint string
	Tool, Action                          string
	Signer, Owner                         [32]byte
	RightsRevision                        uint64
}

// nativeOriginalLocalProof describes observations from independent existing
// authority boundaries. Never populate it from caller claims or wire fields
// that have not been independently checked against the local pin.
type nativeOriginalLocalProof struct {
	Binding                                                    nativeOriginalLocalBinding
	Standalone, AuthenticatedCaller, PinnedLocalExecutor       bool
	ExactEnvelopeVerified, ArgsAuthorized, LocalRightsVerified bool
	OperationID                                                [16]byte
	ClientSequence                                             uint64
}

// nativeOriginalLocalPermitted is only a deny-by-default conjunction. It
// does not verify signatures, read state, install trust, or enable transport.
// The caller still owns lifetime checks and the atomic local Rights claim.
func nativeOriginalLocalPermitted(pin *nativeOriginalLocalBinding, proof nativeOriginalLocalProof) bool {
	if pin == nil || pin.Subject == "" || pin.Client == "" || pin.Connection == "" ||
		pin.Profile == "" || pin.ProfileRevision <= 0 || pin.Domain == "" ||
		pin.Executor == "" || pin.ExecutorFingerprint == "" || pin.Signer == ([32]byte{}) ||
		pin.Owner == ([32]byte{}) || pin.RightsRevision == 0 ||
		pin.Tool != "shell_exec" || pin.Action != "literal_argv" {
		return false
	}
	return proof.Binding == *pin && proof.Standalone && proof.AuthenticatedCaller &&
		proof.PinnedLocalExecutor && proof.ExactEnvelopeVerified && proof.ArgsAuthorized &&
		proof.LocalRightsVerified && proof.OperationID != ([16]byte{}) && proof.ClientSequence != 0
}
