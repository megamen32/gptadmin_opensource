package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// MeshD verifies the signed roster. Its membership, including unreachable
// members, determines the denominator. Transport peers never do.
type orderedElectorate struct {
	domain      string
	serial      uint64
	ids         []string
	dead        map[string]bool
	fingerprint string
	limited     bool
}

func (o *orderedControl) currentPeer(ctx context.Context, peer string) bool {
	if peer == o.id || o.mesh == nil || !o.rosterPeer(peer) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, orderedWitnessTimeout)
	defer cancel()
	status, err := o.mesh.Status(ctx)
	var view meshRoleView
	if err != nil || json.Unmarshal(status["alive_table"], &view.Candidates) != nil {
		return false
	}
	group, err := electorate(status["roster"], time.Now().Unix())
	return err == nil && o.matchesRoster(group, o.RosterState()) && view.Candidates[peer] != nil && view.Candidates[o.id] != nil && slices.Contains(group.ids, peer) && slices.Contains(group.ids, o.id)
}

// A lagging daemon must not shrink the signed electorate, even temporarily.
func (o *orderedControl) matchesRoster(group orderedElectorate, r quorum.RosterState) bool {
	if r.Serial == 0 {
		return !r.Limited && !o.configured
	}
	if group.domain != o.rosterDomain || group.serial != r.Serial || len(group.ids) != len(r.Members) {
		return false
	}
	for _, id := range group.ids {
		if !r.Allows(id) {
			return false
		}
	}
	return true
}

func electorate(raw json.RawMessage, now int64) (orderedElectorate, error) {
	var roster struct {
		Domain    string   `json:"domain_id"`
		Format    string   `json:"format"`
		Serial    uint64   `json:"serial"`
		Issued    int64    `json:"issued_at"`
		Expires   int64    `json:"expires_at"`
		Staleness int64    `json:"max_staleness"`
		Revoked   []string `json:"revoked_nodes"`
		Nodes     []struct {
			ID string `json:"node_id"`
		} `json:"nodes"`
	}
	var result orderedElectorate
	if json.Unmarshal(raw, &roster) != nil || len(roster.Nodes) == 0 {
		return result, errors.New("ordered roster unavailable")
	}
	result.domain, result.serial = roster.Domain, roster.Serial
	switch roster.Format {
	case "mesh-roster/2":
		result.limited = roster.Serial == 0 || roster.Issued < 0 || now < roster.Issued || now >= roster.Expires || now-roster.Issued >= roster.Staleness
	case "", "mesh-roster/1":
		if roster.Serial != 0 {
			return result, errors.New("ordered roster format missing")
		}
	default:
		return result, errors.New("unsupported ordered roster; upgrade required")
	}
	seen := make(map[string]bool, len(roster.Nodes))
	for _, id := range roster.Revoked {
		seen[id] = true
	}
	for _, node := range roster.Nodes {
		if node.ID == "" || seen[node.ID] {
			return result, errors.New("invalid or revoked ordered member")
		}
		seen[node.ID] = true
		result.ids = append(result.ids, node.ID)
	}
	digest := sha256.Sum256(raw)
	result.fingerprint = hex.EncodeToString(digest[:])
	return result, nil
}

// A fresh, per-request challenge binds the response to this writer, roster
// revision and proposed change. No grants, credentials or records travel here.
type orderedWriteVote struct {
	Writer, Roster, Challenge, Change string
	Authority                         orderedObservation
}

const orderedVoteKey = "ordered-write-v1"

type orderedWriteAck struct {
	Node string
	Vote orderedWriteVote
}

func (o *orderedControl) confirmImage(domain string, image any) error {
	data, err := json.Marshal(image)
	if err != nil {
		return err
	}
	return o.confirmWrite(fmt.Sprintf("%s:%x", domain, sha256.Sum256(data)))
}

func (o *orderedControl) confirmWrite(change string) error {
	return o.confirmWriteContext(context.Background(), change)
}

