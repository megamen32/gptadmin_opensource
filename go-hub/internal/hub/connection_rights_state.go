package hub

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

const (
	connectionRightsPath     = "/admin/api/nodes/connection-rights"
	connectionRightsFile     = "connection_rights.json"
	connectionRightsLimit    = 8 << 20
	connectionRightsInterval = 5 * time.Second
)

// connectionRightsState is the set this node currently vouches for or carries.
// Lock order: refresh, then Server.mu, then mu. Nothing takes Server.mu or a
// file lock while holding mu, so the queue may read a record under Server.mu.
type connectionRightsState struct {
	refresh sync.Mutex

	mu      sync.RWMutex
	bundle  connectionRightsBundle
	key     ed25519.PublicKey
	records connectionRecords
	encoded map[connectionrights.Subject]json.RawMessage
	updates []string
	tried   map[string]time.Time
	failure string
}

func (c *connectionRightsState) current() (connectionRightsBundle, connectionRecords) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bundle, c.records
}

// install replaces the whole set. Readers see either the old or the new one.
func (c *connectionRightsState) install(bundle connectionRightsBundle, key ed25519.PublicKey, records connectionRecords, now time.Time) {
	encoded := make(map[connectionrights.Subject]json.RawMessage, len(records))
	for subject, record := range records {
		if raw, err := connectionrights.Encode(record); err == nil {
			encoded[subject] = raw
		}
	}
	updates := connectionUpdates(records, now)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bundle, c.key, c.records, c.encoded, c.updates = bundle, key, records, encoded, updates
}

func (c *connectionRightsState) recordFor(subject connectionrights.Subject) json.RawMessage {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.encoded[subject]
}

func (c *connectionRightsState) revocations() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.updates
}

// recentlyTried remembers for a few seconds what a request already asked for.
func (c *connectionRightsState) recentlyTried(subject connectionrights.Subject, machines []string, now time.Time) bool {
	key := string(subject[:]) + strings.Join(machines, "\x00")
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.tried, func(_ string, at time.Time) bool { return now.Sub(at) >= connectionRightsInterval })
	if _, recent := c.tried[key]; recent {
		return true
	}
	if c.tried == nil {
		c.tried = map[string]time.Time{}
	}
	c.tried[key] = now
	return false
}

// report logs a lasting problem once instead of every few seconds.
func (c *connectionRightsState) report(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	c.mu.Lock()
	changed := c.failure != text
	c.failure = text
	c.mu.Unlock()
	if changed && text != "" {
		log.Printf("signed connection rights: %s", text)
	}
}

func (s *Server) connectionRightsFile() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.ConfigDir, connectionRightsFile)
}

// signsConnectionRights is true on the one node whose access state is the
// source: the elected leader, or a Hub that has no other nodes to follow.
func (s *Server) signsConnectionRights() bool {
	return s.cfg.OAuthClientSecret != "" && (!s.authContinuityEnabled() || s.effectiveAuthMode() == "writer")
}

// loadConnectionRights restores the last set, so that a node restarted while
// the leader is down keeps admitting live connections and refusing revoked ones.
func (s *Server) loadConnectionRights() {
	path := s.connectionRightsFile()
	if path == "" {
		return
	}
	raw, err := readConnectionRights(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.connectionRights.report(err)
		}
		return
	}
	var bundle connectionRightsBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		s.connectionRights.report(err)
		return
	}
	s.connectionRights.report(s.acceptConnectionRights(bundle, false))
}

func readConnectionRights(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, connectionRightsLimit+1))
	if err == nil && len(raw) > connectionRightsLimit {
		err = errors.New("the saved set exceeds its size limit")
	}
	return raw, err
}

// acceptConnectionRights merges a set received from the enrolled leader or read
// from this node's own disk. A changed key starts over: records of the former
// key can no longer be renewed by anyone.
func (s *Server) acceptConnectionRights(bundle connectionRightsBundle, persist bool) error {
	s.connectionRights.refresh.Lock()
	defer s.connectionRights.refresh.Unlock()
	key, err := connectionrights.DecodeKey(bundle.Key)
	if err != nil || bundle.Schema != 1 {
		return errors.New("the received set is malformed")
	}
	before, prior := s.connectionRights.current()
	if before.Key != bundle.Key {
		// A leader that was cut off may still sign with the former secret. Its
		// older set must not replace newer decisions.
		if before.Key != "" && bundle.Generation < before.Generation && bundle.Key != s.ownConnectionRightsKey() {
			return errors.New("ignored an older set signed with another key")
		}
		prior = nil
	}
	records, err := mergeConnectionRecords(prior, bundle.Records, key, s.now())
	if err != nil {
		return err
	}
	// The revision stays the leader's own, so that the next poll can say
	// "unchanged" even when this node remembers more than the leader does.
	kept := bundle.withRecords(records)
	kept.Revision = bundle.Revision
	if persist {
		if err := s.saveConnectionRights(kept); err != nil {
			return err
		}
	}
	s.connectionRights.install(kept, key, records, s.now())
	return nil
}

