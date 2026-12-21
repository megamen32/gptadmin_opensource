package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDrainingExactRemoteChildCannotEnterOrdinaryQueue(t *testing.T) {
	s := New(Config{CtlToken: "test", DefaultTimeout: 1})
	defer s.Close()
	s.ordered = &orderedControl{}
	now := s.now()
	s.membership = &nodeMembershipState{WriterID: "node-a", Nodes: map[string]*nodeMember{
		"node-b": {NodeID: "node-b", KeyHash: "hash-b", Name: "shell:b", LocalID: "executor-b",
			LocalFingerprint: "fp-b", State: nodeStateDraining, LeaseExpires: now.Add(time.Minute),
			Capabilities: []string{"executor"}},
		"node-c": {NodeID: "node-c", KeyHash: "hash-c", Name: "shell:c", LocalID: "executor-c",
			LocalFingerprint: "fp-c", State: nodeStateReady, LeaseExpires: now.Add(time.Minute),
			Capabilities: []string{"executor"}},
		"old-b": {NodeID: "old-b", Name: "shell:b", State: nodeStateDisabled},
	}}
	r := httptest.NewRequest(http.MethodPost, "/server/synthetic-child/mcp", nil)
	r.Header.Set("Authorization", "Bearer test")
	run := func(target string) map[string]any {
		return s.callShellToolWithReceiptTargetForRequest(r, target, "mcp:"+target+":test-child", "mcp_call",
			map[string]any{"ref": "test-child", "name": "echo", "arguments": map[string]any{"value": "scope-test"}},
			true, time.Second, "", "", nil, nil)
	}
	if result := run("shell:b"); result["executed"] != false || result["detail"] != nodeDrainRetryDetail || result["job_id"] != nil {
		t.Fatalf("b reserved or admitted work after confirmed drain: %v", result)
	}
	if result := run("shell:a"); result["job_id"] == nil {
		t.Fatalf("healthy A affected: %v", result)
	}
	if result := run("shell:c"); result["job_id"] == nil {
		t.Fatalf("healthy sibling affected: %v", result)
	}
	s.membership.Nodes["node-b"].State = nodeStateReady
	old := s.membership.Nodes["old-b"]
	old.State = nodeStateReady
	if result := run("shell:b"); result["executed"] != false || result["job_id"] != nil {
		t.Fatal("ambiguous active owners admitted work")
	}
	old.State = nodeStateDisabled
	old.NodeID = "wrong"
	if result := run("shell:b"); result["executed"] != false || result["job_id"] != nil {
		t.Fatal("mismatched enrollment admitted work")
	}
	old.NodeID = "old-b"
	s.membership.Nodes["node-b"].State = nodeStateDisabled
	if result := run("shell:b"); result["executed"] != false || result["job_id"] != nil {
		t.Fatal("disabled-only target admitted work")
	}
	s.membership.Nodes["node-b"].State = nodeStateReady
	if len(s.shellQueues["b"]) != 0 {
		t.Fatal("previously rejected B write appeared after resume")
	}
	if result := run("shell:b"); result["job_id"] == nil || len(s.shellQueues["b"]) != 1 {
		t.Fatalf("fresh B write after recovery was not admitted exactly once: %v", result)
	}
}

func TestOrderedMemberAdmissionReusesMembershipLockHeldForSequence(t *testing.T) {
	s := New(Config{CtlToken: "test", DefaultTimeout: 1})
	defer s.Close()
	s.ordered = &orderedControl{}
	s.membership = &nodeMembershipState{WriterID: "node-a", Nodes: map[string]*nodeMember{
		"node-b": {NodeID: "node-b", KeyHash: "hash-b", Name: "shell:b", LocalID: "executor-b",
			LocalFingerprint: "fp-b", State: nodeStateDraining, LeaseExpires: s.now().Add(time.Minute),
			Capabilities: []string{"executor"}},
	}}
	type result struct{ draining, resumed bool }
	done := make(chan result, 1)
	go func() {
		s.mu.Lock()
		s.membershipMu.Lock() // The native sequence gate already owns this lock.
		draining := s.orderedMemberAdmissionFencedBothLocked("shell:b")
		s.membership.Nodes["node-b"].State = nodeStateReady
		resumed := s.orderedMemberAdmissionFencedBothLocked("shell:b")
		s.membershipMu.Unlock()
		s.mu.Unlock()
		done <- result{draining, resumed}
	}()
	select {
	case got := <-done:
		if !got.draining || got.resumed {
			t.Fatalf("wrong drain state under shared membership lock: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ordered member gate attempted to lock the held membership mutex again")
	}
}
