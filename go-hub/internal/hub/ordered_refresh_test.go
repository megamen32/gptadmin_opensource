package hub

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOrderedRefreshWitness(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), OAuthClientSecret: "fixture", PublicOrigin: "https://qa.test", MCPResource: "https://qa.test/mcp"}
	open := func() *Server {
		return &Server{cfg: cfg}
	}
	s := open()
	now := time.Now()
	previous, old, err := newOAuthRefreshToken("qa", cfg.MCPResource, "gptadmin.read", now)
	if err != nil {
		t.Fatal(err)
	}
	fresh, next, err := newOAuthRefreshToken("qa", cfg.MCPResource, "gptadmin.read", now)
	if err != nil {
		t.Fatal(err)
	}
	step := refreshStep{old.TokenDigest, next.ID, next.TokenDigest, next.IssuedAt, next.ExpiresAt}
	p := refreshProposal{Roster: "roster", Writer: "a", Members: []string{"a", "b", "c"}, Ballot: nextRefreshBallot(""), Step: step}
	receipt := refreshCertificate{p, map[string][]byte{"a": s.refreshMAC("accepted", "a", p)}}
	ctx := context.Background()
	q := refreshRequest{Phase: "prepare", Proposal: p}
	if _, err := s.refreshWitnessState(ctx, q); err != nil {
		t.Fatal(err)
	}
	q.Phase = "accept"
	if state, err := open().refreshWitnessState(ctx, q); err != nil || state.Accepted == nil || state.Commit != nil || s.validRefreshCertificate(receipt, step.Previous) {
		t.Fatalf("accept must not commit without a majority: %v", err)
	}
	receipt.Votes["b"] = s.refreshMAC("accepted", "b", p)
	for _, field := range []string{"key", "origin", "resource", "digest"} {
		other := open()
		modified := receipt
		switch field {
		case "key":
			other.cfg.OAuthClientSecret = "other"
		case "origin":
			other.cfg.PublicOrigin = "https://other.test"
		case "resource":
			other.cfg.MCPResource = "https://other.test/mcp"
		case "digest":
			modified.Proposal.Step.Digest = sha256Hex([]byte("different"))
		}
		if other.validRefreshCertificate(modified, step.Previous) {
			t.Fatalf("accepted wrong %s", field)
		}
	}
	q.Phase, q.Votes = "commit", receipt.Votes
	for _, witness := range []*Server{s, open()} {
		state, err := witness.refreshWitnessState(ctx, q)
		if err != nil || state.Commit == nil || !witness.validRefreshCertificate(*state.Commit, step.Previous) {
			t.Fatalf("lost witness on restart: %v", err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "oauth-rotation", step.Previous+".json"))
	if err != nil || bytes.Contains(raw, []byte(previous)) || bytes.Contains(raw, []byte(fresh)) {
		t.Fatalf("missing receipt or persisted bearer: %v", err)
	}
	q.Proposal.Step.Digest = sha256Hex([]byte("second successor"))
	for id := range q.Votes {
		q.Votes[id] = s.refreshMAC("accepted", id, q.Proposal)
	}
	if _, err := open().refreshWitnessState(ctx, q); err == nil {
		t.Fatal("double rotation")
	}
}
