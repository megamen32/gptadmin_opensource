package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/transport"
)

// OriginalIngress binds two authenticated identities of the same trusted
// leasing Hub. Neither a general mesh member nor a general CA client suffices.
type OriginalIngress struct {
	Executor             *Server
	OfferOpener          transport.Opener
	HubPeer              string
	HubCertificateSHA256 [32]byte
	AuthenticateMeshD    func(*net.UnixConn) error
	MaxFrameBytes        int64
}

func (in OriginalIngress) admit(ctx context.Context, frame transport.Frame) ([]byte, error) {
	s := in.Executor
	if !s.OriginalCommandReady() {
		return nil, errOriginalCommandNotAdmitted
	}
	offer, err := in.OfferOpener.Open(s.identity.ServerID, frame)
	var job hub.QueueJob
	if err != nil || json.Unmarshal(offer, &job) != nil || !s.beginQueuePoll() {
		return nil, errOriginalCommandNotAdmitted
	}
	defer s.endQueuePoll()
	// This is the same admission, fenced handoff, claim and receipt delivery
	// as PollQueueDurable. Never run a callback directly from transport input.
	if err := s.acceptNativeOffer(ctx, job, 0); err != nil {
		return nil, err
	}
	return json.Marshal(frame.Admission())
}

// ServeMeshD consumes one connection on the private transport.Service socket.
// The local daemon must be authenticated before trusting its peer assertion.
func (in OriginalIngress) ServeMeshD(ctx context.Context, conn *net.UnixConn) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	peer, err := hex.DecodeString(in.HubPeer)
	if err != nil || len(peer) != 32 || in.MaxFrameBytes <= 0 || in.AuthenticateMeshD == nil || in.AuthenticateMeshD(conn) != nil {
		return errOriginalCommandNotAdmitted
	}
	var env struct {
		Peer    string          `json:"peer"`
		Service string          `json:"service"`
		Body    transport.Frame `json:"body"`
	}
	raw, err := io.ReadAll(io.LimitReader(conn, in.MaxFrameBytes+1))
	if err != nil || int64(len(raw)) > in.MaxFrameBytes || json.Unmarshal(raw, &env) != nil ||
		env.Peer != in.HubPeer || (env.Service != "" && env.Service != transport.Service) {
		return errOriginalCommandNotAdmitted
	}
	if env.Body.Probe != "" {
		if len(env.Body.Probe) != 64 || len(env.Body.SealedOffer) != 0 || !in.Executor.OriginalCommandReady() || env.Body.Executor != in.Executor.identity.ServerID {
			return errOriginalCommandNotAdmitted
		}
		return json.NewEncoder(conn).Encode(env.Body.Probe)
	}
	reply, err := in.admit(ctx, env.Body)
	if err != nil {
		return err
	}
	_, err = conn.Write(reply)
	return err
}

// ServeHTTP requires direct verified mutual TLS. Forwarded identity headers
// and bearer tokens are not accepted on the original-command route.
func (in OriginalIngress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != transport.Path || r.URL.RawQuery != "" || in.MaxFrameBytes <= 0 ||
		r.TLS == nil || r.TLS.Version < tls.VersionTLS13 || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 ||
		in.HubCertificateSHA256 == [32]byte{} || sha256.Sum256(r.TLS.PeerCertificates[0].Raw) != in.HubCertificateSHA256 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var frame transport.Frame
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, in.MaxFrameBytes))
	if err != nil || json.Unmarshal(raw, &frame) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reply, err := in.admit(r.Context(), frame)
	if err != nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write(reply)
}
