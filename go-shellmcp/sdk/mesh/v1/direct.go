package mesh

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/connectstdio"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

type DirectGrant = connectstdio.Grant

var ErrDirectDenied = connectstdio.ErrDenied

type directKey struct{ peer, service string }

type installation struct {
	key     directKey
	grant   DirectGrant
	private *privateRoute
	scope   string
	ctx     context.Context
	cancel  context.CancelFunc
}

type directAccess struct {
	mu     sync.Mutex
	roots  []string
	grants map[directKey]*installation
}

func (a *directAccess) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, inst := range a.grants {
		inst.cancel()
	}
	a.grants = nil
}

// ValidateDirect checks a host decision before it is committed to durable storage.
func (n *Node) ValidateDirect(peer, service string, grant DirectGrant) error {
	_, err := n.bindDirect(peer, service, grant)
	return err
}

// BindDirect returns the host decision to persist, including the exact managed
// definition revision. Generation is process-local and rebound on restart.
func (n *Node) BindDirect(peer, service string, grant DirectGrant) (DirectGrant, error) {
	bound, err := n.bindDirect(peer, service, grant)
	if err != nil {
		return DirectGrant{}, err
	}
	// A new approval must not inherit the previous installation's receipts.
	bound.ApprovalID, err = meshRequestID()
	return bound, err
}

func (n *Node) bindDirect(peer, service string, grant DirectGrant) (DirectGrant, error) {
	grant = grant.Snapshot()
	if !peerID.MatchString(peer) || !servicePath.MatchString("local/"+service) || service == "bezhands-pair" {
		return DirectGrant{}, ErrDirectDenied
	}
	if err := grant.Validate(n.access.roots); err != nil {
		return DirectGrant{}, err
	}
	if grant.ManagedRef != "" {
		return n.executor.BindPairedChild(grant)
	}
	for _, roots := range [][]string{grant.ReadRoots, grant.WriteRoots} {
		for _, path := range roots {
			policy := fsacl.Policy{ReadRoots: &[]string{path}, RequireCanonicalRoots: true}
			root, _, err := policy.Open(path, false)
			if err != nil {
				return DirectGrant{}, err
			}
			root.Close()
		}
	}
	return grant, nil
}

// GrantDirect is an explicit host decision for an authenticated guest ID and
// one local MeshD service name (not the guest's local node/service alias).
// Replacing a grant revokes streams and transfer handles issued under it.
func (n *Node) GrantDirect(peer, service string, grant DirectGrant) error {
	return n.grantDirect(peer, service, grant, nil)
}

func (n *Node) grantDirect(peer, service string, grant DirectGrant, private *privateRoute) error {
	grant, err := n.bindDirect(peer, service, grant)
	if err != nil {
		return err
	}
	scope, err := meshRequestID()
	if err != nil {
		return err
	}
	a := n.access
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.grants == nil {
		return ErrDirectDenied
	}
	key := directKey{peer, service}
	if old := a.grants[key]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	if grant.ManagedRef != "" {
		// Scope cleanup can wait on upstream I/O; never hold the grants lock for it.
		context.AfterFunc(ctx, func() { n.executor.ClosePairedChild(grant.ManagedRef, scope) })
	}
	a.grants[key] = &installation{key: key, grant: grant, private: private, scope: scope, ctx: ctx, cancel: cancel}
	return nil
}

func (n *Node) RevokeDirect(peer, service string) {
	a := n.access
	a.mu.Lock()
	defer a.mu.Unlock()
	key := directKey{peer, service}
	if inst := a.grants[key]; inst != nil {
		delete(a.grants, key)
		inst.cancel()
	}
}

func (a *directAccess) lookup(peer, service string) *installation {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.grants[directKey{peer, service}]
}

// ServePairedStdio owns an already authenticated duplex stream. Peer and
// service must come from the trusted transport, never from downstream JSON.
func (n *Node) ServePairedStdio(ctx context.Context, peer, service string, stream io.ReadWriteCloser) error {
	closeStream := sync.OnceFunc(func() { stream.Close() })
	defer closeStream()
	inst := n.access.lookup(peer, service)
	if inst == nil || inst.private != nil {
		return ErrDirectDenied
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(inst.ctx, cancel)
	defer stop()
	interrupt := context.AfterFunc(ctx, closeStream)
	defer interrupt()
	enc := json.NewEncoder(stream)
	err := connectstdio.Pump(ctx, stream, connectstdio.Options{
		MaxFrameBytes: connectstdio.MeshFrameBytes, NewOperationID: meshRequestID,
		Send: func(ctx context.Context, f connectstdio.Frame) error {
			response, err := n.dispatch(ctx, inst, f.OperationID, f.Payload)
			if err != nil || response == nil {
				return err
			}
			return enc.Encode(response)
		},
	})
	if inst.ctx.Err() != nil {
		return ErrDirectDenied
	}
	return err
}

// ServePairedRequest handles one half-closed connection accepted on the
// private Unix socket registered exclusively for this service in MeshD.
// MeshD supplies the authenticated peer outside the untrusted body.
func (n *Node) ServePairedRequest(ctx context.Context, service string, conn *net.UnixConn) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	const limit = privateWireBytes + 4096
	data, err := io.ReadAll(io.LimitReader(conn, limit+1))
	if err != nil {
		return err
	}
	var env struct {
		Peer    string          `json:"peer"`
		Service string          `json:"service"`
		TaskID  string          `json:"task_id"`
		Body    json.RawMessage `json:"body"`
	}
	if len(data) > limit || json.Unmarshal(data, &env) != nil || (env.Service != "" && env.Service != service) {
		return connectstdio.ErrInvalidFrame
	}
	inst := n.access.lookup(env.Peer, service)
	if inst == nil {
		return ErrDirectDenied
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupt := context.AfterFunc(inst.ctx, func() {
		cancel()
		conn.Close()
	})
	defer interrupt()
	body := env.Body
	var sealed []byte
	if inst.private != nil {
		body, sealed, err = inst.private.open(env.TaskID, nil, body)
		if err != nil {
			return err
		}
	} else if len(data) > connectstdio.MeshFrameBytes+4096 {
		return connectstdio.ErrInvalidFrame
	}
	response, err := n.dispatch(ctx, inst, env.TaskID, body)
	if err != nil {
		return err
	}
	if inst.private != nil {
		payload, err := json.Marshal(response)
		if err != nil {
			return err
		}
		response, err = inst.private.seal(env.TaskID, sealed, payload)
		if err != nil {
			return err
		}
	}
	return json.NewEncoder(conn).Encode(response)
}

func (n *Node) dispatch(ctx context.Context, inst *installation, taskID string, raw json.RawMessage) (any, error) {
	if inst.ctx.Err() != nil {
		return nil, ErrDirectDenied
	}
	delivery := connectstdio.Delivery{Peer: inst.key.peer, Service: inst.key.service, TaskID: taskID, Revoked: inst.ctx.Done()}
	if inst.private != nil {
		pin, err := inst.private.peer.MarshalBinary()
		if err != nil {
			return nil, ErrDirectDenied
		}
		delivery.PeerKey = pin
	}
	response, err := n.executor.PairedMCP(ctx, inst.scope, inst.grant, raw, delivery)
	if inst.ctx.Err() != nil {
		return nil, ErrDirectDenied
	}
	return response, err
}
