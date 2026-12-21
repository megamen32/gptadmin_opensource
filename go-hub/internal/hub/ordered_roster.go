package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"github.com/pelletier/go-toml/v2"
)

// Only the verifier's stdout is decoded into this type. The invitation's
// domain_pubkey is not a trust anchor, even during the first join.
type verifiedRoster struct {
	Format       string            `json:"format"`
	Domain       string            `json:"domain_id"`
	Serial       uint64            `json:"serial"`
	Version      uint64            `json:"version"`
	Issued       int64             `json:"issued_at"`
	Expires      int64             `json:"expires_at"`
	MaxStaleness uint64            `json:"max_staleness"`
	Revoked      []string          `json:"revoked_nodes"`
	Successor    string            `json:"successor_root_pk"`
	Bridge       string            `json:"successor_sig"`
	Nodes        []json.RawMessage `json:"nodes"`
	members      map[string]bool
	payload      []byte
	envelope     []byte
}

func decodeVerifiedRoster(raw []byte) (verifiedRoster, error) {
	var r verifiedRoster
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, err
	}
	r.payload = bytes.TrimSpace(raw)
	if r.Domain == "" {
		return r, errors.New("missing signed roster domain")
	}
	legacy := (r.Format == "" || r.Format == "mesh-roster/1") && r.Version > 0 && r.Serial == 0
	if !legacy && (r.Format != "mesh-roster/2" || r.Serial == 0 || r.Version != 0 || r.Issued < 0 || r.Expires <= r.Issued || r.MaxStaleness == 0 || r.Revoked == nil || (r.Successor == "") != (r.Bridge == "")) {
		return r, errors.New("invalid roster; upgrade mesh-roster to mesh-roster/2")
	}
	r.members = make(map[string]bool, len(r.Nodes))
	for _, row := range r.Nodes {
		var node struct {
			ID string `json:"node_id"`
		}
		if json.Unmarshal(row, &node) != nil || node.ID == "" || r.members[node.ID] {
			return r, errors.New("invalid signed roster member")
		}
		r.members[node.ID] = true
	}
	for _, id := range r.Revoked {
		if r.members[id] {
			return r, errors.New("revoked roster member")
		}
	}
	return r, nil
}

func (r verifiedRoster) advances(old verifiedRoster) error {
	if r.Serial == 0 {
		return errors.New("upgrade required: install a signed mesh-roster/2 roster")
	}
	if old.Domain == "" {
		return nil
	}
	if r.Domain != old.Domain || r.Serial < old.Serial || r.Serial <= old.Version || r.Issued < old.Issued || (r.Serial == old.Serial && !bytes.Equal(r.payload, old.payload)) {
		return errors.New("roster domain, serial or issue time conflict")
	}
	if old.Successor != "" && (old.Successor != r.Successor || old.Bridge != r.Bridge) {
		return errors.New("signed roster dropped or changed the trusted root bridge")
	}
	revoked := make(map[string]bool, len(r.Revoked))
	for _, id := range r.Revoked {
		revoked[id] = true
	}
	for _, id := range old.Revoked {
		if !revoked[id] {
			return errors.New("signed roster lost a revocation")
		}
	}
	return nil
}

func (r verifiedRoster) state(self string, now int64) quorum.RosterState {
	if r.Serial == 0 {
		return quorum.RosterState{Limited: true} // Legacy peers are recovery addresses only.
	}
	// The signed issuance is the last freshness proof. Neither a restart,
	// a local re-read nor a peer replay may extend it.
	limited := !r.members[self] || now < r.Issued || now >= r.Expires || uint64(now-r.Issued) >= r.MaxStaleness
	return quorum.RosterState{Serial: r.Serial, ConfirmedAt: r.Issued, ExpiresAt: r.Expires, Members: r.members, Limited: limited}
}

type rosterFiles struct {
	Pin   string `json:"domain_pubkey" toml:"domain_pubkey"`
	Path  string `json:"roster_file" toml:"roster_file"`
	Cache string `json:"roster_cache" toml:"roster_cache"`
	floor string
}

