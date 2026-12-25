package quorum

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// HLC is a Hybrid Logical Clock timestamp. Physical is Unix milliseconds and
// Logical orders events observed in the same millisecond.
type HLC struct {
	Physical int64  `json:"physical"`
	Logical  uint32 `json:"logical"`
}

func (h HLC) Compare(other HLC) int {
	if h.Physical < other.Physical {
		return -1
	}
	if h.Physical > other.Physical {
		return 1
	}
	if h.Logical < other.Logical {
		return -1
	}
	if h.Logical > other.Logical {
		return 1
	}
	return 0
}

type ControlRecord struct {
	RosterSerial uint64          `json:"roster_serial,omitempty"`
	Namespace    string          `json:"namespace"`
	Key          string          `json:"key"`
	HLC          HLC             `json:"hlc"`
	NodeID       string          `json:"node_id"`
	Value        json.RawMessage `json:"value,omitempty"`
	Deleted      bool            `json:"deleted,omitempty"`
	ExpiresAt    int64           `json:"expires_at,omitempty"`
}

func (r ControlRecord) identity() string { return r.Namespace + "\x00" + r.Key }

// ControlStore is the small control-plane contract shared by Raft and ordered
// mode. Task payloads and executor output deliberately do not use this store.
type ControlStore interface {
	ApplyBatch(context.Context, []Mutation) error
	UpdateOperation(context.Context, string, string, Operation) (OperationDecision, error)
	LocalOperation(string) (Operation, bool)
}

type Digest struct {
	NodeID    string `json:"node_id"`
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	HLC       HLC    `json:"hlc"`
}

type orderedImage struct {
	Clock   HLC                      `json:"clock"`
	Records map[string]ControlRecord `json:"records"`
}

// OrderedLwwStore is a local durable replica. Writes never wait for peers.
// Merge uses HLC and NodeID as a deterministic tie breaker, so partitions
// converge after any later anti-entropy exchange.
type OrderedLwwStore struct {
	roster  func() RosterState
	mu      sync.Mutex
	commit  func([]byte) error
	path    string
	nodeID  string
	clock   HLC
	records map[string]ControlRecord
	now     func() time.Time
	// passed remembers records a peer offered in an executor-local namespace,
	// so a peer that still advertises them is asked for each only once.
	passed   map[string]Digest
	revision uint64
	summary  struct {
		revision uint64
		value    string
	}
	changed chan struct{}
}

// executorLocal names records that only their own Hub and executor act on. The
// executor claims an operation key in its own journal before any effect, so a
// copy on another Hub decides nothing.
func executorLocal(namespace string) bool { return namespace == "idempotency" }

func withoutExpiredLocal(records map[string]ControlRecord, now int64) map[string]ControlRecord {
	kept := make(map[string]ControlRecord, len(records))
	for id, r := range records {
		if !executorLocal(r.Namespace) || r.ExpiresAt == 0 || r.ExpiresAt > now {
			kept[id] = r
		}
	}
	return kept
}

func OpenOrderedLwwStore(path, nodeID string) (*OrderedLwwStore, error) {
	if path == "" || nodeID == "" {
		return nil, errors.New("ordered store path and node id are required")
	}
	s := &OrderedLwwStore{path: path, nodeID: nodeID, records: map[string]ControlRecord{}, now: time.Now, passed: map[string]Digest{}, revision: 1, changed: make(chan struct{}, 1)}
	data, err := os.ReadFile(path)
	s.commit = orderedCommitter(path, data)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var image orderedImage
	if err := json.Unmarshal(data, &image); err != nil {
		return nil, fmt.Errorf("ordered store: decode: %w", err)
	}
	s.clock, s.records = image.Clock, withoutExpiredLocal(image.Records, s.now().UnixMilli())
	return s, nil
}

func (s *OrderedLwwStore) tick(observed HLC) HLC {
	now := s.now().UnixMilli()
	physical := now
	if s.clock.Physical > physical {
		physical = s.clock.Physical
	}
	logical := uint32(0)
	if physical == s.clock.Physical {
		logical = s.clock.Logical + 1
	}
	if observed.Physical > physical {
		physical, logical = observed.Physical, observed.Logical+1
	} else if observed.Physical == physical && observed.Logical >= logical {
		logical = observed.Logical + 1
	}
	s.clock = HLC{Physical: physical, Logical: logical}
	return s.clock
}

func newer(a, b ControlRecord) bool {
	c := a.HLC.Compare(b.HLC)
	return c > 0 || c == 0 && a.NodeID > b.NodeID
}

func (s *OrderedLwwStore) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(orderedImage{Clock: s.clock, Records: s.records})
	if err != nil {
		return err
	}
	return s.commit(data)
}

