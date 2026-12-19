package quorum

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
)

// This test adapter wraps outbound sockets AFTER the real TLS and enrolled
// node-key handshake. Accepted sockets are served by the unchanged stream.
// No host networking changes are needed: every listener is on 127.0.0.1.
type loopbackPartition struct {
	mu       sync.Mutex
	minority map[raft.ServerAddress]bool
	conns    map[*loopbackPartitionConn]struct{}
}

type loopbackPartitionConn struct {
	net.Conn
	partition *loopbackPartition
	from, to  raft.ServerAddress
}

func (c *loopbackPartitionConn) Close() error {
	c.partition.mu.Lock()
	delete(c.partition.conns, c)
	c.partition.mu.Unlock()
	return c.Conn.Close()
}

type loopbackPartitionStream struct {
	*secureStream
	partition *loopbackPartition
	from      raft.ServerAddress
}

func (s *loopbackPartitionStream) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	p := s.partition
	p.mu.Lock()
	blocked := p.minority[s.from] != p.minority[address]
	p.mu.Unlock()
	if blocked {
		return nil, errors.New("fixture partition closed cross-group link")
	}
	conn, err := s.secureStream.Dial(address, timeout)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.minority[s.from] != p.minority[address] {
		_ = conn.Close()
		return nil, errors.New("fixture partition closed in-flight cross-group link")
	}
	tracked := &loopbackPartitionConn{Conn: conn, partition: p, from: s.from, to: address}
	p.conns[tracked] = struct{}{}
	return tracked, nil
}

func (p *loopbackPartition) setMinority(group map[raft.ServerAddress]bool) int {
	p.mu.Lock()
	p.minority = group
	var cut []net.Conn
	for c := range p.conns {
		if group[c.from] != group[c.to] {
			delete(p.conns, c)
			cut = append(cut, c.Conn)
		}
	}
	p.mu.Unlock()
	// Close the underlying sockets, including pooled Raft streams borrowed
	// before the cut. New cross-group dials are fenced above.
	for _, c := range cut {
		_ = c.Close()
	}
	return len(cut)
}

// Run seven real Raft instances using the existing authenticated TCP stream
// and Node read/write methods, with disposable keys and in-memory Raft storage.
// This covers a live transport cut, not deployment, disk restore, HTTP ingress
// or queued witness handoff.
func TestSecureSevenVotersFivePlusTwoLoopback(t *testing.T) {
	nodes, gate := openSevenPartitionVoters(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	wait := func(label string, check func() bool) {
		t.Helper()
		timer := time.NewTicker(25 * time.Millisecond)
		defer timer.Stop()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", label, ctx.Err())
			case <-timer.C:
			}
		}
	}
	isLeader := func(group []*Node) *Node {
		var elected *Node
		for _, node := range group {
			if node.Status().Leader {
				if elected != nil {
					return nil
				}
				elected = node
			}
		}
		return elected
	}
	var original *Node
	wait("one elected leader", func() bool { original = isLeader(nodes); return original != nil })
	for _, node := range nodes {
		if err := promoteFixtureVoter(ctx, nodes, original, node.config.NodeID); err != nil {
			t.Fatalf("promote fixture voter %s: %v", node.config.NodeID, err)
		}
	}
	wait("seven committed voters", func() bool {
		for _, n := range nodes {
			if n.Status().VoterCount != 7 {
				return false
			}
		}
		original = isLeader(nodes)
		return original != nil
	})
	const ns, key = "test", "partition-record"
	commit := func(n *Node, revision uint64) error {
		call, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return n.ApplyRecord(call, ns, key, Record{Revision: revision, Value: []byte(fmt.Sprintf(`{"revision":%d}`, revision))})
	}
	if err := commit(original, 1); err != nil {
		t.Fatalf("initial secure commit: %v", err)
	}
	wait("initial record on all seven", func() bool {
		for _, n := range nodes {
			r, ok := n.LocalRecord(ns, key)
			if !ok || r.Revision != 1 {
				return false
			}
		}
		return true
	})
	minority := []*Node{original}
	majority := make([]*Node, 0, 5)
	for _, n := range nodes {
		if n == original {
			continue
		}
		if len(minority) == 1 {
			minority = append(minority, n)
		} else {
			majority = append(majority, n)
		}
	}
	split := map[raft.ServerAddress]bool{}
	for _, n := range minority {
		split[raft.ServerAddress(n.config.Advertise)] = true
	}
	if cut := gate.setMinority(split); cut == 0 {
		t.Fatal("fixture did not cut any established authenticated cross-group connection")
	}
	// The old leader is in the two-node side. A local replica still has
	// revision 1, but must not return it as a linearized read even while
	// the majority is electing its next leader.
	assertReadDenied := func(n *Node) {
		t.Helper()
		call, end := context.WithTimeout(ctx, 2*time.Second)
		defer end()
		r, ok, err := n.ReadRecord(call, ns, key)
		if ok || r.Revision != 0 || (!errors.Is(err, ErrNoQuorum) && !errors.Is(err, ErrNotLeader)) {
			t.Fatalf("minority returned a stale linearizable read: rev=%d found=%t err=%v", r.Revision, ok, err)
		}
	}
	assertReadDenied(original)
	var writer *Node
	wait("new majority leader after cutting the previous leader into the minority", func() bool {
		writer = isLeader(majority)
		return writer != nil
	})
	if err := commit(writer, 2); err != nil {
		t.Fatalf("majority did not commit on the live 5-node partition: %v", err)
	}
	call, end := context.WithTimeout(ctx, 2*time.Second)
	most, ok, err := writer.ReadRecord(call, ns, key)
	end()
	if err != nil || !ok || most.Revision != 2 {
		t.Fatalf("majority linearized read: rev=%d found=%t err=%v", most.Revision, ok, err)
	}
	for _, n := range minority {
		if err := commit(n, 3); !errors.Is(err, ErrNoQuorum) && !errors.Is(err, ErrNotLeader) {
			t.Fatalf("minority accepted or returned unexpected write outcome: %v", err)
		}
		assertReadDenied(n)
		if r, ok := n.LocalRecord(ns, key); !ok || r.Revision != 1 {
			t.Fatalf("minority local recovery view did not stay at the original committed record: rev=%d found=%t", r.Revision, ok)
		}
	}
	gate.setMinority(nil)
	wait("all seven converge after heal without the rejected revision", func() bool {
		for _, n := range nodes {
			r, ok := n.LocalRecord(ns, key)
			if !ok || r.Revision != 2 {
				return false
			}
		}
		return true
	})
}