func (s *Server) saveConnectionRights(bundle connectionRightsBundle) error {
	if path := s.connectionRightsFile(); path != "" {
		return writeAccessStateJSON(path, bundle, connectionRightsLimit)
	}
	return nil
}

// refreshConnectionRights re-reads the access state and signs what changed.
// dry only reports whether some decision, not just its expiry, would change.
func (s *Server) refreshConnectionRights(dry bool) (bool, error) {
	if !s.signsConnectionRights() {
		return false, nil
	}
	signer, err := connectionrights.SigningKey(s.cfg.OAuthClientSecret)
	if err != nil {
		return false, err
	}
	s.connectionRights.refresh.Lock()
	defer s.connectionRights.refresh.Unlock()
	lifecycle := s.effectiveBearerSecurityProfile().EnforceTokenLifecycle
	s.mu.Lock()
	err = s.refreshAccessStateLocked()
	clients, tokens := cloneAccessRecords(s.oauthClients), cloneAccessRecords(s.managedMCP)
	profiles := cloneAccessProfiles(s.accessProfiles)
	generation := s.authState.Generation
	ttl := time.Duration(s.hubSettingIntLocked(connectionRightsTTLSetting)) * time.Hour
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	now := s.now()
	grants := connectionGrants(clients, tokens, profiles, s.resolveAccessProfileTargets, lifecycle, now)
	key := signer.Public().(ed25519.PublicKey)
	bundle := connectionRightsBundle{Key: connectionrights.EncodeKey(key), TokenKID: s.jwtKeyID(), Generation: generation,
		Issuers: s.acceptedPublicURLs(s.cfg.PublicOrigin),
		Resources: normalizePublicURLList(append([]string{s.cfg.MCPResource, s.cfg.PublicOrigin, s.cfg.NodePublicURL},
			s.cfg.LegacyPublicOrigins...))}
	before, prior := s.connectionRights.current()
	if before.Key != bundle.Key {
		prior = nil
	}
	records, partial := signConnectionGrants(signer, prior, grants, connectionRightsClock{generation: generation, now: now, ttl: ttl})
	if dry {
		return !maps.EqualFunc(prior, records, func(a, b connectionrights.Record) bool {
			return a.Record.Version == b.Record.Version || connectionrights.Revoked(a) == connectionrights.Revoked(b) && sameMachines(a, b)
		}), partial
	}
	if bundle = bundle.withRecords(records); bundle.Revision == before.Revision {
		return false, partial
	}
	// A revocation must survive a restart before anyone can rely on it.
	if err := s.saveConnectionRights(bundle); err != nil {
		return false, errors.Join(partial, err)
	}
	s.connectionRights.install(bundle, key, records, now)
	return true, partial
}

// updateConnectionRights is the maintenance entry. A changed decision first
// moves the authority generation, so that a former leader cut off from this one
// cannot outrank it later. The caller must not hold the generation gate.
func (s *Server) updateConnectionRights() {
	changes, err := s.refreshConnectionRights(true)
	if changes && s.authContinuityEnabled() {
		if _, bumpErr := s.currentWriterControlBundle(); bumpErr != nil {
			s.connectionRights.report(bumpErr)
			return
		}
	}
	_, signErr := s.refreshConnectionRights(false)
	if signErr == nil {
		signErr = err
	}
	s.connectionRights.report(signErr)
}

func (s *Server) connectionRightsLoop() {
	defer s.membershipDone.Done()
	ticker := time.NewTicker(connectionRightsInterval)
	defer ticker.Stop()
	for {
		s.updateConnectionRights()
		select {
		case <-s.membershipStop:
			return
		case <-ticker.C:
		}
	}
}

