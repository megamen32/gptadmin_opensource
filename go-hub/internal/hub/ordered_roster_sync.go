package hub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

const rosterPullKey = "ordered-roster-v2"

// Poll at the ordinary status refresh cadence until the renewal window.
// Short-lived rosters and readers that missed a revision need faster retries.
func rosterPollInterval(r verifiedRoster, self string, now int64) time.Duration {
	if r.state(self, now).Limited || r.renewalDue(self, now) {
		return time.Second
	}
	window := min(uint64(r.Expires-r.Issued), r.MaxStaleness)
	seconds := min(uint64(orderedStatusRefresh/time.Second), max(1, window/4))
	return time.Duration(seconds) * time.Second
}

// The transport authenticates the caller (MeshD node key or private peer
// certificate). A recovering reader need not appear in the live election.
// This path returns no records, votes, grants, pins or signing material.
func (o *orderedControl) rosterReply(peer string, serial uint64) ([]byte, bool) {
	if o.signedRoster == nil || peer == "" || peer == o.id {
		return nil, false
	}
	r, err := o.signedRoster()
	if err != nil || r.Serial == 0 || !r.members[peer] || !r.members[o.id] {
		return nil, false
	}
	if serial >= r.Serial {
		return nil, true
	}
	return r.envelope, true
}

func (o *orderedControl) answerRosterPull(w io.Writer, peer string, body json.RawMessage) bool {
	var query struct {
		Serial *uint64 `json:"ordered-roster-v2"`
	}
	if len(body) == 0 || body[0] != '{' || json.Unmarshal(body, &query) != nil || query.Serial == nil {
		return false
	}
	data, ok := o.rosterReply(peer, *query.Serial)
	if ok && len(data) != 0 {
		_, _ = w.Write(data)
	} else {
		_, _ = io.WriteString(w, "null")
	}
	return true
}

func (o *orderedControl) serveRosterHTTPS(w http.ResponseWriter, peer, raw string) {
	serial, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data, ok := o.rosterReply(peer, serial)
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case !ok:
		w.WriteHeader(http.StatusForbidden)
	case len(data) == 0:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

func (o *orderedControl) receiveRoster(ctx context.Context, peer string, data []byte) {
	// MeshD and Rust's cache accept a flattened envelope. Reject extra
	// outer fields before they can become local evidence in either store.
	var envelope map[string]json.RawMessage
	if json.Unmarshal(data, &envelope) != nil || len(envelope) != 2 || envelope["signature"] == nil {
		return
	}
	var hint struct {
		Serial uint64 `json:"serial"`
	}
	if json.Unmarshal(envelope["roster"], &hint) != nil || hint.Serial == 0 {
		return
	}
	current, err := o.signedRoster()
	if err != nil || hint.Serial <= current.Serial || !current.members[peer] || !current.members[o.id] {
		return
	}
	f := o.rosterFiles
	next, err := f.verify(ctx, data)
	if err != nil || next.Serial <= current.Serial || next.advances(current) != nil || !next.members[peer] || next.Issued > time.Now().Unix() {
		return
	}
	// Recheck the local envelope and both rollback floors under the same
	// publication lock. A concurrent revocation must fence an in-flight pull.
	orderedRosterMu.Lock()
	defer orderedRosterMu.Unlock()
	_ = withStateFileLock(f.Path, func() error {
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			return err
		}
		base, err := f.verify(ctx, raw)
		if err != nil || base.Serial >= next.Serial || !base.members[peer] || !base.members[o.id] {
			return err
		}
		_, err = f.acceptLocked(ctx, next.envelope, true, "")
		return err
	})
}

// Keep recovery independent of the record loop: an offline peer must not
// consume the freshness window of every reachable peer behind it.
func (s *Server) followRosterMesh(ctx context.Context) {
	o := s.ordered
	busy := make(map[string]bool)
	done := make(chan string)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tick := time.NewTimer(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case peer := <-done:
			delete(busy, peer)
		case <-tick.C:
			r, err := o.signedRoster()
			tick.Reset(rosterPollInterval(r, o.id, time.Now().Unix()))
			if err != nil || !r.members[o.id] {
				continue
			}
			for peer := range r.members {
				if peer == o.id || busy[peer] {
					continue
				}
				busy[peer] = true
				go func() {
					attempt, stop := context.WithTimeout(ctx, 2*orderedWitnessTimeout)
					data, err := o.mesh.Send(attempt, meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: map[string]uint64{rosterPullKey: r.Serial}})
					if err == nil && len(data) > 4 {
						o.receiveRoster(attempt, peer, data)
					}
					stop()
					select {
					case done <- peer:
					case <-ctx.Done():
					}
				}()
			}
		}
	}
}

func (s *Server) followRosterHTTPS(ctx context.Context, client *http.Client, peer, endpoint string) {
	tick := time.NewTimer(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case <-tick.C:
		}
		o := s.ordered
		r, err := o.signedRoster()
		tick.Reset(rosterPollInterval(r, o.id, time.Now().Unix()))
		if err != nil || !r.members[o.id] || !r.members[peer] {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+rosterPullKey+"="+strconv.FormatUint(r.Serial, 10), nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK && len(data) <= 16<<20 {
			o.receiveRoster(ctx, peer, data)
		}
	}
}
