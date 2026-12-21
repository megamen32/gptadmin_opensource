package mesh

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"

	"github.com/cloudflare/circl/hpke"
	"github.com/cloudflare/circl/kem"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
)

// DirectKeys are dedicated P-256 keys provisioned outside MeshD. On a caller
// PeerPublic pins the receiver; on a receiver it pins the authorized caller.
type DirectKeys struct {
	LocalPrivate *ecdh.PrivateKey
	PeerPublic   *ecdh.PublicKey
}

// GrantPrivateDirect replaces the peer/service grant with HPKE-only access
// through ServePairedRequest. Plain duplex streams cannot use this grant.
func (n *Node) GrantPrivateDirect(ctx context.Context, peer, service string, grant DirectGrant, keys DirectKeys) error {
	_, self, err := identity(ctx, n.socket)
	if err != nil {
		return err
	}
	route, err := newPrivateRoute(peer, self, service, keys)
	if err != nil {
		return err
	}
	return n.grantDirect(peer, service, grant, route)
}

// PrivateStdio uses the paired identities and a separately pinned receiver.
func (c Connection) PrivateStdio(ctx context.Context, keys DirectKeys, input io.Reader, output io.Writer) error {
	route, err := newPrivateRoute(c.inv.Guest, c.inv.Host, c.service, keys)
	if err != nil {
		return err
	}
	return stdio(ctx, c.socket, c.inv.Host, c.service, input, output, route)
}

// PrivateStdio sends only authenticated HPKE messages, including notifications.
func PrivateStdio(ctx context.Context, socket, peer, service string, keys DirectKeys, input io.Reader, output io.Writer) error {
	_, self, err := identity(ctx, socket)
	if err != nil {
		return err
	}
	route, err := newPrivateRoute(self, peer, service, keys)
	if err != nil {
		return err
	}
	return stdio(ctx, socket, peer, service, input, output, route)
}

// A JSON base64 string containing the P-256 encapsulation and AEAD ciphertext.
const privateWireBytes = 2 + 4*((connectstdio.MeshFrameBytes+65+16+2)/3)

const directKEM = hpke.KEM_P256_HKDF_SHA256

var directSuite = hpke.NewSuite(directKEM, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES256GCM)

type privateRoute struct {
	caller, receiver, service string
	local                     kem.PrivateKey
	peer                      kem.PublicKey
}

func newPrivateRoute(caller, receiver, service string, keys DirectKeys) (*privateRoute, error) {
	if !peerID.MatchString(caller) || !peerID.MatchString(receiver) || caller == receiver ||
		!servicePath.MatchString("local/"+service) || service == "bezhands-pair" ||
		keys.LocalPrivate == nil || keys.PeerPublic == nil || keys.LocalPrivate.Curve() != ecdh.P256() ||
		keys.PeerPublic.Curve() != ecdh.P256() || keys.LocalPrivate.PublicKey().Equal(keys.PeerPublic) {
		return nil, ErrDirectDenied
	}
	local, err := directKEM.Scheme().UnmarshalBinaryPrivateKey(keys.LocalPrivate.Bytes())
	if err != nil {
		return nil, ErrDirectDenied
	}
	peer, err := directKEM.Scheme().UnmarshalBinaryPublicKey(keys.PeerPublic.Bytes())
	if err != nil {
		return nil, ErrDirectDenied
	}
	return &privateRoute{caller, receiver, service, local, peer}, nil
}

// A response also authenticates the exact encrypted request, even if a task
// ID is reused. All route components are validated to exclude NUL.
func (r *privateRoute) info(id string, request []byte) []byte {
	base := "bezhands/direct/hpke/v1\x00" + r.caller + "\x00" + r.receiver + "\x00" + r.service + "\x00" + id
	if request == nil {
		return []byte(base + "\x00request")
	}
	digest := sha256.Sum256(request)
	return append([]byte(base+"\x00response\x00"), digest[:]...)
}

func (r *privateRoute) seal(id string, request, payload []byte) ([]byte, error) {
	if !peerID.MatchString(id) || len(payload) > connectstdio.MeshFrameBytes {
		return nil, connectstdio.ErrInvalidFrame
	}
	sender, err := directSuite.NewSender(r.peer, r.info(id, request))
	if err != nil {
		return nil, err
	}
	enc, sealer, err := sender.SetupAuth(rand.Reader, r.local)
	if err != nil {
		return nil, err
	}
	ct, err := sealer.Seal(payload, nil)
	if err != nil {
		return nil, err
	}
	return append(enc, ct...), nil
}

func (r *privateRoute) open(id string, request, raw []byte) (json.RawMessage, []byte, error) {
	var wire []byte
	n := directKEM.Scheme().CiphertextSize()
	if !peerID.MatchString(id) || len(raw) > privateWireBytes || len(raw) == 0 || raw[0] != '"' ||
		json.Unmarshal(raw, &wire) != nil || len(wire) <= n {
		return nil, nil, ErrDirectDenied
	}
	receiver, err := directSuite.NewReceiver(r.local, r.info(id, request))
	if err != nil {
		return nil, nil, ErrDirectDenied
	}
	opener, err := receiver.SetupAuth(wire[:n], r.peer)
	if err != nil {
		return nil, nil, ErrDirectDenied
	}
	payload, err := opener.Open(wire[n:], nil)
	if err != nil || len(payload) > connectstdio.MeshFrameBytes || !json.Valid(payload) {
		return nil, nil, ErrDirectDenied
	}
	return payload, wire, nil
}
