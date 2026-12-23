package hub

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A reader enrolled under the same logical writer ID retains an obsolete
// persisted route after the writer's physical host moves. The explicitly
// configured TLS seed + physical pin must be used consistently for membership,
// durable queue negotiation, and the subsequent poll/receipt transport.
func TestPinnedReaderWriterRouteAfterOwnerMove(t *testing.T) {
	const stale = "https://old-writer.invalid:19443"
	const seed = "https://new-writer.invalid"
	const writerID = "fixture-writer-id"
	s := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader", AuthSourceID: writerID,
		NodeSeedURL: seed, NodeWriterConnectTo: "127.0.0.1", DefaultTimeout: time.Second})
	defer s.Close()
	s.nodeIdentity = &nodeIdentity{NodeID: "fixture-member-id", NodeKey: strings.Repeat("k", 32), WriterID: writerID, WriterURL: stale}
	membershipClient := newNodeMembershipClient(s.cfg.NodeWriterConnectTo)
	if got, client := s.memberWriterRoute(membershipClient); got != seed || client != membershipClient {
		t.Fatalf("heartbeat route=%q, expected pinned seed %q", got, seed)
	}
	if got := s.memberPollOriginFallback(); got != seed {
		t.Fatalf("queue fallback route=%q, expected pinned seed %q", got, seed)
	}
	if s.memberQueuePeerClient(seed, true) == s.nodePeerClient || s.memberQueuePeerClient(stale, true) != s.nodePeerClient || s.memberQueuePeerClient(seed, false) != s.nodePeerClient {
		t.Fatal("writer physical pin did not follow only the effective writer route")
	}
	s.memberQuorumHubs.Set([]string{seed})
	if got, client := s.memberWriterRoute(membershipClient); got != seed || client != membershipClient {
		t.Fatal("same writer in roster lost physical pin")
	}
	const voter = "https://different-voter.invalid"
	s.memberQuorumHubs.Set([]string{voter})
	if got, client := s.memberWriterRoute(membershipClient); got != voter || client != s.nodePeerClient || s.memberPollOriginFallback() != stale || s.memberQueuePeerClient(voter, true) != s.nodePeerClient {
		t.Fatal("authenticated quorum roster was overridden by unrelated physical pin")
	}
	if s.nodeIdentity.WriterURL != stale || s.nodeIdentity.WriterID != writerID {
		t.Fatal("route selection mutated enrollment")
	}
	// An authenticated heartbeat from an ordered writer may update its public
	// alias while explicitly withdrawing quorum_hubs (no Raft roster). That
	// logical source is unchanged and the next ordinary poll/heartbeat must
	// continue through the installation's physical pin.
	s.memberQuorumHubs.Clear()
	s.nodeIdentity.WriterURL = "https://canonical-announced-alias.invalid"
	if got, client := s.memberWriterRoute(membershipClient); got != seed || client != membershipClient || s.memberPollOriginFallback() != seed {
		t.Fatal("authenticated writer alias update displaced the explicit physical route")
	}
}

// No auth or queue bypass: the new route must be an explicit, physically
// pinned seed for the enrolled source. Ordinary bootstrap aliases, mismatched
// writer IDs, malformed URLs and insecure non-loopback origins cannot override.
func TestPinnedReaderWriterRouteRejectsUnprovenSeed(t *testing.T) {
	const canonical = "https://identity-writer.invalid"
	for _, tc := range []struct{ name, source, seed, pin string }{
		{"source mismatch", "other", "https://seed.invalid", "127.0.0.1"},
		{"source absent", "", "https://seed.invalid", "127.0.0.1"},
		{"no physical pin", "writer", "https://seed.invalid", ""},
		{"malformed physical pin", "writer", "https://seed.invalid", "hostname.invalid"},
		{"insecure nonloopback", "writer", "http://seed.invalid", "127.0.0.1"},
		{"credentials", "writer", "https://user:pass@seed.invalid", "127.0.0.1"},
		{"path", "writer", "https://seed.invalid/extra", "127.0.0.1"},
		{"query", "writer", "https://seed.invalid?q=x", "127.0.0.1"},
		{"fragment", "writer", "https://seed.invalid#x", "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader", AuthSourceID: tc.source, NodeSeedURL: tc.seed, NodeWriterConnectTo: tc.pin})
			defer s.Close()
			s.nodeIdentity = &nodeIdentity{WriterID: "writer", WriterURL: canonical}
			if s.memberWriterURL() != canonical || s.memberPollOriginFallback() != canonical || s.memberQueuePeerClient(tc.seed, true) != s.nodePeerClient {
				t.Fatal("untrusted seed superseded enrolled writer route")
			}
		})
	}
}

