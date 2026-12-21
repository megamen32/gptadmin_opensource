// Package ordered provides the v1 standalone ordered executor protocol.
package ordered

import (
	"bytes"
	"crypto/ed25519"
	"errors"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
)

type Coordinator = authority.Coordinator
type Roster = authority.Roster
type SignedRoster = authority.SignedRoster

func validKey(key ed25519.PrivateKey) bool {
	return len(key) == ed25519.PrivateKeySize && key.Equal(ed25519.NewKeyFromSeed(key[:ed25519.SeedSize]))
}

// SignRoster signs a full replacement for the bundle's roster field. An empty
// list revokes everyone. Keep the owner key offline, separate from both callers.
func SignRoster(record Roster, owner ed25519.PrivateKey) (SignedRoster, error) {
	if !validKey(owner) {
		return SignedRoster{}, errors.New("invalid Ed25519 owner key")
	}
	message, err := authority.RosterSigningBytes(record)
	if err != nil {
		return SignedRoster{}, err
	}
	for _, member := range record.Coordinators {
		if bytes.Equal(member.PublicKey, owner.Public().(ed25519.PublicKey)) {
			return SignedRoster{}, errors.New("owner cannot be a coordinator")
		}
	}
	return SignedRoster{Record: record, Signature: ed25519.Sign(owner, message)}, nil
}
