package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"log"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

type refreshAnswer struct {
	peer string
	refreshReply
	ok bool
}

func (s *Server) askRefresh(ctx context.Context, peer string, q refreshRequest) refreshAnswer {
	o := s.ordered
	answer := refreshAnswer{peer: peer}
	if !o.rosterPeer(peer) || o.sequenceVoters != nil && o.sequenceVoters[peer] == "" {
		return answer
	}
	request := meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: map[string]any{refreshDomain: q}}
	raw, err := o.mesh.Send(ctx, request)
	if q.Phase == "commit" {
		answer.ok = err == nil && string(bytes.TrimSpace(raw)) == "true"
		if !answer.ok && ctx.Err() == nil {
			// Never retry issuance. A lost ACK can only be replaced by proof
			// of this exact committed ballot on this same authenticated peer.
			read := q
			read.Phase, read.Challenge, read.Votes = "read", newRequestTraceID(), nil
			r := s.askRefresh(ctx, peer, read)
			c := r.State.Commit
			answer.ok = r.ok && c != nil && c.Proposal.Ballot == q.Proposal.Ballot && c.Proposal.Step == q.Proposal.Step
		}
		return answer
	}
	if err != nil || json.Unmarshal(raw, &answer.refreshReply) != nil {
		return answer
	}
	answer.ok = hmac.Equal(answer.Proof, s.refreshMAC("reply", peer, q, answer.State, answer.Vote))
	if c := answer.State.Commit; c != nil {
		answer.ok = answer.ok && s.validRefreshCertificate(*c, q.Proposal.Step.Previous)
	}
	return answer
}

func (s *Server) refreshRound(ctx context.Context, q refreshRequest) ([]refreshAnswer, error) {
	o := s.ordered
	ctx, cancel := context.WithTimeout(ctx, orderedWitnessTimeout)
	defer cancel()
	q.Challenge = newRequestTraceID()
	var state *orderedObservation
	if o.admission != nil {
		state = o.admission()
		if state == nil {
			return nil, errOAuthClientStateUnavailable
		}
		q.Authority = *state
		q.Authority.Node, q.Authority.Writer, q.Authority.Writable, q.Authority.Roster = o.id, o.id, true, q.Proposal.Roster
	}
	local := refreshAnswer{peer: o.id, ok: true}
	switch result := s.witnessRefresh(o.id, q).(type) {
	case refreshReply:
		local.refreshReply = result
	case bool:
		if !result {
			log.Printf("oauth rotation refused phase=%s reason=local_witness", q.Phase)
			return nil, errOAuthClientStateUnavailable
		}
	default:
		return nil, errOAuthClientStateUnavailable
	}
	answers := []refreshAnswer{local}
	members := q.Proposal.Members
	group, owner, reason := o.liveElection(ctx)
	if reason != "" || owner != o.id || group.fingerprint != q.Proposal.Roster {
		return nil, errOAuthClientStateUnavailable
	}
	ch := make(chan refreshAnswer, len(members))
	pending := 0
	for _, peer := range members {
		if peer != o.id && !group.dead[peer] {
			pending++
			go func() { ch <- s.askRefresh(ctx, peer, q) }()
		}
	}
	for left := pending; len(answers) <= len(members)/2 && left > 0; left-- {
		select {
		case a := <-ch:
			if a.ok {
				answers = append(answers, a)
			}
		case <-ctx.Done():
			log.Printf("oauth rotation refused phase=%s reason=witness_deadline", q.Phase)
			return nil, errOAuthClientStateUnavailable
		}
	}
	group, owner, reason = o.liveElection(ctx)
	if len(answers) <= len(members)/2 || reason != "" || owner != o.id || group.fingerprint != q.Proposal.Roster || ctx.Err() != nil ||
		(o.admission != nil && o.admission() != state) || s.requireSequencePromotion() != nil {
		log.Printf("oauth rotation refused phase=%s votes=%d members=%d election=%s writer_changed=%t roster_changed=%t admission_changed=%t", q.Phase, len(answers), len(members), reason, owner != o.id, group.fingerprint != q.Proposal.Roster, o.admission != nil && o.admission() != state)
		return nil, errOAuthClientStateUnavailable
	}
	return answers, nil
}

