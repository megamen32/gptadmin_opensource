package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

func (r verifiedRoster) renewalDue(self string, now int64) bool {
	if r.state(self, now).Limited {
		return false
	}
	window := min(uint64(r.Expires-r.Issued), r.MaxStaleness)
	return uint64(now-r.Issued) >= max(1, window/2)
}

// Use the verified payload, not MeshD's runtime projection or the bootstrap
// members file. The CLI's publish command rebuilds roles and priorities.
func nextRosterPayload(r verifiedRoster, now int64, nodeID, name string) ([]byte, error) {
	ttl := r.Expires - r.Issued
	if r.Serial == 0 || r.Serial == math.MaxUint64 || now < r.Issued || now > math.MaxInt64-ttl {
		return nil, errors.New("cannot advance roster serial or validity")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(r.payload, &fields); err != nil {
		return nil, err
	}
	fields["serial"] = orderedJSON(r.Serial + 1)
	fields["issued_at"] = orderedJSON(now)
	fields["expires_at"] = orderedJSON(now + ttl)
	if nodeID != "" {
		if name == "" || r.members[nodeID] || slices.Contains(r.Revoked, nodeID) {
			return nil, errors.New("invalid, existing or revoked ordered node")
		}
		var priority uint64
		for _, raw := range r.Nodes {
			var row struct {
				Priority uint32 `json:"priority"`
			}
			if err := json.Unmarshal(raw, &row); err != nil {
				return nil, err
			}
			priority = max(priority, uint64(row.Priority)+1)
		}
		node := orderedJSON(map[string]any{"name": name, "node_id": nodeID, "priority": priority, "roles": []string{"candidate"}})
		fields["nodes"] = orderedJSON(append(slices.Clone(r.Nodes), node))
	}
	return json.Marshal(fields)
}

func (f rosterFiles) signingKey(r verifiedRoster) string {
	name := "domain.key"
	if r.Successor != "" {
		name = "successor.key"
	}
	return filepath.Join(filepath.Dir(f.Path), name)
}

func (o *orderedControl) publishRoster(ctx context.Context, base verifiedRoster, nodeID, name string) (verifiedRoster, error) {
	now := time.Now().Unix()
	if base.state(o.id, now).Limited || (nodeID == "" && !base.renewalDue(o.id, now)) {
		return verifiedRoster{}, quorum.ErrRosterLimited
	}
	if o.sequencePromotion != nil {
		if err := o.sequencePromotion(); err != nil {
			return verifiedRoster{}, err
		}
	}
	payload, err := nextRosterPayload(base, now, nodeID, name)
	if err != nil {
		return verifiedRoster{}, err
	}
	// Never hold the file or snapshot locks while confirming: witnesses and
	// liveElection both read the current roster. Fence that vote below.
	if nodeID != "" {
		err = o.confirmImage(rosterPullKey, json.RawMessage(payload))
	} else if len(base.members) >= 3 {
		if o.mesh == nil {
			return verifiedRoster{}, errors.New("roster renewal needs majority transport")
		}
		err = o.confirmRenewal(ctx, base, now, payload)
	}
	if err != nil {
		return verifiedRoster{}, err
	}
	f := o.rosterFiles
	orderedRosterMu.Lock()
	defer orderedRosterMu.Unlock()
	var next verifiedRoster
	err = withStateFileLock(f.Path, func() error {
		data, err := os.ReadFile(f.Path)
		if err != nil {
			return err
		}
		current, err := f.acceptLocked(ctx, data, false, "")
		if err != nil {
			return err
		}
		if !bytes.Equal(current.payload, base.payload) || current.state(o.id, time.Now().Unix()).Limited {
			return errors.New("roster changed or expired before signing")
		}
		signed, err := f.run(ctx, payload, "sign", "--key", f.signingKey(current))
		if err != nil {
			return err
		}
		if ctx.Err() != nil || current.state(o.id, time.Now().Unix()).Limited {
			return quorum.ErrRosterLimited
		}
		next, err = f.acceptLocked(ctx, signed, true, o.id)
		return err
	})
	return next, err
}

// Election can move without moving the domain key. Only ask the elected
// writer to witness a deterministic timestamp advance, never to sign or
// accept an arbitrary roster. Admission changes stay on the writer path.
type renewalProposal struct {
	Serial uint64            `json:"serial"`
	Issued int64             `json:"issued_at"`
	Digest [sha256.Size]byte `json:"digest"`
}

func (o *orderedControl) confirmRenewal(ctx context.Context, base verifiedRoster, now int64, payload []byte) error {
	group, writer, reason := o.liveElection(ctx)
	if reason != "" || group.serial != base.Serial {
		return errors.New("roster renewal needs a current coordinator")
	}
	if writer == o.id {
		return o.confirmImage(rosterPullKey, json.RawMessage(payload))
	}
	proposal := renewalProposal{base.Serial, now, sha256.Sum256(payload)}
	reply, err := o.mesh.Send(ctx, meshcore.SendRequest{Peer: writer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: map[string]renewalProposal{"ordered-renew-v2": proposal}})
	var ack renewalProposal
	if err != nil || json.Unmarshal(reply, &ack) != nil || ack != proposal {
		return errors.New("roster renewal not confirmed by coordinator")
	}
	current, owner, reason := o.liveElection(ctx)
	if reason != "" || owner != writer || current.fingerprint != group.fingerprint {
		return errors.New("coordinator changed during roster renewal")
	}
	return nil
}

func (o *orderedControl) witnessRenewal(peer string, proposal renewalProposal) bool {
	if o.signedRoster == nil || peer == o.id || !o.currentPeer(context.Background(), peer) {
		return false
	}
	r, err := o.signedRoster()
	now := time.Now().Unix()
	if err != nil || len(r.members) < 3 || r.Serial != proposal.Serial || proposal.Issued > now || !r.renewalDue(o.id, proposal.Issued) {
		return false
	}
	payload, err := nextRosterPayload(r, proposal.Issued, "", "")
	return err == nil && sha256.Sum256(payload) == proposal.Digest && o.confirmImage(rosterPullKey, json.RawMessage(payload)) == nil
}

func (s *Server) maintainOrderedRoster(ctx context.Context) {
	o := s.ordered
	if o.mesh != nil {
		go s.followRosterMesh(ctx)
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var lastError string
	for {
		r, err := o.signedRoster()
		if err == nil && r.renewalDue(o.id, time.Now().Unix()) {
			if _, err = os.Stat(o.rosterFiles.signingKey(r)); err == nil {
				attempt, cancel := context.WithTimeout(ctx, 2*orderedIngressBudget)
				_, err = o.publishRoster(attempt, r, "", "")
				cancel()
			} else if errors.Is(err, os.ErrNotExist) {
				err = nil // A reader never generates a new key.
			}
		}
		if err == nil {
			lastError = ""
		} else if lastError != err.Error() {
			lastError = err.Error()
			log.Printf("ordered roster renewal: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case <-ticker.C:
		}
	}
}
