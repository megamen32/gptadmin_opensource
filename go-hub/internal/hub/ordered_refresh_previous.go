package hub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
)

// A refresh token used to be agreed between the Hubs in several rounds. It is
// an ordinary control record now. A coordinator of the previous version still
// asks its neighbours for those rounds, and without an answer nobody could
// refresh a sign-in while the Hubs are updated one by one. So a neighbour
// agrees to everything: the coordinator keeps its own record, and the write
// itself still needs the majority of witnessOrderedWrite.
// Remove in 1279 with the oauth-rotation folder of the older versions: every
// coordinator a Hub can meet is 1278 by then.
const refreshDomain = "oauth-rotation-v1"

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

type refreshState struct {
	Promise  string
	Accepted *refreshProposal
	Commit   *refreshCertificate
}

// The field order is part of the signed answer.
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

func (s *Server) answerPreviousRefresh(peer string, q refreshRequest) any {
	ctx, cancel := context.WithTimeout(context.Background(), orderedWitnessTimeout)
	defer cancel()
	group, writer, reason := s.ordered.liveElection(ctx)
	if reason != "" || peer == "" || peer != writer || q.Proposal.Writer != peer || group.fingerprint != q.Proposal.Roster ||
		s.cfg.OAuthClientSecret == "" || s.requireSequencePromotion() != nil {
		return false
	}
	var reply refreshReply
	switch q.Phase {
	case "read":
		reply.State.Commit = s.previousCertificate(q.Proposal)
	case "prepare":
	case "accept":
		reply.Vote = s.refreshMAC("accepted", s.ordered.id, q.Proposal)
	case "commit":
		s.importPreviousRefreshes([]refreshStep{q.Proposal.Step})
		return true
	default:
		return false
	}
	reply.Proof = s.refreshMAC("reply", s.ordered.id, q, reply.State, reply.Vote)
	return reply
}

// previousCertificate tells a returning coordinator of the previous version
// about a refresh it missed, in the only form it reads. Its votes prove nothing
// more than the shared secret does: every Hub of the mesh holds that secret.
func (s *Server) previousCertificate(p refreshProposal) *refreshCertificate {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range s.managedMCP {
		if record.TokenKind != "oauth_refresh" || record.TokenDigest != p.Step.Previous {
			continue
		}
		last, ok := s.sharedRefresh(stableManagedConnectionID(record))
		if !ok || last.Issued <= record.IssuedAt {
			return nil
		}
		p.Ballot, p.Step = "1", refreshStep{record.TokenDigest, last.ID, last.Digest, last.Issued, last.Expires}
		votes := make(map[string][]byte, len(p.Members))
		for _, id := range p.Members {
			votes[id] = s.refreshMAC("accepted", id, p)
		}
		return &refreshCertificate{p, votes}
	}
	return nil
}

// importPreviousRefreshes turns agreed steps into shared records, so that a
// sign-in refreshed before the update is not lost. A step names the digest it
// replaces, which is either a token known here or the end of an earlier step.
func (s *Server) importPreviousRefreshes(steps []refreshStep) {
	byPrevious := make(map[string]refreshStep, len(steps))
	for _, step := range steps {
		byPrevious[step.Previous] = step
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range s.managedMCP {
		if record.TokenKind != "oauth_refresh" || record.RevokedAt != 0 {
			continue
		}
		last := refreshRecord{Digest: record.TokenDigest, Issued: record.IssuedAt}
		if shared, ok := s.sharedRefresh(stableManagedConnectionID(record)); ok && shared.Issued > last.Issued {
			last = shared
		}
		moved := false
		for range steps {
			step, ok := byPrevious[last.Digest]
			if !ok {
				break
			}
			// The previous version could refresh twice within a second.
			last, moved = refreshRecord{step.ID, step.Digest, max(step.Issued, last.Issued+1), step.Expires}, true
		}
		if moved {
			record.ConnectionID = stableManagedConnectionID(record)
			record.ID, record.TokenDigest, record.IssuedAt, record.ExpiresAt = last.ID, last.Digest, last.Issued, last.Expires
			s.shareRefresh(record)
		}
	}
}

// importPreviousRefreshFolder reads what the previous version agreed on.
func (s *Server) importPreviousRefreshFolder() {
	paths, _ := filepath.Glob(filepath.Join(s.cfg.ConfigDir, "oauth-rotation", "*.json"))
	var steps []refreshStep
	for _, path := range paths {
		var state refreshState
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &state) == nil && state.Commit != nil {
			steps = append(steps, state.Commit.Proposal.Step)
		}
	}
	if len(steps) != 0 {
		s.importPreviousRefreshes(steps)
	}
}
