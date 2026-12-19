package server

import (
	"crypto/sha256"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

const maxRetiredOperationStreams = 32
const maxOperationRetirementRanges = 64

type operationLocation struct {
	index     byte
	sequenced bool
}

func operationAddress(id string) (operationLocation, operationwire.Envelope, bool) {
	if e, ok := operationwire.Parse(id); ok {
		return operationLocation{index: e.Shard(), sequenced: true}, e, true
	}
	return operationLocation{index: sha256.Sum256([]byte(id))[0]}, operationwire.Envelope{}, operationwire.Digest(id)
}

func (s *Server) pruneSequencedOperations(index byte, now time.Time) error {
	return s.pruneOperationLocation(operationLocation{index: index, sequenced: true}, now)
}

// The caller commits both changes under the operation shard lock, or neither.
func retireSequencedReceipt(b *operationShard, r operationRecord) bool {
	e, ok := operationwire.Parse(r.Key)
	if !ok {
		return false
	}
	current, exists := b.Retired[e.Stream]
	if !exists && len(b.Retired) >= maxRetiredOperationStreams {
		return false
	}
	next, ok := current.retire(e.Sequence, maxOperationRetirementRanges)
	if !ok {
		return false
	}
	if b.Retired == nil {
		b.Retired = make(map[string]operationRetirement)
	}
	b.Retired[e.Stream] = next
	return true
}