// A read quorum intersects every successful publication, including one made
// while this writer was offline. Never promote an isolated prepare or accept.
func (s *Server) readRefresh(ctx context.Context, previous string) (refreshProposal, *refreshStep, error) {
	o := s.ordered
	ctx, cancel := context.WithTimeout(ctx, orderedWitnessTimeout)
	defer cancel()
	group, writer, reason := o.liveElection(ctx)
	if reason != "" || writer != o.id || s.requireSequencePromotion() != nil {
		return refreshProposal{}, nil, errOAuthClientStateUnavailable
	}
	p := refreshProposal{Roster: group.fingerprint, Writer: writer, Members: group.ids, Step: refreshStep{Previous: previous}}
	answers, err := s.refreshRound(ctx, refreshRequest{Phase: "read", Proposal: p})
	if err != nil {
		return p, nil, err
	}
	var certificate *refreshCertificate
	var highest string
	for _, a := range answers {
		highest = max(highest, a.State.Promise)
		if c := a.State.Commit; c != nil {
			if certificate != nil && certificate.Proposal.Step != c.Proposal.Step {
				return p, nil, errOAuthClientStateUnavailable
			}
			certificate = c
		}
	}
	if certificate != nil {
		if answers[0].State.Commit == nil {
			learn := refreshRequest{Phase: "learn", Proposal: certificate.Proposal, Votes: certificate.Votes}
			if _, err := s.refreshWitnessState(ctx, learn); err != nil {
				return p, nil, errOAuthClientStateUnavailable
			}
		}
		return p, &certificate.Proposal.Step, nil
	}
	p.Ballot = nextRefreshBallot(highest)
	return p, nil, nil
}

// The highest accepted value must survive a writer change. An interrupted
// prepare alone imposes no choice; a published certificate forbids reissue.
func preparedRefresh(answers []refreshAnswer, candidate refreshStep) (refreshStep, error) {
	var highest string
	for _, a := range answers {
		if a.State.Commit != nil {
			return refreshStep{}, errOAuthConnectionInactive
		}
		if p := a.State.Accepted; p != nil {
			if !validRefreshProposal(*p, candidate.Previous) || p.Ballot == highest && p.Step != candidate {
				return refreshStep{}, errOAuthClientStateUnavailable
			}
			if p.Ballot > highest {
				highest, candidate = p.Ballot, p.Step
			}
		}
	}
	return candidate, nil
}

func (s *Server) confirmRefresh(ctx context.Context, token string, prior managedMCPToken, next *managedMCPToken) error {
	if s.ordered == nil || s.ordered.mesh == nil {
		return nil
	}
	p, committed, err := s.readRefresh(ctx, prior.TokenDigest)
	if err != nil {
		return err
	}
	if committed != nil {
		return errOAuthConnectionInactive
	}
	answers, err := s.refreshRound(ctx, refreshRequest{Phase: "prepare", Proposal: p})
	if err != nil {
		return err
	}
	step := refreshStep{Previous: prior.TokenDigest, ID: next.ID, Issued: next.IssuedAt, Expires: next.ExpiresAt}
	step.Digest = sha256Hex([]byte(s.refreshSuccessor(token, step)))
	p.Step, err = preparedRefresh(answers, step)
	if err != nil {
		return err
	}
	successor := s.refreshSuccessor(token, p.Step)
	if sha256Hex([]byte(successor)) != p.Step.Digest || p.Step.Issued >= prior.ExpiresAt || p.Step.Expires <= s.now().Unix() {
		return errOAuthClientStateUnavailable
	}
	accepted, err := s.refreshRound(ctx, refreshRequest{Phase: "accept", Proposal: p})
	if err != nil {
		return err
	}
	votes := make(map[string][]byte, len(accepted))
	for _, a := range accepted {
		votes[a.peer] = a.Vote
	}
	if _, err := s.refreshRound(ctx, refreshRequest{Phase: "commit", Proposal: p, Votes: votes}); err != nil {
		return err
	}
	next.ID, next.TokenDigest, next.TokenValue = p.Step.ID, p.Step.Digest, ""
	next.IssuedAt, next.ExpiresAt = p.Step.Issued, p.Step.Expires
	return nil
}

func (s *Server) advanceRefreshLocked(ctx context.Context, client string) error {
	if s.ordered == nil || s.ordered.mesh == nil {
		return nil
	}
	var updated map[string]managedMCPToken
	for _, old := range s.managedMCP {
		if old.TokenKind != "oauth_refresh" || old.ClientID != client || old.RevokedAt != 0 {
			continue
		}
		for {
			_, step, err := s.readRefresh(ctx, old.TokenDigest)
			if err != nil {
				return err
			}
			if step == nil {
				break
			}
			if updated == nil {
				updated = cloneAccessRecords(s.managedMCP)
			}
			if _, exists := updated[step.ID]; exists || step.Issued >= old.ExpiresAt {
				return errOAuthClientStateUnavailable
			}
			old.RevokedAt = step.Issued
			old.TokenValue = ""
			updated[old.ID] = old
			old = managedMCPToken{ID: step.ID, TokenDigest: step.Digest, TokenKind: "oauth_refresh", ClientID: client, Audience: old.Audience, Scope: old.Scope,
				IssuedAt: step.Issued, ExpiresAt: step.Expires, ConnectionID: stableManagedConnectionID(old), OAuthBindingID: old.OAuthBindingID, OAuthRedirectDigest: old.OAuthRedirectDigest}
			updated[old.ID] = old
		}
	}
	if updated != nil {
		s.managedMCP = updated
		return s.saveManagedMCPStateLocked()
	}
	return nil
}
