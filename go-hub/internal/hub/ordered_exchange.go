package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

const (
	orderedSyncKey = "ordered-sync-v2"
	// An unconfirmed change is offered again on this interval.
	orderedSyncRetry = 2 * time.Second
	// A settled pair still compares fingerprints this often, as a safety net.
	orderedSyncCheck = 30 * time.Second
	// MeshD refuses a reply over 128 KiB; a larger set travels in several.
	orderedReplyBudget = 96 << 10
	// A peer that answered before may have been rolled back to a release that
	// knows only record lists.
	orderedSyncForgive = 3
)

// orderedSyncNote says which records a member holds and up to which version of
// the addressed peer it has read. It names no record.
type orderedSyncNote struct {
	Fingerprint string `json:"fingerprint"`
	Pulled      string `json:"pulled,omitempty"`
}

// orderedPeerSync is what this Hub knows about one peer's replica.
type orderedPeerSync struct {
	speaks, legacy, behind, busy bool
	failures                     int
	roster                       uint64
	pulled                       string // the peer's fingerprint this Hub has read up to
	confirmed                    string // this Hub's fingerprint the peer has read up to
	checked                      time.Time
}

// due decides whether the pair needs an exchange now. A settled pair stays
// silent: both sides have read each other's current records.
func (p orderedPeerSync) due(local string, roster uint64, now time.Time) bool {
	return !p.busy && (p.legacy || p.behind || p.confirmed != local || p.roster != roster || now.Sub(p.checked) >= orderedSyncCheck)
}

// asksList reports whether the peer should be asked with the record list only
// older releases understand.
func (p orderedPeerSync) asksList(now time.Time) bool {
	return p.legacy && now.Sub(p.checked) < orderedSyncCheck
}

// heard applies the note a peer sent or answered with. It reports whether this
// Hub still has to read that peer's records.
func (p *orderedPeerSync) heard(local string, note orderedSyncNote) bool {
	if note.Fingerprint == local {
		p.pulled, p.confirmed = local, local
	} else if note.Pulled == local {
		p.confirmed = local
	}
	p.behind = note.Fingerprint != p.pulled
	return p.behind
}

type orderedSyncState struct {
	mu    sync.Mutex
	peers map[string]*orderedPeerSync
	wake  chan struct{}
}

func (o *orderedSyncState) with(peer string, use func(*orderedPeerSync)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.peers == nil {
		o.peers = map[string]*orderedPeerSync{}
	}
	if o.peers[peer] == nil {
		o.peers[peer] = &orderedPeerSync{}
	}
	use(o.peers[peer])
}

func (o *orderedSyncState) signal() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.wake == nil {
		o.wake = make(chan struct{}, 1)
	}
	return o.wake
}

func (o *orderedSyncState) kick() {
	o.signal()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// orderedSend delivers one control request to a peer and returns its answer.
type orderedSend func(ctx context.Context, peer string, body any) ([]byte, error)

func (o *orderedControl) sendMesh(ctx context.Context, peer string, body any) ([]byte, error) {
	return o.mesh.Send(ctx, meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: body})
}

