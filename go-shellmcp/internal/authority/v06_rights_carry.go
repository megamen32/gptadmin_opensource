package authority

import "github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"

// v06RightsCarry models an optional Rights snapshot already extracted from a
// message. It does not choose a wire encoding, create a mesh endpoint or trust
// the message's target, version or digest as authorization.
type v06RightsCarry struct {
	Version uint64
	Digest  [32]byte
	Rights  originalenvelope.SignedRights
}

// mergeV06RightsCarry is the local merge decision; a future receiver must
// persist it with the existing Rights store lock, and must independently
// identify the exact installed anchor and subject slot. The digest function
// belongs to that receiver's existing codec, not to the sender or payload.
func mergeV06RightsCarry(anchor originalenvelope.Anchor, subject originalenvelope.PublicKey,
	prior originalenvelope.InstalledRights, target string, carry *v06RightsCarry, digest func([]byte) [32]byte,
) (originalenvelope.InstalledRights, bool, error) {
	if carry == nil || target != anchor.Executor {
		return prior, false, nil
	}
	record := cloneV06Rights(carry.Rights)
	if anchor.Executor == "" || subject == (originalenvelope.PublicKey{}) || record.Record.Subject != subject ||
		prior.CurrentVersion != 0 && prior.Record.Subject != subject || carry.Version == 0 ||
		carry.Version != record.Record.Version || digest == nil || carry.Digest == ([32]byte{}) {
		return prior, false, ErrDenied
	}
	canonical, err := originalenvelope.AuthenticateRights(anchor, record)
	if err != nil || digest(canonical) != carry.Digest {
		return prior, false, ErrDenied
	}
	return decideV06Rights(prior, record, canonical)
}

// applyLocalCarry is an internal adapter for an explicitly pre-opened,
// owner-anchored local store. subject is supplied by its trusted local caller,
// never inferred from delivery metadata. No runtime receiver is registered.
func (s *V06RightsStore) applyLocalCarry(subject originalenvelope.PublicKey, target string, carry *v06RightsCarry, digest func([]byte) [32]byte) error {
	if s == nil || s.anchor.Executor == "" || subject == (originalenvelope.PublicKey{}) {
		return ErrDenied
	}
	if carry == nil || target != s.anchor.Executor {
		return nil
	}
	return s.updateV06Rights(subject, func(prior originalenvelope.InstalledRights) (originalenvelope.InstalledRights, bool, error) {
		return mergeV06RightsCarry(s.anchor, subject, prior, target, carry, digest)
	})
}