func orderedRosterFiles(cfg orderedConfig) (rosterFiles, error) {
	var files rosterFiles
	path := cfg.ObserverConfig
	if path == "" || cfg.MeshSocket == "" && cfg.NodeConfig != "" {
		path = cfg.NodeConfig
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return files, err
	}
	if json.Valid(raw) {
		err = json.Unmarshal(raw, &files)
	} else {
		err = toml.Unmarshal(raw, &files)
	}
	if err != nil || files.Pin == "" || files.Path == "" || files.Cache == "" {
		return files, errors.New("ordered observer needs a local domain_pubkey, roster_file and explicit roster_cache")
	}
	files.floor = filepath.Join(filepath.Dir(path), "roster.confirmed.json")
	if files.floor == files.Path || files.floor == files.Cache || files.Path == files.Cache {
		return files, errors.New("ordered roster, cache and confirmation files must be distinct")
	}
	return files, nil
}

// Run the native tool on exactly the supplied bytes, never a mutable peer path.
func (f rosterFiles) run(ctx context.Context, input []byte, command, flag, key string) ([]byte, error) {
	bin, err := meshExecutable("mesh-roster")
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(filepath.Dir(f.floor), ".roster-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(input)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, bin, command, file.Name(), flag, key).Output()
}

func (f rosterFiles) verify(ctx context.Context, envelope []byte) (verifiedRoster, error) {
	raw, err := f.run(ctx, envelope, "verify", "--pubkey", strings.TrimSpace(f.Pin))
	if err != nil {
		return verifiedRoster{}, fmt.Errorf("mesh-roster verification failed against the pinned root: %w", err)
	}
	r, err := decodeVerifiedRoster(raw)
	if err != nil {
		return r, err
	}
	// Only the signed fields travel. In particular, never relay local cache grants.
	var fields map[string]json.RawMessage
	if json.Unmarshal(envelope, &fields) != nil || fields["signature"] == nil {
		return r, errors.New("invalid roster envelope")
	}
	r.envelope = orderedJSON(map[string]json.RawMessage{"roster": r.payload, "signature": fields["signature"]})
	return r, nil
}

// Remember a signed envelope, not an editable serial or a locally chosen key.
// Include the daemon cache so a missed publication cannot roll us back.
func (f rosterFiles) previous(ctx context.Context) (verifiedRoster, error) {
	var old verifiedRoster
	for _, path := range []string{f.floor, f.Cache} {
		if path == "" || path == f.Path {
			continue
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return old, err
		}
		r, err := f.verify(ctx, data)
		if err != nil {
			return old, err
		}
		if old.Domain != "" && old.Domain != r.Domain {
			return old, errors.New("observer cache belongs to a different roster domain")
		}
		if r.Serial < old.Serial {
			if err := old.advances(r); err != nil {
				return old, err
			}
			continue
		}
		if r.Serial == 0 && r.Version <= old.Version {
			continue
		}
		if old.Domain != "" && r.Serial != 0 {
			if err := r.advances(old); err != nil {
				return old, err
			}
		}
		old = r
	}
	return old, nil
}

func (f rosterFiles) accept(ctx context.Context, data []byte, install bool, self string) (verifiedRoster, error) {
	var result verifiedRoster
	err := withStateFileLock(f.Path, func() error {
		var err error
		result, err = f.acceptLocked(ctx, data, install, self)
		return err
	})
	return result, err
}

func (f rosterFiles) acceptLocked(ctx context.Context, data []byte, install bool, self string) (verifiedRoster, error) {
	r, err := f.verify(ctx, data)
	if err != nil {
		return r, err
	}
	old, err := f.previous(ctx)
	if err != nil {
		return r, err
	}
	var legacy []byte
	if install {
		if self != "" && r.state(self, time.Now().Unix()).Limited {
			return r, errors.New("first join needs a fresh roster containing this node")
		}
		current, err := os.ReadFile(f.Path)
		if err == nil {
			prior, err := f.verify(ctx, current)
			if err != nil {
				return r, err
			}
			if self == "" && old.Serial > prior.Serial && old.Serial > r.Serial && r.Domain == old.Domain {
				if err := old.advances(prior); err != nil {
					return r, err
				}
				return f.acceptLocked(ctx, old.envelope, true, "")
			}
			// The installer retains the original invitation in the environment.
			// A later local publication must survive subsequent restarts.
			if self == "" && prior.Serial == 0 && r.Serial == 0 && prior.Domain == r.Domain && (prior.Version > r.Version || bytes.Equal(prior.payload, r.payload)) {
				return f.upgradeLegacyLocked(ctx, prior, old, time.Now().Unix())
			}
			if self == "" && prior.Domain == r.Domain && prior.Serial > r.Serial && prior.Serial > r.Version {
				return prior, prior.advances(old)
			}
			if err = r.advances(prior); err != nil {
				return r, err
			}
			if prior.Serial == r.Serial {
				install = false
			} else if prior.Serial == 0 {
				legacy = current
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return r, err
		}
	} else if current, err := os.ReadFile(f.Path); err != nil || !bytes.Equal(current, data) {
		return r, errors.New("ordered roster changed during verification")
	} else if r.Serial == 0 {
		return f.upgradeLegacyLocked(ctx, r, old, time.Now().Unix())
	} else if old.Serial > r.Serial {
		// Recover a committed floor after an interrupted inbox rename or a MeshD join.
		if err := old.advances(r); err != nil {
			return r, err
		}
		return f.acceptLocked(ctx, old.envelope, true, "")
	}
	if err = r.advances(old); err != nil {
		return r, err
	}
	// The previous updater cannot archive v1 before the first v2 startup.
	if legacy != nil {
		if err = writeSecretFileAtomic(f.Path+".v1", legacy); err != nil {
			return r, fmt.Errorf("preserve signed roster for rollback: %w", err)
		}
	}
	if floor, readErr := os.ReadFile(f.floor); readErr != nil || !bytes.Equal(floor, data) {
		if err = writeSecretFileAtomic(f.floor, data); err != nil {
			return r, err
		}
	}
	if install {
		err = writeSecretFileAtomic(f.Path, data)
	}
	return r, err
}

func (f rosterFiles) installInvitation(ctx context.Context, path, self string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var invitation struct {
		Envelope json.RawMessage `json:"envelope"`
	}
	if json.Unmarshal(raw, &invitation) != nil || len(invitation.Envelope) == 0 {
		return errors.New("invalid signed ordered invitation")
	}
	_, err = f.accept(ctx, invitation.Envelope, true, self)
	return err
}

// Preserve v1 priorities, roles, relays and domain policy. The publish command
// is for new candidate lists and would rebuild these fields from scratch.
func upgradedRoster(old verifiedRoster, now int64) ([]byte, error) {
	if old.Serial != 0 || old.Version == 0 || old.Version == ^uint64(0) {
		return nil, errors.New("invalid legacy roster version")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(old.payload, &fields); err != nil {
		return nil, err
	}
	delete(fields, "version")
	delete(fields, "issued_at_hlc")
	const ttl = 86400 // mesh-roster publish defaults, in seconds
	fields["format"] = orderedJSON("mesh-roster/2")
	fields["serial"] = orderedJSON(old.Version + 1)
	fields["issued_at"] = orderedJSON(now)
	fields["expires_at"] = orderedJSON(now + ttl)
	fields["max_staleness"] = orderedJSON(ttl)
	fields["revoked_nodes"] = json.RawMessage(`[]`)
	return json.Marshal(fields)
}

func (f rosterFiles) upgradeLegacyLocked(ctx context.Context, old, prior verifiedRoster, now int64) (verifiedRoster, error) {
	if prior.Serial != 0 {
		// A crash can leave the signed confirmation ahead of the inbox.
		if err := prior.advances(old); err != nil {
			return old, err
		}
		return f.acceptLocked(ctx, prior.envelope, true, "")
	}
	if prior.Domain != "" && (prior.Domain != old.Domain || prior.Version > old.Version || prior.Version == old.Version && !bytes.Equal(prior.payload, old.payload)) {
		return old, errors.New("legacy roster conflicts with verified cache; supply a newer signed mesh-roster/2 invitation")
	}
	payload, err := upgradedRoster(old, now)
	if err != nil {
		return old, err
	}
	key := filepath.Join(filepath.Dir(f.Path), "domain.key")
	if _, err := os.Stat(key); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return old, nil // An installed reader can fetch v2 from a signed v1 peer.
		}
		return old, fmt.Errorf("ordered reader needs a signed mesh-roster/2 invitation from its pinned domain: %w", err)
	}
	signed, err := f.run(ctx, payload, "sign", "--key", key)
	if err != nil {
		return old, fmt.Errorf("sign roster upgrade: %w", err)
	}
	// Verify against the independent pre-upgrade pin before either file changes.
	return f.acceptLocked(ctx, signed, true, "")
}

// Serialize publication and admission. The verifier runs only when an atomic
// roster replacement is observed, never for each access request.
var orderedRosterMu sync.Mutex

func bindOrderedRoster(ctx context.Context, control *orderedControl, cfg orderedConfig) error {
	invitation := strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_INVITATION"))
	if cfg.ObserverConfig == "" && cfg.NodeConfig == "" {
		if cfg.MeshSocket != "" || cfg.ServiceSocket != "" || cfg.StatusFile != "" || len(cfg.Peers) != 0 || invitation != "" {
			return errors.New("ordered peers require a pinned roster in the observer or node configuration")
		}
		return nil
	}
	f, err := orderedRosterFiles(cfg)
	if err != nil {
		return err
	}
	if invitation != "" {
		if err := f.installInvitation(ctx, invitation, ""); err != nil {
			return err
		}
	}
	var current verifiedRoster
	var seen, cached, confirmed os.FileInfo
	refresh := func() (verifiedRoster, error) {
		orderedRosterMu.Lock()
		defer orderedRosterMu.Unlock()
		info, err := os.Stat(f.Path)
		if err != nil {
			return verifiedRoster{}, err
		}
		cache, cacheErr := os.Stat(f.Cache)
		if cacheErr != nil && !errors.Is(cacheErr, os.ErrNotExist) {
			return verifiedRoster{}, cacheErr
		}
		floor, floorErr := os.Stat(f.floor)
		if floorErr != nil && !errors.Is(floorErr, os.ErrNotExist) {
			return verifiedRoster{}, floorErr
		}
		if !sameRosterFile(seen, info) || !sameRosterFile(cached, cache) || !sameRosterFile(confirmed, floor) {
			data, err := os.ReadFile(f.Path)
			if err != nil {
				return verifiedRoster{}, err
			}
			next, err := f.accept(ctx, data, false, "")
			if err != nil {
				return verifiedRoster{}, err
			}
			if current.Serial != 0 {
				if err := next.advances(current); err != nil {
					return verifiedRoster{}, err
				}
			}
			current, seen, cached, confirmed = next, info, cache, floor
		}
		return current, nil
	}
	if _, err := refresh(); err != nil {
		return err
	}
	control.rosterDomain = current.Domain
	control.rosterFiles, control.signedRoster = f, refresh
	control.BindRoster(func() quorum.RosterState {
		r, _ := refresh()
		return r.state(cfg.NodeID, time.Now().Unix())
	})
	return nil
}

func sameRosterFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}

