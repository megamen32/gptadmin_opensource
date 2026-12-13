//go:build virtualip

package blackbox_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/megamen32/gptadmin/go-proxyrelay/internal/relay"
	"github.com/megamen32/gptadmin/go-proxyrelay/internal/ticket"
)

// Only the underlying sockets are replaced. There is no system dialer or DNS fallback.
type pipeListener struct {
	incoming chan net.Conn
	stop     context.CancelFunc
	ctx      context.Context
}

func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }
func (l pipeListener) Close() error   { l.stop(); return nil }
func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}
func (l pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case l.incoming <- b:
		return a, nil
	case <-ctx.Done():
	case <-l.ctx.Done():
	}
	a.Close()
	b.Close()
	return nil, net.ErrClosed
}

type virtualPair struct {
	ctx           context.Context
	server        *relay.Server
	client, agent *websocket.Conn
}

// The source IP is a synthetic profile label. The receiver's fixed ticket models
// its address binding; neither IP is assigned to an interface or routed.
func newVirtualPair(t *testing.T, profile, agent, target string) virtualPair {
	t.Helper()
	key := make([]byte, 32)
	rand.Read(key)
	signer, err := ticket.NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	verifier, err := ticket.NewVerifier(key, func() time.Time { return now }, 4)
	if err != nil {
		t.Fatal(err)
	}
	s, err := relay.New(relay.Config{Verifier: verifier, HandshakeTimeout: time.Second, PairTimeout: 2 * time.Second, WriteTimeout: time.Second, MaxHandshakeBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	l := pipeListener{make(chan net.Conn), cancel, ctx}
	done := make(chan struct{}, 2)
	h := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		s.Handler().ServeHTTP(w, r)
	})}
	served := make(chan error, 1)
	go func() { served <- h.Serve(l) }()
	t.Cleanup(func() {
		s.Close()
		h.Close()
		cancel()
		deadline := time.After(3 * time.Second)
		for range 2 {
			select {
			case <-done:
			case <-deadline:
				t.Fatal("relay handler did not exit")
			}
		}
		select {
		case err := <-served:
			if err != http.ErrServerClosed {
				t.Errorf("serve: %v", err)
			}
		case <-deadline:
			t.Fatal("listener did not exit")
		}
		if n := s.Stats().ActiveSessions; n != 0 {
			t.Errorf("%d sessions survived cleanup", n)
		}
		if _, err := l.dial(context.Background(), "tcp", "relay.invalid:80"); err != net.ErrClosed {
			t.Fatal("listener still accepts connections")
		}
	})
	opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{DialContext: l.dial}}}
	limits := ticket.Limits{MaxFrameBytes: 1024, MaxBytes: 1024, MaxPendingFrames: 2, DialTimeoutSeconds: 1, IdleTimeoutSeconds: 5, MaxStreamLifetimeSeconds: 10, MaxStreamsPerAgent: 1, MaxStreamsPerProfile: 1}
	connect := func(role, profile, agent, target string) *websocket.Conn {
		t.Helper()
		raw, err := signer.SignStream(ticket.Claims{
			Kind: ticket.KindStream, ProtocolVersion: relay.ProtocolVersion, CapabilityID: "fixture", StreamID: "one",
			ProfileID: profile, AgentID: agent, Target: target, Role: role, JTI: role, ExpiresAt: now.Add(time.Minute).Unix(), Limits: limits,
		})
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := websocket.Dial(ctx, "ws://relay.invalid/v1/stream/"+role, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		msg, err := json.Marshal(relay.Handshake{ProtocolVersion: relay.ProtocolVersion, Ticket: raw})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	return virtualPair{ctx, s, connect(ticket.RoleClient, profile, agent, target), connect(ticket.RoleAgent, "203.0.113.10", "peer-b", "203.0.113.10:8080")}
}

func (p virtualPair) requireDenied(t *testing.T) {
	t.Helper()
	reset := make(chan bool, 2)
	for _, conn := range []*websocket.Conn{p.client, p.agent} {
		go func() {
			typ, raw, err := conn.Read(p.ctx)
			frame, decodeErr := relay.DecodeFrame(raw, 1024)
			reset <- err == nil && typ == websocket.MessageBinary && decodeErr == nil && frame.Type == relay.FrameReset
		}()
	}
	a, b := <-reset, <-reset
	if stats := p.server.Stats(); a == b || stats.AuthenticatedPeers != 2 || stats.PairsStarted != 0 || stats.ActiveSessions != 0 || p.ctx.Err() != nil {
		t.Fatalf("expected mismatch reset before pairing: %+v", stats)
	}
}

func (p virtualPair) requireOpen(t *testing.T) {
	t.Helper()
	for _, conn := range []*websocket.Conn{p.client, p.agent} {
		typ, raw, err := conn.Read(p.ctx)
		var ready relay.Ready
		if err != nil || typ != websocket.MessageText || json.Unmarshal(raw, &ready) != nil || ready.State != "open" || ready.StreamID != "one" {
			t.Fatalf("not paired: %v %+v", err, ready)
		}
	}
}

func (p virtualPair) exchange(t *testing.T, outbound bool, payload []byte, want relay.FrameType) []byte {
	t.Helper()
	from, to := p.client, p.agent
	if !outbound {
		from, to = to, from
	}
	raw, err := relay.EncodeFrame(relay.Frame{Type: relay.FrameData, Payload: payload}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := from.Write(p.ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatal(err)
	}
	typ, data, err := to.Read(p.ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("receive: %v %v", typ, err)
	}
	frame, err := relay.DecodeFrame(data, 1024)
	if err != nil || frame.Type != want {
		t.Fatalf("frame type %v, want %v: %v", frame.Type, want, err)
	}
	return frame.Payload
}