func TestPinnedReaderDurableProbeStillRequiresLocalAndRemoteAuthorization(t *testing.T) {
	// The local HTTP handler is real; the remote endpoint deliberately denies
	// the member credential. A route change must never convert that denial
	// into a capability or call any ordinary queue endpoint.
	const localKey = "fixture-local-auth-token-1234567890123456"
	const memberKey = "fixture-member-auth-token-123456789012345"
	var probeCount, unexpected atomic.Int64
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != memberQueuePrefix+"fixture/durable-capability" || r.Header.Get("Authorization") != "Bearer "+memberKey {
			unexpected.Add(1)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		probeCount.Add(1)
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer writer.Close()
	// No physical pin for this fixture: use the actual TLS listener and its
	// client trust. This still tests the preserved authorization boundary.
	s := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader", AuthSourceID: "writer", NodeSeedURL: writer.URL, ShellToken: "fixture-shared"})
	defer s.Close()
	s.nodeIdentity = &nodeIdentity{NodeID: "member", NodeKey: memberKey, WriterID: "writer", WriterURL: writer.URL}
	s.nodePeerClient = writer.Client()
	if err := s.RegisterLocalExecutor("fixture", map[string]string{"server_id": "signed-id", "public_key": "public", "fingerprint": "fingerprint"}, localKey); err != nil {
		t.Fatal(err)
	}
	handler := s.Handler()
	probe := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/queue/fixture/durable-capability?server_id=signed-id&public_key=public&fingerprint=fingerprint", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if got := probe("wrong-local-credential"); got != http.StatusUnauthorized || probeCount.Load() != 0 {
		t.Fatal("unauthenticated local probe reached writer")
	}
	if got := probe(localKey); got != http.StatusForbidden || probeCount.Load() != 1 || unexpected.Load() != 0 {
		t.Fatalf("remote denial was not preserved: status=%d probes=%d unexpected=%d", got, probeCount.Load(), unexpected.Load())
	}
}

func TestQuorumVoterDoesNotUseInstallerSeedOverride(t *testing.T) {
	const seed = "https://seed.invalid"
	const canonical = "https://enrolled.invalid"
	s := &Server{cfg: Config{AuthMode: "reader", AuthSourceID: "writer", NodeSeedURL: seed, NodeWriterConnectTo: "127.0.0.1"},
		quorumNode: &quorum.Node{}, nodeIdentity: &nodeIdentity{WriterID: "writer", WriterURL: canonical}, nodePeerClient: &http.Client{}}
	if s.memberWriterURL() != canonical || s.memberQueuePeerClient(seed, true) != s.nodePeerClient {
		t.Fatal("Raft voter was routed through the installation's writer seed")
	}
}

