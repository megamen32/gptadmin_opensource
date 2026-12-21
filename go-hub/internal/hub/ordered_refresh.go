package hub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const refreshDomain = "oauth-rotation-v1"

// Only the holder of the predecessor and a Hub together can reconstruct a
// proposed successor. No token or recoverable token secret enters the log.
type refreshStep struct {
	Previous, ID, Digest string
	Issued, Expires      int64
}

type refreshProposal struct {
	Roster, Writer, Ballot string
	Members                []string
	Step                   refreshStep
}

type refreshCertificate struct {
	Proposal refreshProposal
	Votes    map[string][]byte
}

// Per-node promises must never participate in generic LWW replication.
// An accepted proposal is not a grant. Only a majority certificate advances it.
type refreshState struct {
	Promise  string
	Accepted *refreshProposal
	Commit   *refreshCertificate
}

type refreshRequest struct {
	Phase, Challenge string
	Authority        orderedObservation
	Proposal         refreshProposal
	Votes            map[string][]byte
}

type refreshReply struct {
	State refreshState
	Vote  []byte
	Proof []byte
}

func (s *Server) refreshMAC(purpose string, data ...any) []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.OAuthClientSecret))
	mac.Write(orderedJSON([]any{refreshDomain, purpose, s.cfg.PublicOrigin, s.cfg.MCPResource, data}))
	return mac.Sum(nil)
}

func (s *Server) refreshSuccessor(token string, step refreshStep) string {
	secret := s.refreshMAC("successor", token, step.ID, step.Issued, step.Expires)
	return "gptr_" + step.ID + "_" + base64.RawURLEncoding.EncodeToString(secret)
}

func validRefreshDigest(text string) bool {
	_, err := hex.DecodeString(text)
	return len(text) == sha256.Size*2 && err == nil && strings.ToLower(text) == text
}

func validRefreshProposal(p refreshProposal, previous string) bool {
	step := p.Step
	return p.Ballot != "" && p.Roster != "" && p.Writer != "" && slices.Contains(p.Members, p.Writer) &&
		step.Previous == previous && step.ID != "" && step.Issued > 0 && step.Expires > step.Issued &&
		step.Digest != previous && validRefreshDigest(step.Digest)
}

func (s *Server) validRefreshCertificate(c refreshCertificate, previous string) bool {
	p := c.Proposal
	if !validRefreshProposal(p, previous) || len(c.Votes) <= len(p.Members)/2 || len(c.Votes[p.Writer]) == 0 {
		return false
	}
	// Historical membership is covered by every vote: a priority/serial
	// change must not invalidate a previously committed rotation.
	for id, proof := range c.Votes {
		if !slices.Contains(p.Members, id) || !hmac.Equal(proof, s.refreshMAC("accepted", id, p)) {
			return false
		}
	}
	return true
}

func refreshTransition(state refreshState, q refreshRequest) (refreshState, bool) {
	p := q.Proposal
	if q.Phase == "read" {
		return state, true
	}
	if state.Commit != nil {
		return state, q.Phase == "commit" && state.Commit.Proposal.Ballot == p.Ballot && state.Commit.Proposal.Step == p.Step
	}
	if q.Phase == "learn" {
		if state.Accepted != nil && state.Accepted.Ballot >= p.Ballot && state.Accepted.Step != p.Step {
			return state, false
		}
		return refreshState{Promise: max(state.Promise, p.Ballot), Commit: &refreshCertificate{p, q.Votes}}, true
	}
	if p.Ballot == "" || p.Ballot < state.Promise {
		return state, false
	}
	switch q.Phase {
	case "prepare":
		state.Promise = p.Ballot
	case "accept":
		if p.Ballot != state.Promise || !validRefreshProposal(p, p.Step.Previous) ||
			(state.Accepted != nil && state.Accepted.Ballot == p.Ballot && state.Accepted.Step != p.Step) {
			return state, false
		}
		state.Accepted = &p
	case "commit":
		state = refreshState{Promise: p.Ballot, Commit: &refreshCertificate{p, q.Votes}}
	default:
		return state, false
	}
	return state, true
}

func (s *Server) refreshWitnessState(ctx context.Context, q refreshRequest) (refreshState, error) {
	previous := q.Proposal.Step.Previous
	path := filepath.Join(s.cfg.ConfigDir, "oauth-rotation", previous+".json")
	var state refreshState
	err := withAccessStateLock(path, func() error {
		if err := readAccessStateJSON(path, 16<<20, &state); err != nil {
			return err
		}
		if ctx.Err() != nil || (state.Commit != nil && !s.validRefreshCertificate(*state.Commit, previous)) ||
			(state.Accepted != nil && (!validRefreshProposal(*state.Accepted, previous) || state.Accepted.Ballot > state.Promise)) {
			return errOAuthClientStateUnavailable
		}
		next, ok := refreshTransition(state, q)
		if !ok {
			return errOAuthClientStateUnavailable
		}
		state = next
		if q.Phase == "read" {
			return nil
		}
		return handoffWriteFileJSON(path, state)
	})
	return state, err
}

func (s *Server) witnessRefresh(peer string, q refreshRequest) any {
	ctx, cancel := context.WithTimeout(context.Background(), orderedWitnessTimeout)
	defer cancel()
	o, p := s.ordered, q.Proposal
	group, writer, reason := o.liveElection(ctx)
	if reason != "" || peer == "" || peer != writer || p.Writer != peer || group.fingerprint != p.Roster || !slices.Equal(group.ids, p.Members) ||
		q.Challenge == "" || s.cfg.ConfigDir == "" || s.cfg.OAuthClientSecret == "" || !validRefreshDigest(p.Step.Previous) || s.requireSequencePromotion() != nil ||
		(o.sequenceVoters != nil && (o.sequenceVoters[peer] == "" || o.sequenceVoters[o.id] == "")) {
		return false
	}
	if peer != o.id && s.authContinuityEnabled() {
		state := s.admissionState.Load()
		if state == nil || q.Authority.Node != peer || !q.Authority.Writable {
			return false
		}
		reader := *state
		reader.Node, reader.Writer, reader.Writable, reader.Roster = o.id, writer, false, group.fingerprint
		if agreementRefusal(q.Authority, reader) != "" {
			return false
		}
	}
	if q.Phase == "learn" || q.Phase == "commit" && !s.validRefreshCertificate(refreshCertificate{p, q.Votes}, p.Step.Previous) {
		return false
	}
	state, err := s.refreshWitnessState(ctx, q)
	if err != nil {
		return false
	}
	if q.Phase == "commit" {
		return true
	}
	r := refreshReply{State: state}
	if q.Phase == "accept" {
		r.Vote = s.refreshMAC("accepted", o.id, p)
	}
	r.Proof = s.refreshMAC("reply", o.id, q, state, r.Vote)
	return r
}

// Increase the durable promise even after a reboot or a clock rollback.
func nextRefreshBallot(promised string) string {
	n, _ := strconv.ParseUint(strings.SplitN(promised, ":", 2)[0], 16, 64)
	header := strconv.FormatUint(n+1, 16)
	return strings.Repeat("0", 16-len(header)) + header + ":" + newID()
}