func (o *orderedControl) confirmWriteContext(parent context.Context, change string) error {
	if err := parent.Err(); err != nil {
		return err
	}
	roster := o.RosterState()
	if roster.Limited {
		return quorum.ErrRosterLimited
	}
	if o.sequencePromotion != nil {
		if err := o.sequencePromotion(); err != nil {
			return err
		}
	}
	if o.mesh == nil {
		if !o.configured && o.statusFile == "" && o.observer == "" {
			return nil // standalone Hub
		}
		view := o.view()
		if writer := view.Roles["coordinator"].Owner; writer != "" && writer != o.id {
			return fmt.Errorf("ordered writer is %s", writer)
		}
		if view.Limited || len(roster.Members) >= 3 || len(view.Candidates) >= 3 || view.Candidates[o.id] == nil || view.Roles["coordinator"].Owner != o.id {
			return errors.New("ordered writer or majority transport unavailable")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, orderedIngressBudget)
	defer cancel()
	group, writer, reason := o.liveElection(ctx)
	if reason != "" {
		return fmt.Errorf("ordered write refused: %s", reason)
	}
	if writer != o.id {
		return fmt.Errorf("ordered writer is %s", writer)
	}
	if o.sequenceVoters != nil && o.sequenceVoters[writer] == "" {
		return errSequenceProvision
	}
	if len(group.ids) < 3 {
		return nil
	}
	vote := orderedWriteVote{Writer: writer, Roster: group.fingerprint, Challenge: rand.Text(), Change: change}
	var state *orderedObservation
	if o.admission != nil {
		state = o.admission()
		if state == nil {
			return errors.New("ordered authority is not ready")
		}
		vote.Authority = *state
		// A candidate seeking promotion must also be at least as current as its witnesses.
		vote.Authority.Node, vote.Authority.Writer, vote.Authority.Writable = writer, writer, true
	}
	probe, stop := context.WithTimeout(ctx, orderedWitnessTimeout)
	defer stop()
	answers := make(chan bool, len(group.ids))
	for _, peer := range group.ids {
		if peer == writer {
			continue
		}
		if group.dead[peer] || !o.rosterPeer(peer) || o.sequenceVoters != nil && o.sequenceVoters[peer] == "" {
			answers <- false
			continue
		}
		go func() {
			request := meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: map[string]any{orderedVoteKey: vote}}
			reply, err := o.mesh.Send(probe, request)
			var ack orderedWriteAck
			answers <- err == nil && json.Unmarshal(reply, &ack) == nil && ack.Node == peer && ack.Vote == vote
		}()
	}
	// The writer has one vote. Each other roster ID can supply at most one.
	needed := len(group.ids) / 2
	for left := len(group.ids) - 1; needed > 0 && left >= needed; left-- {
		select {
		case yes := <-answers:
			if yes {
				needed--
			}
		case <-probe.Done():
			return errors.New("ordered majority timed out")
		}
	}
	stop()
	if needed != 0 {
		return errors.New("ordered majority unavailable")
	}
	current, owner, reason := o.liveElection(ctx)
	if reason != "" || owner != writer || current.fingerprint != group.fingerprint || ctx.Err() != nil || (o.admission != nil && o.admission() != state) {
		return errors.New("ordered authority changed during majority confirmation")
	}
	if o.sequencePromotion != nil {
		return o.sequencePromotion()
	}
	return nil
}

func (s *Server) witnessOrderedWrite(peer string, vote orderedWriteVote) bool {
	if peer == "" || peer == s.ordered.id || peer != vote.Writer || vote.Challenge == "" || s.requireSequencePromotion() != nil {
		return false
	}
	if voters := s.ordered.sequenceVoters; voters != nil && (voters[peer] == "" || voters[s.ordered.id] == "") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), orderedWitnessTimeout)
	defer cancel()
	// With one member down this may be the only witness left, so a lock held for
	// an instant must not read as "no". Every look repeats the whole check.
	for {
		yes, busy := s.lookAtOrderedWrite(ctx, peer, vote)
		if !busy {
			return yes
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lookAtOrderedWrite judges a vote once. busy means that this Hub is changing
// its own state right now and has no opinion yet.
func (s *Server) lookAtOrderedWrite(ctx context.Context, peer string, vote orderedWriteVote) (yes, busy bool) {
	group, writer, reason := s.ordered.liveElection(ctx)
	if reason != "" || writer != peer || len(group.ids) < 3 || group.fingerprint != vote.Roster {
		return false, false
	}
	if !s.authContinuityEnabled() {
		return vote.Authority == (orderedObservation{}), false
	}
	state := s.admissionState.Load()
	if vote.Authority.Node != peer || !vote.Authority.Writable || vote.Authority.Generation == 0 {
		return false, false
	}
	if state == nil {
		// A newly joined reader has no generation to compare until the first
		// snapshot. Never mistake a failed apply or an in-flight commit for it.
		if !s.mu.TryLock() {
			return false, true
		}
		defer s.mu.Unlock()
		return s.authInitialized && !s.taskRuntimeClosed && !s.authState.Pending && s.authState.Generation == 0 && s.cfg.AuthMode == "reader" && vote.Authority.Writer == peer, false
	}
	reader := *state
	reader.Node, reader.Writer, reader.Writable = s.ordered.id, writer, false
	return agreementRefusal(vote.Authority, reader) == "", false
}