func writeOrderedImage(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ordered-store-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (s *OrderedLwwStore) Get(_ context.Context, namespace, key string) (ControlRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[namespace+"\x00"+key]
	if ok && r.ExpiresAt != 0 && r.ExpiresAt <= s.now().UnixMilli() {
		// Retain the winning timestamp so a delayed older value cannot resurrect.
		return ControlRecord{}, false, nil
	}
	return r, ok && !r.Deleted, nil
}

func (s *OrderedLwwStore) Put(_ context.Context, namespace, key string, value []byte, ttl time.Duration) (ControlRecord, error) {
	if namespace == "" || key == "" || len(value) == 0 || !json.Valid(value) {
		return ControlRecord{}, errors.New("ordered store: invalid record")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := ControlRecord{Namespace: namespace, Key: key, HLC: s.tick(HLC{}), NodeID: s.nodeID, Value: append([]byte(nil), value...)}
	if ttl > 0 {
		r.ExpiresAt = s.now().Add(ttl).UnixMilli()
	}
	return s.installLocalLocked(r)
}

// Seed imports a local snapshot without overwriting an existing ordered
// record. It is safe to repeat on every restart and lets a node with no local
// snapshot start empty and learn the state through anti-entropy.
func (s *OrderedLwwStore) Seed(_ context.Context, namespace, key string, value []byte, ttl time.Duration) error {
	if namespace == "" || key == "" || len(value) == 0 || !json.Valid(value) {
		return errors.New("ordered store: invalid seed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[namespace+"\x00"+key]; ok {
		return nil
	}
	record := ControlRecord{Namespace: namespace, Key: key, HLC: s.tick(HLC{}), NodeID: s.nodeID, Value: append([]byte(nil), value...)}
	if ttl > 0 {
		record.ExpiresAt = s.now().Add(ttl).UnixMilli()
	}
	if s.RosterState().Limited {
		return nil // A bootstrap snapshot cannot grant new rights in limited mode.
	}
	_, err := s.installLocalLocked(record)
	return err
}

// ReplaceCurrent updates only the observed revision, never a later merge or deletion.
func (s *OrderedLwwStore) ReplaceCurrent(expected ControlRecord, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[expected.identity()]
	if !ok || r.Deleted || r.HLC != expected.HLC || r.NodeID != expected.NodeID || !json.Valid(value) ||
		(r.ExpiresAt != 0 && r.ExpiresAt <= s.now().UnixMilli()) {
		return errors.New("ordered store: invalid or obsolete replacement")
	}
	r.HLC, r.NodeID, r.Value = s.tick(HLC{}), s.nodeID, append([]byte(nil), value...)
	_, err := s.installLocalLocked(r)
	return err
}

func (s *OrderedLwwStore) Delete(_ context.Context, namespace, key string) (ControlRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := ControlRecord{Namespace: namespace, Key: key, HLC: s.tick(HLC{}), NodeID: s.nodeID, Deleted: true}
	return s.installLocalLocked(r)
}

// Digests lists the records this replica shares with its peers.
func (s *OrderedLwwStore) Digests(_ context.Context) ([]Digest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.digestsLocked(), nil
}

// KnownDigests is what a pull request names: the shared records plus the
// executor-local ones an older peer already offered and this replica passed on.
func (s *OrderedLwwStore) KnownDigests() []Digest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.digestsLocked()
	for _, d := range s.passed {
		out = append(out, d)
	}
	return out
}

// Fingerprint is equal on two replicas exactly when they share the same
// records at the same versions.
func (s *OrderedLwwStore) Fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.summary.revision != s.revision {
		data, _ := json.Marshal(s.digestsLocked())
		s.summary.revision, s.summary.value = s.revision, fmt.Sprintf("%x", sha256.Sum256(data))
	}
	return s.summary.value
}

// Changed signals after shared records changed; bursts collapse into one signal.
func (s *OrderedLwwStore) Changed() <-chan struct{} { return s.changed }

// Settle returns once no write holds the store. A write keeps every reader
// waiting until its record is on disk.
func (s *OrderedLwwStore) Settle() {
	s.mu.Lock()
	defer s.mu.Unlock()
}

func (s *OrderedLwwStore) digestsLocked() []Digest {
	out := make([]Digest, 0, len(s.records))
	for _, r := range s.records {
		if !executorLocal(r.Namespace) {
			out = append(out, Digest{r.NodeID, r.Namespace, r.Key, r.HLC})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (s *OrderedLwwStore) Pull(_ context.Context, digests []Digest) ([]ControlRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ControlRecord, 0, len(digests))
	for _, d := range digests {
		if r, ok := s.records[d.Namespace+"\x00"+d.Key]; ok && !executorLocal(r.Namespace) && (r.HLC.Compare(d.HLC) > 0 || r.HLC == d.HLC && r.NodeID > d.NodeID) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *OrderedLwwStore) Merge(_ context.Context, records []ControlRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	roster := s.RosterState()
	winners := make([]ControlRecord, 0, len(records))
	for _, r := range records {
		if !roster.Accepts(r) {
			continue // Old rights must not advance the clock or block unrelated current rows.
		}
		if r.Namespace == "" || r.Key == "" || r.NodeID == "" || (!r.Deleted && !json.Valid(r.Value)) {
			return errors.New("invalid ordered record")
		}
		if executorLocal(r.Namespace) {
			s.passed[r.identity()] = Digest{r.NodeID, r.Namespace, r.Key, r.HLC}
			continue
		}
		if old, ok := s.records[r.identity()]; !ok || newer(r, old) {
			s.tick(r.HLC)
			winners = append(winners, r)
		}
	}
	if len(winners) == 0 {
		return nil
	}
	return s.installLocked(winners)
}

// AntiEntropy exchanges only digests first, then pulls records newer than the
// local copy in both directions. A peer may be unreachable without blocking
// local writes or reads.
func AntiEntropy(ctx context.Context, local, peer *OrderedLwwStore) error {
	ld, err := local.Digests(ctx)
	if err != nil {
		return err
	}
	pd, err := peer.Digests(ctx)
	if err != nil {
		return err
	}
	requestPeer := MissingDigests(ld, pd)
	requestLocal := MissingDigests(pd, ld)
	fromPeer, err := peer.Pull(ctx, requestPeer)
	if err != nil {
		return err
	}
	fromLocal, err := local.Pull(ctx, requestLocal)
	if err != nil {
		return err
	}
	if err = local.Merge(ctx, fromPeer); err != nil {
		return err
	}
	return peer.Merge(ctx, fromLocal)
}

func MissingDigests(have, advertised []Digest) []Digest {
	known := make(map[string]Digest, len(have))
	for _, d := range have {
		known[d.Namespace+"\x00"+d.Key] = d
	}
	request := make([]Digest, 0, len(advertised))
	for _, d := range advertised {
		if old, ok := known[d.Namespace+"\x00"+d.Key]; !ok {
			// A zero timestamp asks the peer for a key absent locally.
			request = append(request, Digest{Namespace: d.Namespace, Key: d.Key})
		} else if d.HLC.Compare(old.HLC) > 0 || d.HLC == old.HLC && d.NodeID > old.NodeID {
			request = append(request, old)
		}
	}
	return request
}

var _ ControlStore = (*Node)(nil)
var _ ControlStore = (*OrderedLwwStore)(nil)

func (s *OrderedLwwStore) LocalOperation(key string) (Operation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localOperation(key)
}
func (s *OrderedLwwStore) localOperation(key string) (Operation, bool) {
	r, ok := s.records["idempotency\x00"+key]
	var op Operation
	if !ok || r.Deleted || r.ExpiresAt <= s.now().UnixMilli() {
		return op, false
	}
	err := json.Unmarshal(r.Value, &op)
	return op, err == nil
}

func (s *OrderedLwwStore) UpdateOperation(_ context.Context, action, key string, op Operation) (OperationDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cmd := operationCommand{Action: action, Key: key, Operation: op, Now: s.now().Unix()}
	if !cmd.valid() || op.Owner != s.nodeID {
		return OperationDecision{}, ErrOperationOwner
	}
	fsm := stateMachine{operations: map[string]Operation{}}
	if old, ok := s.localOperation(key); ok {
		fsm.operations[key] = old
	}
	result := fsm.applyOperation(cmd)
	if result.err != nil || (action == "claim" && !result.operation.Created) {
		return result.operation, result.err
	}
	rec := ControlRecord{Namespace: "idempotency", Key: key, HLC: s.tick(HLC{}), NodeID: s.nodeID, Deleted: action == "release", ExpiresAt: s.now().Add(OperationRetention).UnixMilli()}
	if !rec.Deleted {
		rec.Value, _ = json.Marshal(result.operation.Operation)
	}
	return result.operation, s.installLocked([]ControlRecord{rec})
}

func (s *OrderedLwwStore) Records(domain string) []ControlRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []ControlRecord
	for _, r := range s.records {
		if r.Namespace == domain {
			r.Value = append(json.RawMessage(nil), r.Value...)
			result = append(result, r)
		}
	}
	return result
}

func (s *OrderedLwwStore) ApplyBatch(ctx context.Context, mutations []Mutation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	records := make([]ControlRecord, 0, len(mutations))
	roster := s.RosterState()
	if roster.Limited || !roster.Allows(s.nodeID) {
		return ErrRosterLimited
	}
	for _, m := range mutations {
		records = append(records, ControlRecord{RosterSerial: roster.Serial, Namespace: m.Namespace, Key: m.Key, HLC: s.tick(HLC{}), NodeID: s.nodeID, Value: m.Record.Value, Deleted: m.Record.Deleted})
	}
	return s.installLocked(records)
}

func (s *OrderedLwwStore) installLocked(records []ControlRecord) error {
	before := s.records
	s.records = withoutExpiredLocal(before, s.now().UnixMilli())
	shared := false
	for _, r := range records {
		if old, ok := s.records[r.identity()]; !ok || newer(r, old) {
			s.records[r.identity()] = r
			shared = shared || !executorLocal(r.Namespace)
		}
	}
	if err := s.persistLocked(); err != nil {
		s.records = before
		return err
	}
	if shared {
		s.revision++
		select {
		case s.changed <- struct{}{}:
		default:
		}
	}
	return nil
}