// nodeConnectionRightsHTTP serves the signed set to enrolled nodes. The records
// hold digests of connection identities and no credential.
func (s *Server) nodeConnectionRightsHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "GET required"})
		return
	}
	if s.nodeMemberAuth(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "node credential required", "next_step": secretCredentialHint})
		return
	}
	if !s.signsConnectionRights() {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "writer required"})
		return
	}
	if known, revision := r.URL.Query().Get("known"), s.settledConnectionRights(); known != "" && known == revision {
		writeJSON(w, http.StatusOK, connectionRightsBundle{Schema: 1, Revision: revision, Unchanged: true})
		return
	}
	// A profile can change without changing a signed record. The generation tells
	// the reader that its access state is older.
	if s.authContinuityEnabled() {
		if _, err := s.currentWriterControlBundle(); err != nil {
			s.connectionRights.report(err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "access state is not ready"})
			return
		}
	}
	s.updateConnectionRights()
	bundle, _ := s.connectionRights.current()
	if bundle.Revision == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "signed connection rights are not ready"})
		return
	}
	if r.URL.Query().Get("known") == bundle.Revision {
		bundle = connectionRightsBundle{Schema: 1, Revision: bundle.Revision, Unchanged: true}
	}
	writeJSON(w, http.StatusOK, bundle)
}

// settledConnectionRights is the revision of the current set when nothing in
// the access state is newer than it, otherwise empty. It reads this node only:
// "unchanged" extends no record, so it needs no majority behind the leader.
func (s *Server) settledConnectionRights() string {
	if !s.authContinuityEnabled() {
		return ""
	}
	state := func() authSnapshotState {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.authState
	}
	before := state()
	slot, err := s.readAuthSlot(before)
	if err != nil || before.Pending {
		return ""
	}
	slot.WriterID = s.orderedControlSourceID(slot.WriterID)
	bundle, _ := s.connectionRights.current()
	if authSnapshotDigest(slot) != before.Digest || toolSwitchDigest(slot) != before.ToolSwitchDigest ||
		bundle.Generation != before.Generation || state() != before {
		return ""
	}
	return bundle.Revision
}

// pullConnectionRights brings the leader's set to this node. A leader of an
// older version has none: this node then keeps asking it per connection.
// Only maintenance may set sync: applying the access state needs the exclusive
// access gate, and a request already holds the shared one.
func (s *Server) pullConnectionRights(client *http.Client, writer string, sync bool) {
	known, _ := s.connectionRights.current()
	raw, err := getNodeJSON(client, writer+connectionRightsPath+"?known="+url.QueryEscape(known.Revision),
		"Bearer "+s.memberNodeKey(), connectionRightsLimit)
	var remote *nodeHTTPError
	if errors.As(err, &remote) && remote.status == http.StatusNotFound {
		s.connectionRights.report(nil)
		return
	}
	var bundle connectionRightsBundle
	if err == nil {
		err = json.Unmarshal(raw, &bundle)
	}
	if err == nil && !bundle.Unchanged {
		// This node may lead next and will then sign from its own access state.
		// That state must not be older than the decisions it already carries, or
		// a revocation could be undone by the change of leader. If it does not
		// arrive, verifySignedConnection leaves the decision to the leader.
		if bundle.Generation > s.appliedAccessGeneration() {
			if !sync {
				return // The next heartbeat brings both.
			}
			if s.quorumNode == nil {
				s.membershipApplyControlSnapshot(client, writer)
			}
		}
		err = s.acceptConnectionRights(bundle, true)
	}
	s.connectionRights.report(err)
}

// ownConnectionRightsKey is the key this node would sign with, derived from its
// own secret. Empty without a secret.
func (s *Server) ownConnectionRightsKey() string {
	signer, err := connectionrights.SigningKey(s.cfg.OAuthClientSecret)
	if err != nil {
		return ""
	}
	return connectionrights.EncodeKey(signer.Public().(ed25519.PublicKey))
}

// ConnectionRightsKey is the public key of the decisions this Hub holds now.
// The executor of the same node checks its commands against it.
func (s *Server) ConnectionRightsKey() string {
	bundle, _ := s.connectionRights.current()
	return bundle.Key
}

// connectionRightsHealth is public: a signer's public key and its label.
func (s *Server) connectionRightsHealth() map[string]any {
	bundle, records := s.connectionRights.current()
	key, err := connectionrights.DecodeKey(bundle.Key)
	if err != nil {
		return nil
	}
	return map[string]any{"key": bundle.Key, "key_id": connectionrights.KeyID(key), "records": len(records), "signer": s.signsConnectionRights()}
}

// sameMachines compares two decisions apart from their version and end.
func sameMachines(a, b connectionrights.Record) bool {
	return slices.Equal(a.Record.Allow, b.Record.Allow)
}
