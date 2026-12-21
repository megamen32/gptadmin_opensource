// Package transport delivers an existing durable Hub offer. It does not create
// operations, maintain a retry queue, or interpret delivery as execution.
package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

const Service = "bezhands-original-v1"
const Path = "/v1/operations/original"

var (
	ErrRoute   = errors.New("invalid original operation route or offer")
	ErrUnknown = errors.New("delivery uncertain: recover the existing receipt; do not resubmit")
)

// Route is provisioned for one executor. Peer is its iroh node ID; the
// certificate pin supplements normal HTTPS chain and host verification.
type Route struct {
	Executor, Socket, Peer  string
	ProbeTimeout            time.Duration
	HTTPSOrigin             string
	Roots                   *x509.CertPool
	ClientCertificate       tls.Certificate
	ServerCertificateSHA256 [32]byte
	Recipient               Recipient
}

// Frame keeps the entire authenticated Hub offer opaque across JSON relays,
// including output protection metadata and the exact signed original bytes.
type Frame struct {
	Executor    string `json:"executor"`
	SealedOffer []byte `json:"sealed_offer,omitempty"`
	Probe       string `json:"probe,omitempty"`
}

// Reject the legacy plaintext field even alongside a probe or sealed offer.
func (f *Frame) UnmarshalJSON(raw []byte) error {
	type wire Frame
	var decoded wire
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return ErrRoute
	}
	*f = Frame(decoded)
	return nil
}

// Admission is only a transport acknowledgment. The terminal receipt travels
// through the executor's existing protected outbox.
type Admission struct {
	AcceptedSHA256 string `json:"accepted_sha256"`
}

func (f Frame) Admission() Admission {
	digest := sha256.Sum256([]byte(f.Executor + "\x00" + string(f.SealedOffer)))
	return Admission{AcceptedSHA256: hex.EncodeToString(digest[:])}
}

func validOffer(raw []byte) bool {
	var q struct {
		ID          string `json:"id"`
		OperationID string `json:"operation_id"`
		Tool        string `json:"tool_name"`
		Durable     bool   `json:"durable_offer"`
		Original    []byte `json:"original_command"`
	}
	if json.Unmarshal(raw, &q) != nil || q.ID == "" || !q.Durable || q.Tool != operationwire.OriginalCommandTool ||
		len(q.Original) == 0 || !operationwire.OriginalCommandSizeAllowed(q.Original) {
		return false
	}
	_, ok := operationwire.Parse(q.OperationID)
	return ok
}

// Deliver takes the JSON of a leased native queue job. Call once per delivery;
// after either write boundary, even a lost reply is receipt-only recovery.
func (r Route) Deliver(ctx context.Context, offer []byte) error {
	peer, err := hex.DecodeString(r.Peer)
	if err != nil || len(peer) != 32 || hex.EncodeToString(peer) != r.Peer || r.Executor == "" ||
		!filepath.IsAbs(r.Socket) || r.ProbeTimeout <= 0 || !validOffer(offer) {
		return ErrRoute
	}
	frame, err := r.Recipient.seal(r.Executor, offer)
	if err != nil {
		return ErrRoute
	}
	ack := frame.Admission()
	mesh, err := meshcore.New(r.Socket)
	if err != nil {
		return ErrRoute
	}
	// A peer list can be stale. Exercise the actual service without sending
	// any effect-bearing data before deciding whether to use HTTPS.
	var nonce [32]byte
	rand.Read(nonce[:])
	challenge := hex.EncodeToString(nonce[:])
	probe, cancel := context.WithTimeout(ctx, r.ProbeTimeout)
	status, probeErr := mesh.Send(probe, meshcore.SendRequest{Peer: r.Peer, Service: Service, TaskID: challenge,
		Body: Frame{Executor: r.Executor, Probe: challenge}})
	cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if probeErr != nil {
		return r.deliverHTTPS(ctx, frame, ack)
	}
	var echo string
	if json.Unmarshal(status, &echo) != nil || echo != challenge {
		return ErrRoute
	}
	raw, err := mesh.Send(ctx, meshcore.SendRequest{Peer: r.Peer, Service: Service, TaskID: ack.AcceptedSHA256, Body: frame})
	var reply Admission
	if err != nil || json.Unmarshal(raw, &reply) != nil || reply != ack {
		return ErrUnknown
	}
	return nil
}

func (r Route) deliverHTTPS(ctx context.Context, frame Frame, ack Admission) error {
	u, err := url.Parse(r.HTTPSOrigin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.RawPath != "" ||
		len(r.ClientCertificate.Certificate) == 0 || r.ClientCertificate.PrivateKey == nil || r.ServerCertificateSHA256 == [32]byte{} {
		return ErrRoute
	}
	u.Path = Path
	body, err := json.Marshal(frame)
	if err != nil {
		return ErrRoute
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return ErrRoute
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	client := &http.Transport{DisableKeepAlives: true, DisableCompression: true, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: r.Roots, Certificates: []tls.Certificate{r.ClientCertificate},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || sha256.Sum256(cs.PeerCertificates[0].Raw) != r.ServerCertificateSHA256 {
				return ErrRoute
			}
			return nil
		},
	}}
	// One direct round trip: no redirects, proxy, or reusable connection retry.
	resp, err := client.RoundTrip(req)
	if err != nil {
		return ErrUnknown
	}
	defer resp.Body.Close()
	want, _ := json.Marshal(ack)
	got, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want)+1)))
	if err != nil || resp.StatusCode != http.StatusAccepted || !bytes.Equal(got, want) {
		return ErrUnknown
	}
	return nil
}
