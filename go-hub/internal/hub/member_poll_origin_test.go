package hub

import "testing"

// A reader whose identity file lost the hub list keeps one narrow fallback:
// the pinned writer origin forwards only the local executor's queue polls,
// never the new-work refusal or any other member route.
func TestMemberPollOriginFallback(t *testing.T) {
	cfg := FromEnv()
	cfg.AuthMode = "reader"
	s := New(cfg)
	s.nodeIdentity = &nodeIdentity{NodeID: "member-1", NodeKey: "kkkk", WriterID: "writer-1", WriterURL: "https://writer.example"}
	if got := s.memberPollOriginFallback(); got != "https://writer.example" {
		t.Fatalf("fallback = %q, want the pinned writer origin", got)
	}
	s.cfg.AuthMode = "legacy"
	if got := s.memberPollOriginFallback(); got != "" {
		t.Fatalf("legacy hub fallback = %q, want none", got)
	}
	s.cfg.AuthMode = "reader"
	s.nodeIdentity = &nodeIdentity{NodeID: "member-1", NodeKey: "kkkk"}
	if got := s.memberPollOriginFallback(); got != "" {
		t.Fatalf("identity without a writer origin = %q, want none", got)
	}
}