func orderedHTTPSend(client *http.Client, endpoint string) orderedSend {
	return func(ctx context.Context, _ string, body any) ([]byte, error) {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("ordered peer HTTP %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	}
}

// exchangeOrdered runs one exchange with a peer: a fingerprint first, records
// only when the peer holds something this Hub has not read.
func (s *Server) exchangeOrdered(ctx context.Context, peer string, send orderedSend) error {
	o, now := s.ordered, time.Now()
	var known orderedPeerSync
	o.sync.with(peer, func(p *orderedPeerSync) {
		if serial := o.RosterState().Serial; p.roster != serial {
			p.roster, p.pulled = serial, "" // a new roster may accept records the last one refused
		}
		known = *p
	})
	if known.asksList(now) {
		return s.pullOrderedRecords(ctx, peer, send)
	}
	local := o.Fingerprint()
	raw, err := send(ctx, peer, map[string]orderedSyncNote{orderedSyncKey: {Fingerprint: local, Pulled: known.pulled}})
	var reply map[string]orderedSyncNote
	note, speaks := orderedSyncNote{}, false
	if err == nil && json.Unmarshal(raw, &reply) == nil {
		note, speaks = reply[orderedSyncKey]
	}
	if !speaks {
		failures := known.failures + 1
		o.sync.with(peer, func(p *orderedPeerSync) { p.failures = failures })
		if known.speaks && failures < orderedSyncForgive {
			return errors.Join(errors.New("ordered peer did not answer"), err)
		}
		if err := s.pullOrderedRecords(ctx, peer, send); err != nil {
			return err
		}
		o.sync.with(peer, func(p *orderedPeerSync) { p.speaks, p.legacy, p.failures, p.checked = false, true, 0, now })
		return nil
	}
	behind := false
	o.sync.with(peer, func(p *orderedPeerSync) {
		p.speaks, p.legacy, p.failures, p.checked = true, false, 0, now
		behind = p.heard(local, note)
	})
	if !behind {
		return nil
	}
	if err := s.pullOrderedRecords(ctx, peer, send); err != nil {
		return err
	}
	o.sync.with(peer, func(p *orderedPeerSync) { p.pulled, p.behind = note.Fingerprint, false })
	o.sync.kick() // tell the peer how far this Hub has read
	return nil
}

// pullOrderedRecords names every shared version this Hub holds and merges the
// newer ones, reply after reply. A record this Hub refuses is named as well, so
// it neither returns nor keeps the records behind it out of the next reply.
func (s *Server) pullOrderedRecords(ctx context.Context, peer string, send orderedSend) error {
	var received []quorum.Digest
	for {
		raw, err := send(ctx, peer, append(s.ordered.KnownDigests(), received...))
		if err != nil {
			return err
		}
		var exchange orderedExchange
		if err := json.Unmarshal(raw, &exchange); err != nil {
			return err
		}
		if len(exchange.Records) == 0 {
			return nil
		}
		if err := s.mergeRosterRecords(ctx, peer, exchange.Records); err != nil {
			return err
		}
		if !exchange.More {
			return nil
		}
		for _, r := range exchange.Records {
			received = append(received, quorum.Digest{NodeID: r.NodeID, Namespace: r.Namespace, Key: r.Key, HLC: r.HLC})
		}
	}
}

func decodeOrderedNote(raw []byte) (orderedSyncNote, bool) {
	var body map[string]json.RawMessage
	var note orderedSyncNote
	if json.Unmarshal(raw, &body) != nil || body[orderedSyncKey] == nil || json.Unmarshal(body[orderedSyncKey], &note) != nil {
		return note, false
	}
	return note, note.Fingerprint != ""
}

// answerOrderedNote is the peer side of the fingerprint comparison. Learning
// that the sender holds something new schedules this Hub's own read.
func (s *Server) answerOrderedNote(peer string, note orderedSyncNote) map[string]orderedSyncNote {
	local := s.ordered.Fingerprint()
	reply := orderedSyncNote{Fingerprint: local}
	behind := false
	s.ordered.sync.with(peer, func(p *orderedPeerSync) {
		p.speaks, p.legacy = true, false
		behind = p.heard(local, note)
		reply.Pulled = p.pulled
	})
	if behind {
		s.ordered.sync.kick()
	}
	return map[string]orderedSyncNote{orderedSyncKey: reply}
}

// newerOrderedRecords answers a record list within one reply's budget.
func (s *Server) newerOrderedRecords(ctx context.Context, have []quorum.Digest) (orderedExchange, error) {
	advertised, _ := s.ordered.Digests(ctx)
	records, err := s.ordered.Pull(ctx, quorum.MissingDigests(have, advertised))
	if err != nil {
		return orderedExchange{}, err
	}
	return boundedExchange(records, orderedReplyBudget), nil
}

func boundedExchange(records []quorum.ControlRecord, budget int) orderedExchange {
	size := 0
	for i, r := range records {
		size += len(orderedJSON(r)) + 1
		if i > 0 && size > budget {
			return orderedExchange{Records: records[:i], More: true}
		}
	}
	return orderedExchange{Records: records}
}

// followOrderedRecords is the single record exchange of this Hub. It speaks
// when records changed here, when a peer announces a change, and otherwise
// only to compare fingerprints.
func (s *Server) followOrderedRecords(ctx context.Context, peers func(context.Context) map[string]orderedSend) {
	ticker := time.NewTicker(orderedSyncRetry)
	defer ticker.Stop()
	wake := s.ordered.sync.signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case <-ticker.C:
		case <-wake:
		case <-s.ordered.Changed():
		}
		local, roster := s.ordered.Fingerprint(), s.ordered.RosterState().Serial
		for peer, send := range peers(ctx) {
			start := false
			s.ordered.sync.with(peer, func(p *orderedPeerSync) {
				if start = p.due(local, roster, time.Now()); start {
					p.busy = true
				}
			})
			if !start {
				continue
			}
			go func() {
				defer s.ordered.sync.with(peer, func(p *orderedPeerSync) { p.busy = false })
				if s.ordered.mesh != nil && !s.ordered.currentPeer(ctx, peer) {
					return
				}
				_ = s.exchangeOrdered(ctx, peer, send)
			}()
		}
	}
}

// meshPeers names the members the record exchange addresses through MeshD.
func (o *orderedControl) meshPeers(ctx context.Context) map[string]orderedSend {
	peers := map[string]orderedSend{}
	if members := o.RosterState().Members; members != nil {
		for id := range members {
			if id != o.id {
				peers[id] = o.sendMesh
			}
		}
		return peers
	}
	var ids []string
	if raw, err := o.mesh.Peers(ctx); err == nil && raw != nil {
		_ = json.Unmarshal(raw["peers"], &ids)
	}
	for _, id := range ids {
		if id != o.id {
			peers[id] = o.sendMesh
		}
	}
	return peers
}