// Positive real HTTP boundary: an enrolled local executor authenticates to
// the reader, and only the explicitly pinned writer receives member-authenticated
// capability/idle-poll requests. No command, private key or production data.
func TestPinnedReaderDurableProbeAndPollReachMovedWriter(t *testing.T) {
	const localKey = "fixture-local-auth-token-1234567890123456"
	const memberKey = "fixture-member-auth-token-123456789012345"
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := base64.RawURLEncoding.EncodeToString(pub)
	sum := sha256.Sum256(pub)
	fingerprint := "SHA256:" + base64.RawURLEncoding.EncodeToString(sum[:])
	const executorID = "signed-id"
	var staleHits, probes, polls, unexpected atomic.Int64
	stale := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		staleHits.Add(1)
		http.Error(w, "obsolete writer", http.StatusServiceUnavailable)
	}))
	defer stale.Close()
	var wantHost atomic.Value
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, fp := executorPollIdentity(r)
		if r.Method != http.MethodGet || r.Host != wantHost.Load() || r.Header.Get("Authorization") != "Bearer "+memberKey || id != executorID || fp != fingerprint {
			unexpected.Add(1)
			http.Error(w, "unexpected route or credential", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case memberQueuePrefix + "fixture/durable-capability":
			probes.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"durable_accept": 1})
		case memberQueuePrefix + "fixture":
			polls.Add(1)
			if r.URL.Query().Get("durable_accept") != "1" {
				unexpected.Add(1)
				http.Error(w, "missing negotiated capability", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": map[string]any{"queue_long_poll_seconds": 1}})
		default:
			unexpected.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer writer.Close()
	endpoint, err := url.Parse(writer.URL)
	if err != nil {
		t.Fatal(err)
	}
	cert := writer.Certificate()
	if len(cert.DNSNames) == 0 {
		t.Fatal("TLS fixture certificate lacks verified DNS identity")
	}
	endpoint.Host = net.JoinHostPort(cert.DNSNames[0], endpoint.Port())
	wantHost.Store(endpoint.Host)
	seed := endpoint.String()
	s := New(Config{ConfigDir: t.TempDir(), AuthMode: "reader", AuthSourceID: "writer",
		NodeSeedURL: seed, NodeWriterConnectTo: "127.0.0.1", ShellToken: "fixture-shared",
		DefaultTimeout: time.Second, PollMaxTimeout: time.Second})
	defer s.Close()
	s.nodeIdentity = &nodeIdentity{NodeID: "member", NodeKey: memberKey, WriterID: "writer", WriterURL: stale.URL}
	if err := s.RegisterLocalExecutor("fixture", map[string]string{"server_id": executorID, "public_key": publicKey, "fingerprint": fingerprint}, localKey); err != nil {
		t.Fatal(err)
	}
	// The production transport remains the one selected by the real code;
	// trust only the fixture certificate, preserving TLS hostname validation.
	client := s.memberQueuePeerClient(seed, true)
	if client == s.nodePeerClient {
		t.Fatal("moved writer route has no physical pin")
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	handler := s.Handler()
	get := func(path, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	identityQuery := url.Values{"server_id": {executorID}, "public_key": {publicKey}, "fingerprint": {fingerprint}}.Encode()
	probe := get("/queue/fixture/durable-capability?"+identityQuery, localKey)
	var capability struct {
		Durable int `json:"durable_accept"`
	}
	if probe.Code != http.StatusOK || json.Unmarshal(probe.Body.Bytes(), &capability) != nil || capability.Durable != 1 {
		t.Fatalf("local capability did not reach moved writer: HTTP %d %s", probe.Code, probe.Body.String())
	}
	poll := get("/queue/fixture?timeout=1&durable_accept=1&"+identityQuery, localKey)
	var idle map[string]any
	if poll.Code != http.StatusOK || json.Unmarshal(poll.Body.Bytes(), &idle) != nil || idle["id"] != nil || idle["runtime_settings"] == nil {
		t.Fatalf("idle poll did not reach moved writer: HTTP %d %s", poll.Code, poll.Body.String())
	}
	if probes.Load() != 1 || polls.Load() != 1 || staleHits.Load() != 0 || unexpected.Load() != 0 {
		t.Fatalf("route evidence: probes=%d polls=%d stale=%d unexpected=%d", probes.Load(), polls.Load(), staleHits.Load(), unexpected.Load())
	}
	if s.nodeIdentity.WriterURL != stale.URL || s.nodeIdentity.WriterID != "writer" {
		t.Fatal("route test rewrote enrollment")
	}
}