func (o *orderedControl) rosterView(view meshRoleView) meshRoleView {
	r := o.RosterState()
	view.Limited = view.Limited || r.Limited
	if !r.Allows(o.id) {
		return meshRoleView{Limited: true}
	}
	for id := range view.Candidates {
		if !r.Allows(id) {
			delete(view.Candidates, id)
		}
	}
	for role, entry := range view.Roles {
		if view.Limited || !r.Allows(entry.Owner) {
			delete(view.Roles, role)
		}
	}
	return view
}

func (o *orderedControl) rosterHealth(detail map[string]any) {
	r := o.RosterState()
	if r.Serial != 0 || r.Limited {
		detail["roster_serial"] = r.Serial
		detail["roster_confirmed_at"] = r.ConfirmedAt
		detail["roster_expires_at"] = r.ExpiresAt
		detail["roster_limited"] = r.Limited || detail["roster_limited"] == true
	}
}

// Both the authenticated transport peer and each record's original author
// must remain members. A distribution hop does not rewrite the author's serial.
func (o *orderedControl) rosterPeer(peer string) bool {
	r := o.RosterState()
	return r.Allows(o.id) && r.Allows(peer)
}

func (s *Server) mergeRosterRecords(ctx context.Context, peer string, records []quorum.ControlRecord) error {
	r := s.ordered.RosterState()
	if !r.Allows(s.ordered.id) || !r.Allows(peer) {
		return errors.New("ordered exchange requires current roster members")
	}
	accepted := make([]quorum.ControlRecord, 0, len(records))
	for _, record := range records {
		if r.Accepts(record) {
			accepted = append(accepted, record)
		}
	}
	if len(accepted) == 0 {
		return nil
	}
	if err := s.ordered.Merge(ctx, accepted); err != nil {
		return err
	}
	return s.projectOrdered(accepted)
}