func openSevenPartitionVoters(t *testing.T) ([]*Node, *loopbackPartition) {
	t.Helper()
	root := t.TempDir()
	voters := make([]testVoter, 7)
	reservations := make([]net.Listener, 0, len(voters))
	defer func() {
		for _, l := range reservations {
			_ = l.Close()
		}
	}()
	for i := range voters {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		reservations = append(reservations, l)
		id := fmt.Sprintf("fixture-%d", i)
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			t.Fatal(err)
		}
		voters[i] = testVoter{id: id, key: hex.EncodeToString(key[:]), addr: l.Addr().String(), serverName: id + ".test", certFile: filepath.Join(root, id+".crt"), keyFile: filepath.Join(root, id+".key")}
	}
	ca, key := testCA(t)
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(root, "ca.crt")
	if err = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	peers := make([]Peer, len(voters))
	bootstrap := raft.Configuration{Servers: make([]raft.Server, len(voters))}
	for i, v := range voters {
		writeTestServerCert(t, v, ca, key)
		peers[i] = Peer{ID: v.id, Address: v.addr, ServerName: v.serverName, NodeKeyHash: nodeKeyHash(v.key), FailureDomain: v.id}
		bootstrap.Servers[i] = raft.Server{ID: raft.ServerID(v.id), Address: raft.ServerAddress(v.addr), Suffrage: raft.Nonvoter}
	}
	bootstrap.Servers[0].Suffrage = raft.Voter
	gate := &loopbackPartition{conns: map[*loopbackPartitionConn]struct{}{}}
	nodes := make([]*Node, 0, len(voters))
	for i, v := range voters {
		if err := reservations[i].Close(); err != nil {
			t.Fatal(err)
		}
		c, err := (Config{Mode: Replicated, ClusterID: "seven-loopback", NodeID: v.id, BootstrapperID: voters[0].id, NodeKey: v.key,
			BindAddress: v.addr, Advertise: v.addr, DataDir: filepath.Join(root, v.id), TLSCertFile: v.certFile, TLSKeyFile: v.keyFile,
			TLSCAFile: caPath, Peers: peers, Bootstrap: i == 0, RPCDeadline: 2 * time.Second, ApplyDeadline: 2 * time.Second, BarrierDeadline: 2 * time.Second}).normalized()
		if err != nil {
			t.Fatal(err)
		}
		stream, err := newSecureStream(c)
		if err != nil {
			t.Fatal(err)
		}
		transport := raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
			Stream:  &loopbackPartitionStream{secureStream: stream, partition: gate, from: raft.ServerAddress(v.addr)},
			MaxPool: 2, Timeout: c.RPCDeadline, Logger: hclog.NewNullLogger(),
		})
		t.Cleanup(func() { _ = transport.Close() })
		cfg := raft.DefaultConfig()
		cfg.LocalID = raft.ServerID(v.id)
		cfg.Logger = hclog.NewNullLogger()
		store := raft.NewInmemStore()
		snapshots := raft.NewInmemSnapshotStore()
		if i == 0 {
			if err := raft.BootstrapCluster(cfg, store, store, snapshots, transport, bootstrap); err != nil {
				t.Fatal(err)
			}
		}
		fsm := newStateMachine(c.ClusterID, nil, ExternalSnapshotCallbacks{}, 0)
		r, err := raft.NewRaft(cfg, fsm, store, store, snapshots, transport)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Shutdown().Error() })
		nodes = append(nodes, &Node{config: c, raft: r, transport: transport, fsm: fsm})
	}
	return nodes, gate
}
