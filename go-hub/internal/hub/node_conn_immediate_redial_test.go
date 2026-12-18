package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNodeConnRedialsEstablishedSocketOnceBeforeBackoff(t *testing.T) {
	writer := nodeConnWriterNode(t, "writer-node")
	target := "shell:member-a"
	h := writer.Handler()
	attempts := make(chan struct{}, 10)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeConnConnectPath {
			attempts <- struct{}{}
		}
		h.ServeHTTP(w, r)
	}))
	defer web.Close()
	writer.cfg.NodePublicURL = web.URL
	writer.ensureWriterSelfEntry()
	member, nodeID, nodeKey := membershipMemberNode(t, "member-a", web.URL, "writer-node-identity")
	member.cfg.AuthSourceID = "writer-node-identity"
	grant := membershipIssueGrant(t, writer, target)
	joined := membershipJoin(t, writer, grant, nodeID, nodeKey, target, "https://unreachable.invalid")
	if joined["__status"] != http.StatusOK || joined["state"] != nodeStateJoining {
		t.Fatalf("join failed: %v", joined)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	member.membershipMemberTick(client, true)
	member.membershipMemberTick(client, false)
	member.startMembershipLoops()
	await := func(deadline time.Duration) {
		t.Helper()
		select {
		case <-attempts:
		case <-time.After(deadline):
			t.Fatalf("no authenticated handshake within %v", deadline)
		}
	}
	await(8 * time.Second)
	waitForNodeConn(t, writer, target)
	first := writer.nodeConns.get(target)
	first.close()
	await(3 * time.Second)
	waitForNodeConn(t, writer, target)
	second := writer.nodeConns.get(target)
	if second == first {
		t.Fatal("old connection was not replaced")
	}
	second.close()
	select {
	case <-attempts:
		t.Fatal("a rapid second disconnect drained the bounded reconnect allowance")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestNodeConnStartupOriginRequiresExistingPinAndIdentity(t *testing.T) {
	identity := nodeIdentity{Schema: nodeIdentityTag, NodeID: "test-reader", NodeKey: "test-key",
		WriterID: "logical-writer", WriterURL: "https://writer.example:443"}
	for _, tc := range []struct {
		name, source, pin string
		mutate            func(*nodeIdentity)
		ok                bool
	}{
		{name: "both logical and physical pin", source: identity.WriterID, pin: "192.0.2.1", ok: true},
		{name: "missing physical pin", source: identity.WriterID},
		{name: "missing authority source", pin: "192.0.2.1"},
		{name: "different authority source", source: "other-writer", pin: "192.0.2.1"},
		{name: "http origin", source: identity.WriterID, pin: "192.0.2.1", mutate: func(i *nodeIdentity) { i.WriterURL = "http://writer.example" }},
		{name: "new identity without key", source: identity.WriterID, pin: "192.0.2.1", mutate: func(i *nodeIdentity) { i.NodeKey = "" }},
		{name: "seed URL cannot replace enrollment", source: identity.WriterID, pin: "192.0.2.1", mutate: func(i *nodeIdentity) { i.WriterURL = "" }},
		{name: "signed writer base URL cannot have route", source: identity.WriterID, pin: "192.0.2.1", mutate: func(i *nodeIdentity) { i.WriterURL = "https://writer.example/other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := identity
			if tc.mutate != nil {
				tc.mutate(&candidate)
			}
			got := pinnedNodeConnOrigin(&candidate, tc.source, tc.pin)
			if tc.ok && got != identity.WriterURL || !tc.ok && got != "" {
				t.Fatal("startup dial pin incorrectly admitted or denied")
			}
		})
	}
}
