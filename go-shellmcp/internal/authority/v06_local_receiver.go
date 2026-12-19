package authority

import (
	"encoding/json"
	"io"
	"net"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

const v06LocalServiceLimit = 128 << 10

// V06LocalCarry is decoded by an already selected receiver codec. The peer
// envelope is only transport metadata: the complete signed body owns rights.
type V06LocalCarry struct {
	Recipient string
	Version   uint64
	Digest    [32]byte
	Rights    originalenvelope.SignedRights
}

// V06LocalServiceAssociation is injected from private local bootstrap, not
// decoded from a MeshD message. CheckLocalUnix must authenticate the accepted
// socket against the selected local service peer before any message is read.
type V06LocalServiceAssociation struct {
	MeshPeer              string
	Subject               originalenvelope.PublicKey
	CheckLocalUnix        func(*net.UnixConn) bool
	DecodeCarry           func(json.RawMessage) (V06LocalCarry, error)
	DigestCanonicalRights func([]byte) [32]byte
}

// V06LocalRightsReceiver deliberately cannot bind a listener or pick a
// route. A future caller must provide an existing authenticated private
// service delivery; this API gives no authority to open one.
type V06LocalRightsReceiver struct {
	store *V06RightsStore
	check V06LocalServiceAssociation
}

func (s *V06RightsStore) BindV06LocalRightsReceiver(check V06LocalServiceAssociation) (*V06LocalRightsReceiver, error) {
	if s == nil || s.anchor.Executor == "" || check.MeshPeer == "" || check.Subject == (originalenvelope.PublicKey{}) ||
		check.CheckLocalUnix == nil || check.DecodeCarry == nil || check.DigestCanonicalRights == nil {
		return nil, ErrDenied
	}
	return &V06LocalRightsReceiver{store: s, check: check}, nil
}

// Receive checks the out-of-band Unix association first and then considers
// the authenticated peer reported by the selected MeshD. It does not send
// another request, acknowledge commands, or inspect command authority.
func (r *V06LocalRightsReceiver) Receive(conn *net.UnixConn) error {
	if r == nil || r.store == nil || conn == nil || !r.check.CheckLocalUnix(conn) {
		return ErrDenied
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return ErrDenied
	}
	body, err := io.ReadAll(io.LimitReader(conn, v06LocalServiceLimit+1))
	if err != nil || len(body) > v06LocalServiceLimit {
		return ErrDenied
	}
	var env struct {
		Peer   string          `json:"peer"`
		TaskID string          `json:"task_id"`
		Body   json.RawMessage `json:"body"`
	}
	if json.Unmarshal(body, &env) != nil || env.Peer != r.check.MeshPeer || env.TaskID == "" || len(env.Body) == 0 {
		return ErrDenied
	}
	carry, err := r.check.DecodeCarry(env.Body)
	if err != nil || carry.Recipient != r.store.anchor.Executor {
		return ErrDenied
	}
	return r.store.applyLocalCarry(r.check.Subject, carry.Recipient, &v06RightsCarry{Version: carry.Version, Digest: carry.Digest, Rights: carry.Rights}, r.check.DigestCanonicalRights)
}
