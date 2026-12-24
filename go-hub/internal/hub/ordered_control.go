package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"github.com/megamen32/gptadmin/go-hub/internal/meshlink"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
	"golang.org/x/sync/singleflight"
)

const orderedSyncPath = "/internal/ordered/sync"

const (
	// The observer republishes its leader view every round: one probe interval
	// plus a probe budget of at most twelve seconds. A status file older than
	// this is a leftover of an observer that no longer runs.
	orderedStatusFreshness = 60 * time.Second
	// An unchanged view is republished on this interval so the file's
	// modification time keeps proving that the observer is alive.
	orderedStatusRefresh = 15 * time.Second
)

type orderedControl struct {
	*quorum.OrderedLwwStore
	sequencePromotion func() error
	admission         func() *orderedObservation
	sequenceVoters    map[string]string
	configured        bool
	id, statusFile    string
	rosterDomain      string
	rosterFiles       rosterFiles
	signedRoster      func() (verifiedRoster, error)
	mesh              *meshcore.Client
	witnesses         singleflight.Group
	ownerPinsMigrated bool // guarded by Server.mu
	// observer names the supervised process that publishes the view:
	// "meshd", "mesh-node", or empty when none could be started.
	observer string
}

type meshRoleView struct {
	Limited bool `json:"limited"`
	Roles   map[string]struct {
		Owner string `json:"owner_node_id"`
	} `json:"roles"`
	Candidates map[string]json.RawMessage `json:"alive_table"`
}

// The observer publishes this atomic view after verifying the operator's signed
// roster. The mesh process owns the ping interval, miss count and return delay.
// Without a reachable daemon the last fresh view applies; a stale file has no
// authority, because the node that recorded it no longer observes the mesh.
func (o *orderedControl) view() meshRoleView {
	return o.viewContext(context.Background())
}

// viewContext reads the observer's current view under ctx; a read that runs
// out of time falls back to the last fresh status file like an unreachable
// daemon does.
func (o *orderedControl) viewContext(ctx context.Context) meshRoleView {
	var view meshRoleView
	if o.mesh != nil {
		if status, err := o.mesh.Status(ctx); err == nil && status != nil {
			_ = json.Unmarshal(status["limited"], &view.Limited)
			_ = json.Unmarshal(status["owners"], &view.Roles)
			_ = json.Unmarshal(status["alive_table"], &view.Candidates)
			return o.rosterView(view)
		}
	}
	if raw, err := os.ReadFile(o.statusFile); err == nil && o.statusFresh() {
		_ = json.Unmarshal(raw, &view)
	}
	return o.rosterView(view)
}

func (o *orderedControl) statusFresh() bool {
	info, err := os.Stat(o.statusFile)
	return err == nil && time.Since(info.ModTime()) <= orderedStatusFreshness
}

// Local executor routing needs the observed coordinator, not a write vote.
func (o *orderedControl) coordinator() bool {
	return (o.sequencePromotion == nil || o.sequencePromotion() == nil) && o.view().Roles["coordinator"].Owner == o.id
}

func (o *orderedControl) writable() error {
	return o.confirmWrite("")
}

// health reports the decision inputs behind the write gate so ingress and
// update admission can tell a fenced reader from a node without an observer.
func (o *orderedControl) health() map[string]any {
	return o.healthContext(context.Background())
}

func (o *orderedControl) healthContext(parent context.Context) map[string]any {
	// Leave response time inside the updater's one-second health deadline.
	ctx, cancel := context.WithTimeout(parent, 750*time.Millisecond)
	defer cancel()
	view := o.viewContext(ctx)
	_, member := view.Candidates[o.id]
	observer := o.observer
	if observer == "" {
		observer = "none"
	}
	detail := map[string]any{
		"observer":       observer,
		"coordinator":    view.Roles["coordinator"].Owner,
		"roster_member":  member,
		"roster_limited": view.Limited,
		"status_fresh":   false,
	}
	members := len(view.Candidates)
	if o.mesh != nil {
		if group, _, _ := o.liveElection(ctx); len(group.ids) > 0 {
			members = len(group.ids)
			detail["roster_limited"] = group.limited
		}
	}
	if r := o.RosterState(); r.Members != nil {
		members = len(r.Members)
		detail["roster_member"] = r.Allows(o.id)
	}
	o.rosterHealth(detail)
	detail["roster_members"] = members
	if members == 2 {
		detail["warning"] = "возможен второй писатель"
	} else if members >= 3 {
		detail["write_majority"] = members/2 + 1
	}
	if err := o.confirmWriteContext(ctx, ""); err != nil {
		detail["writable"] = false
		detail["write_error"] = err.Error()
	} else {
		detail["writable"] = true
	}
	if info, err := os.Stat(o.statusFile); err == nil {
		detail["status_age_seconds"] = int64(time.Since(info.ModTime()).Seconds())
		detail["status_fresh"] = o.statusFresh()
	}
	return detail
}

// orderedStatusFile projects the daemon status onto the document mesh-node
// writes beside the node key.
func orderedStatusFile(status map[string]json.RawMessage) ([]byte, error) {
	file := make(map[string]json.RawMessage, 5)
	for _, key := range []string{"epoch", "since_ms", "owner_node_id", "alive_table", "limited"} {
		if value, ok := status[key]; ok {
			file[key] = value
		}
	}
	if owners, ok := status["owners"]; ok {
		file["roles"] = owners
	}
	if _, ok := file["owner_node_id"]; !ok {
		var roles struct {
			Coordinator struct {
				Owner string `json:"owner_node_id"`
			} `json:"coordinator"`
		}
		if json.Unmarshal(file["roles"], &roles) == nil && roles.Coordinator.Owner != "" {
			file["owner_node_id"], _ = json.Marshal(roles.Coordinator.Owner)
		}
	}
	return json.Marshal(file)
}

// orderedDaemonView is the observer's current view in the status-file shape.
func (s *Server) orderedDaemonView(ctx context.Context) ([]byte, error) {
	status, err := s.ordered.mesh.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, errors.New("mesh status unavailable")
	}
	return orderedStatusFile(status)
}

// republishOrderedView writes the observer's view before this Hub answers.
// Admission needs a fresh mirror, so a restarted Hub must not wait for the
// periodic republish; a silent observer costs at most one budget.
func (s *Server) republishOrderedView(ctx context.Context, budget time.Duration) {
	for deadline := time.Now().Add(budget); ; {
		if raw, err := s.orderedDaemonView(ctx); err == nil && writeOrderedStatus(s.ordered.statusFile, raw) == nil {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case <-time.After(budget / 10):
		}
	}
}

// mirrorOrderedStatus keeps the status-file contract while the daemon is the
// only observer: the hub republishes the view it applies. It polls the daemon
// on interval and rewrites an unchanged view once refresh has elapsed. An
// unreachable daemon leaves the last document in place.
func (s *Server) mirrorOrderedStatus(ctx context.Context, interval, refresh time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var published []byte
	var publishedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case <-ticker.C:
		}
		raw, err := s.orderedDaemonView(ctx)
		if err != nil || (bytes.Equal(raw, published) && time.Since(publishedAt) < refresh) {
			continue
		}
		if err := writeOrderedStatus(s.ordered.statusFile, raw); err != nil {
			continue
		}
		published, publishedAt = raw, time.Now()
	}
}

// writeOrderedStatus replaces the status file atomically, as the observer does.
func writeOrderedStatus(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".owner-status-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func (s *Server) orderedNodeID() string {
	if s.nodeIdentity != nil && s.nodeIdentity.NodeID != "" {
		return s.nodeIdentity.NodeID
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return host
	}
	return "local"
}

func (s *Server) startOrdered(ctx context.Context) error {
	if s.cfg.MeshMode != "ordered" {
		return nil
	}
	raw, err := os.ReadFile(s.cfg.OrderedConfigFile)
	var cfg orderedConfig
	configured := err == nil
	if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil && !configured {
		return errSequenceProvision
	}
	if configured {
		if err = json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
		if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil {
			if snapshot.provisioned.localPath != cfg.NodeID || s.requireSequencePromotion() != nil {
				return errSequenceProvision
			}
			for _, peer := range cfg.Peers {
				if !s.sequenceVoterEligible(peer.ID, peer.NodeKeyHash) {
					return errSequenceProvision
				}
			}
		}
	}
	if !configured {
		if !os.IsNotExist(err) {
			return err
		}
		provisioned, bootstrapErr := s.bootstrapOrdered(ctx)
		if bootstrapErr == nil {
			cfg, configured = provisioned, true
		} else {
			// Only a pristine standalone install can omit the mesh tools.
			_, statErr := os.Stat(filepath.Join(s.cfg.ConfigDir, "ordered-mesh"))
			if !os.IsNotExist(statErr) || strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_INVITATION")) != "" ||
				strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_PEERS_JSON")) != "" || strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_DOMAIN")) != "" {
				return bootstrapErr
			}
		}
	}
	if cfg.NodeConfig == "" && cfg.ObserverConfig != "" {
		dir := filepath.Dir(cfg.ObserverConfig)
		files, err := orderedRosterFiles(cfg)
		if err != nil {
			return err
		}
		cfg.NodeConfig = filepath.Join(dir, "mesh-node.json")
		if err := saveMeshNodeConfig(cfg.NodeConfig, filepath.Join(dir, "node.key"), files.Pin, files.Path, files.Cache, cfg.StatusFile); err != nil {
			return err
		}
		if err := saveMeshConfig(s.cfg.OrderedConfigFile, cfg); err != nil {
			return err
		}
	}
	if cfg.NodeID == "" {
		cfg.NodeID = s.orderedNodeID()
	}
	var transport *quorumPrivateTLS
	// The private HTTPS transport only exists with explicit peers.
	if configured && len(cfg.Peers) > 0 {
		transport, err = prepareQuorumPrivateTLS(cfg.Config)
		if err != nil {
			return err
		}
		if transport == nil || cfg.StatusFile == "" {
			return errors.New("ordered mode configured peers require mesh status_file and private peer HTTPS configuration")
		}
	}
	store, err := quorum.OpenOrderedLwwStore(filepath.Join(s.cfg.ConfigDir, "ordered-control.json"), cfg.NodeID)
	if err != nil {
		return err
	}
	control := &orderedControl{OrderedLwwStore: store, id: cfg.NodeID, statusFile: cfg.StatusFile, sequencePromotion: s.requireSequencePromotion}
	if err := bindOrderedRoster(ctx, control, cfg); err != nil {
		return err
	}
	var meshClient *meshcore.Client
	observer := ""
	if cfg.ObserverConfig != "" {
		observer = orderedProcesses(cfg)[0]
		if _, err := meshExecutable(observer); err != nil {
			return err
		}
	}
	if cfg.MeshSocket != "" {
		meshClient, err = meshcore.New(cfg.MeshSocket)
		if err != nil {
			return err
		}
	}
	if cfg.MeshSocket != "" {
		s.meshRouter, s.meshHubSocket = meshlink.NewRouter(cfg.MeshSocket), meshPeerSocket(cfg)
	}
	if err := registerMeshStreamService(cfg); err != nil {
		log.Printf("mesh command service was not registered: %v", err)
	}
	control.mesh, control.observer = meshClient, observer
	control.configured = control.rosterDomain != ""
	s.ordered = control
	if snapshot := s.sequenceAdmissionBindings; snapshot != nil && snapshot.provisioned != nil {
		s.ordered.sequenceVoters = snapshot.provisioned.voters
	}
	if s.authContinuityEnabled() {
		s.ordered.admission = s.admissionState.Load
	}
	s.quorumPrivateTLS = transport
	if cfg.ObserverConfig != "" {
		s.superviseOrdered(ctx, cfg)
	}
	if err := s.seedOrderedFromLocal(); err != nil {
		return err
	}
	if err := s.loadAccessProfilesState(); err != nil {
		return err
	}
	s.mu.Lock()
	err = s.applyOrderedEnrollmentsLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.applyOrderedMembers(); err != nil {
		return err
	}
	s.serveOrderedMesh(ctx, cfg.ServiceSocket)
	if control.signedRoster != nil {
		go s.maintainOrderedRoster(ctx)
	}
	if s.ordered.mesh != nil {
		if cfg.StatusFile != "" {
			s.republishOrderedView(ctx, time.Second)
			go s.mirrorOrderedStatus(ctx, time.Second, orderedStatusRefresh)
		}
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-s.taskRuntimeStop:
					return
				case <-ticker.C:
					_ = s.pullOrderedMesh(ctx)
					_ = s.reconcileOrderedAuthority()
				}
			}
		}()
	}
	for id, peer := range transportPeers(transport) {
		if id == cfg.NodeID {
			continue
		}
		tr, err := transport.transport(id)
		if err != nil {
			return err
		}
		go func() {
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			if control.signedRoster != nil {
				go s.followRosterHTTPS(ctx, client, id, peer.InternalHubURL+orderedSyncPath)
			}
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-s.taskRuntimeStop:
					return
				case <-ticker.C:
				}
				if _, ok := s.ordered.view().Candidates[id]; !ok {
					continue
				}
				_ = s.pullOrdered(ctx, client, id, peer.InternalHubURL+orderedSyncPath)
			}
		}()
	}
	return nil
}

func transportPeers(transport *quorumPrivateTLS) map[string]quorum.Peer {
	if transport == nil {
		return nil
	}
	return transport.peers
}

func (s *Server) seedOrderedFromLocal() error {
	seed := func(namespace, key string, value any, ttl time.Duration) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return s.ordered.Seed(context.Background(), namespace, key, raw, ttl)
	}
	for id, profile := range s.accessProfiles {
		if err := seed("policy", id, profile, 0); err != nil {
			return err
		}
	}
	if state, err := readRegistrySnapshot(s.registryStatePath()); err == nil {
		for id, row := range enrollmentRows(state) {
			if err := seed("enrollment", id, row, 0); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if membership, err := loadNodeMembershipState(s.membershipStatePath()); err == nil {
		for id, member := range membership.Nodes {
			if err := seed("member", id, member, 0); err != nil {
				return err
			}
		}
		for id, grant := range membership.Grants {
			if err := seed("grant", id, grant, 0); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if raw, err := os.ReadFile(s.exposures.path); err == nil {
		var exposure exposeState
		if json.Unmarshal(raw, &exposure) == nil {
			for id, grant := range exposure.Grants {
				if err := seed("expose_route", id, grant, 0); err != nil {
					return err
				}
			}
			if err := seed("expose_meta", "settings", exposeState{Key: exposure.Key, BaseDomain: exposure.BaseDomain}, 0); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for key, entry := range s.idempotency {
		if entry == nil || entry.Response == nil || entry.JobID == "" || s.now().Sub(entry.CreatedAt) >= idempotencyTTL {
			continue
		}
		value := persistedIdempotencyEntry{Fingerprint: entry.Fingerprint, CreatedAt: entry.CreatedAt, JobID: entry.JobID, Response: entry.Response, Status: entry.Status}
		if err := seed("idempotency", key, value, idempotencyTTL-s.now().Sub(entry.CreatedAt)); err != nil {
			return err
		}
	}
	return nil
}

func readRegistrySnapshot(path string) (persistentRegistryState, error) {
	var state persistentRegistryState
	raw, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, err
	}
	return state, nil
}

type orderedExchange struct {
	Digests []quorum.Digest        `json:"digests,omitempty"`
	Records []quorum.ControlRecord `json:"records,omitempty"`
}

func (s *Server) orderedSync(w http.ResponseWriter, r *http.Request) {
	peer := s.receiptPeerID(r)
	if r.Method == http.MethodGet && r.URL.Query().Has(rosterPullKey) {
		s.ordered.serveRosterHTTPS(w, peer, r.URL.Query().Get(rosterPullKey))
		return
	}
	if _, ok := s.ordered.view().Candidates[peer]; !s.ordered.rosterPeer(peer) || !ok || (s.ordered.mesh != nil && !s.ordered.currentPeer(r.Context(), peer)) {
		http.Error(w, "peer access required", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var have []quorum.Digest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&have); err != nil {
		http.Error(w, "invalid digest", 400)
		return
	}
	advertised, _ := s.ordered.Digests(r.Context())
	newer, err := s.ordered.Pull(r.Context(), quorum.MissingDigests(have, advertised))
	if err != nil {
		http.Error(w, "read replica", 500)
		return
	}
	writeJSON(w, 200, orderedExchange{Records: newer})
}

func (s *Server) pullOrdered(ctx context.Context, client *http.Client, peer, endpoint string) error {
	if !s.ordered.rosterPeer(peer) {
		return errors.New("ordered peer outside roster")
	}
	if s.ordered.mesh != nil {
		return s.pullOrderedMesh(ctx)
	}
	digests, err := s.ordered.Digests(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("ordered peer HTTP %d", resp.StatusCode)
	}
	var reply orderedExchange
	if err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&reply); err != nil {
		return err
	}
	return s.mergeRosterRecords(ctx, peer, reply.Records)
}

func (s *Server) pullOrderedMesh(ctx context.Context) error {
	have, err := s.ordered.Digests(ctx)
	if err != nil {
		return err
	}
	peers, err := s.ordered.mesh.Peers(ctx)
	if err != nil || peers == nil {
		return err
	}
	var ids []string
	if raw := peers["peers"]; raw != nil {
		_ = json.Unmarshal(raw, &ids)
	}
	for _, peer := range ids {
		if !s.ordered.currentPeer(ctx, peer) {
			continue
		}
		body, err := json.Marshal(have)
		if err != nil {
			return err
		}
		reply, err := s.ordered.mesh.Send(ctx, meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: fmt.Sprintf("sync-%s-%d", s.ordered.id, time.Now().UnixNano()), Body: json.RawMessage(body)})
		if err != nil {
			continue
		}
		var exchange orderedExchange
		if json.Unmarshal(reply, &exchange) != nil || len(exchange.Records) == 0 || !s.ordered.currentPeer(ctx, peer) {
			continue
		}
		if err := s.mergeRosterRecords(ctx, peer, exchange.Records); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) serveOrderedMesh(ctx context.Context, socket string) {
	if socket == "" {
		return
	}
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return
	}
	_ = os.Chmod(socket, 0600)
	go func() {
		<-ctx.Done()
		_ = listener.Close()
		_ = os.Remove(socket)
	}()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.handleOrderedMesh(conn)
		}
	}()
}

func (s *Server) handleOrderedMesh(conn net.Conn) {
	defer conn.Close()
	raw, err := io.ReadAll(io.LimitReader(conn, 16<<20))
	if err != nil {
		return
	}
	var request struct {
		Peer string          `json:"peer"`
		Body json.RawMessage `json:"body"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return
	}
	if s.ordered.answerRosterPull(conn, request.Peer, request.Body) {
		return
	}
	if !s.ordered.rosterPeer(request.Peer) {
		return
	}
	if len(request.Body) > 0 && request.Body[0] == '{' {
		var vote struct {
			Refresh *refreshRequest   `json:"oauth-rotation-v1"`
			Write   *orderedWriteVote `json:"ordered-write-v1"`
			Renew   *renewalProposal  `json:"ordered-renew-v2"`
		}
		if json.Unmarshal(request.Body, &vote) != nil {
			return
		}
		if vote.Renew != nil {
			if s.ordered.witnessRenewal(request.Peer, *vote.Renew) {
				_, _ = conn.Write(orderedJSON(vote.Renew))
			}
			return
		}
		if vote.Write != nil {
			if s.witnessOrderedWrite(request.Peer, *vote.Write) {
				_, _ = conn.Write(orderedJSON(orderedWriteAck{Node: s.ordered.id, Vote: *vote.Write}))
			} else {
				_, _ = conn.Write([]byte("false"))
			}
			return
		}
		if vote.Refresh != nil {
			if request.Peer != s.ordered.id {
				_ = json.NewEncoder(conn).Encode(s.witnessRefresh(request.Peer, *vote.Refresh))
			}
			return
		}
		if s.ordered.currentPeer(context.Background(), request.Peer) {
			s.answerOrderedAccess(conn, request.Peer, request.Body)
		}
		return
	}
	if string(request.Body) == `"ordered-admission-v1"` {
		if s.ordered.currentPeer(context.Background(), request.Peer) {
			_, _ = conn.Write(orderedJSON(s.orderedAdmission()))
		}
		return
	}
	var have []quorum.Digest
	if json.Unmarshal(request.Body, &have) != nil || !s.ordered.currentPeer(context.Background(), request.Peer) {
		return
	}
	advertised, _ := s.ordered.Digests(context.Background())
	records, _ := s.ordered.Pull(context.Background(), quorum.MissingDigests(have, advertised))
	_, _ = conn.Write(orderedJSON(orderedExchange{Records: records}))
}

func orderedJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}
func (s *Server) projectOrdered(records []quorum.ControlRecord) error {
	var registry, membership bool
	for _, r := range records {
		switch r.Namespace {
		case "enrollment":
			registry = true
		case "member", "grant":
			membership = true
		}
	}
	if registry {
		s.mu.Lock()
		err := s.applyOrderedEnrollmentsLocked()
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	if membership {
		return s.applyOrderedMembers()
	}
	return nil
}

// Read all visible records in one namespace. Tombstones remove corresponding
// local bootstrap entries, including entries retained on disk across restart.
func overlayOrdered[T any](o *orderedControl, domain string, values map[string]T) error {
	for _, r := range o.Records(domain) {
		if r.Deleted {
			delete(values, r.Key)
			continue
		}
		var v T
		if err := json.Unmarshal(r.Value, &v); err != nil {
			return err
		}
		values[r.Key] = v
	}
	return nil
}

func writeOrderedChanges[T any](o *orderedControl, domain string, before, after map[string]T) error {
	changes, err := orderedChanges(domain, before, after)
	if err != nil {
		return err
	}
	return commitOrderedChanges(o, changes)
}
func orderedChanges[T any](domain string, before, after map[string]T) ([]quorum.Mutation, error) {
	var changes []quorum.Mutation
	for key, v := range after {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		if prev, ok := before[key]; ok {
			old, err := json.Marshal(prev)
			if err != nil {
				return nil, err
			}
			if bytes.Equal(old, raw) {
				continue
			}
		}
		changes = append(changes, quorum.Mutation{Namespace: domain, Key: key, Record: quorum.Record{Value: raw}})
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			changes = append(changes, quorum.Mutation{Namespace: domain, Key: key, Record: quorum.Record{Deleted: true}})
		}
	}
	return changes, nil
}
func commitOrderedChanges(o *orderedControl, changes []quorum.Mutation) error {
	if len(changes) == 0 {
		return nil
	}
	digest, err := quorumBatchDigest(changes)
	if err != nil {
		return err
	}
	if err := o.confirmWrite(fmt.Sprintf("%x", digest)); err != nil {
		return err
	}
	return o.ApplyBatch(context.Background(), changes)
}

type orderedEnrollment struct {
	Agent      Agent
	Credential string
	Relay      relayEnrollment
}

func enrollmentRows(state persistentRegistryState) map[string]orderedEnrollment {
	local := state.Agents
	state = registryEnrollments(state)
	rows := make(map[string]orderedEnrollment, len(state.Agents))
	for id, agent := range state.Agents {
		// Owner reservations are administrative decisions, not observed tools.
		if pins := mapValue(local[id].Meta["membership_catalog_owners"]); len(pins) != 0 {
			agent.Meta["membership_catalog_owners"] = cloneMap(pins)
		}
		rows[id] = orderedEnrollment{agent, state.RelayCredentials[id], state.RelayEnrollments[id]}
	}
	return rows
}

func (s *Server) saveOrderedEnrollments(path string, state persistentRegistryState) error {
	var previous persistentRegistryState
	if err := readAccessStateJSON(path, 16<<20, &previous); err != nil {
		return err
	}
	return writeOrderedChanges(s.ordered, "enrollment", enrollmentRows(previous), enrollmentRows(state))
}

func (s *Server) applyOrderedEnrollmentsLocked() error {
	records := s.ordered.Records("enrollment")
	if len(records) == 0 {
		return nil
	}
	path := s.registryStatePath()
	var disk persistentRegistryState
	if err := readAccessStateJSON(path, 16<<20, &disk); err != nil {
		return err
	}
	rows := enrollmentRows(disk)
	if err := overlayOrdered(s.ordered, "enrollment", rows); err != nil {
		return err
	}
	image := persistentRegistryState{Agents: map[string]Agent{}, RelayCredentials: map[string]string{}, RelayEnrollments: map[string]relayEnrollment{}}
	for id, row := range rows {
		image.Agents[id] = row.Agent
		if row.Credential != "" {
			image.RelayCredentials[id] = row.Credential
		}
		if row.Relay.AgentID != "" {
			image.RelayEnrollments[id] = row.Relay
		}
	}
	state, err := restoreRegistryEnrollments(path, image)
	if err != nil {
		return err
	}
	state.LocalExecutorTokens = disk.LocalExecutorTokens
	for _, r := range records {
		if r.Deleted {
			delete(state.LocalExecutorTokens, r.Key)
			continue
		}
		if t := state.LocalExecutorTokens[r.Key]; t != "" && shellTokenHash(t) != firstString(state.Agents[r.Key].Meta, shellTokenHashMetaKey) {
			delete(state.LocalExecutorTokens, r.Key)
		}
	}
	if err = writeAccessStateJSON(path, state, 16<<20); err != nil {
		return err
	}
	for _, r := range records {
		if r.Deleted {
			delete(s.agents, r.Key)
			delete(s.localExecutorTokens, r.Key)
			continue
		}
		agent := state.Agents[r.Key]
		// Only liveness is local; an approval decision belongs to the record.
		if local := s.agents[r.Key]; local != nil && firstString(local.Meta, "fingerprint") == firstString(agent.Meta, "fingerprint") && agent.Status == "offline" && isEnrollmentLiveness(local.Status) {
			agent.LastSeen = local.LastSeen
			agent.Status = local.Status
		}
		s.agents[r.Key] = &agent
		if _, ok := state.LocalExecutorTokens[r.Key]; !ok && len(s.localExecutors[r.Key]) == 0 {
			delete(s.localExecutorTokens, r.Key)
		}
	}
	s.relayCredentials = state.RelayCredentials
	s.relayEnrollments = state.RelayEnrollments
	return nil
}

func (s *Server) applyOrderedMembers() error {
	s.membershipMu.Lock()
	state, err := loadNodeMembershipState(s.membershipStatePath())
	if err == nil {
		for _, r := range s.ordered.Records("member") {
			if r.Deleted {
				delete(state.Nodes, r.Key)
				continue
			}
			var member nodeMember
			if err = json.Unmarshal(r.Value, &member); err != nil {
				break
			}
			if old := state.Nodes[r.Key]; old != nil {
				member.LastSeen = old.LastSeen
				member.LeaseExpires = old.LeaseExpires
				member.Build = old.Build
				member.SnapshotRev = old.SnapshotRev
			}
			state.Nodes[r.Key] = &member
		}
	}
	if err == nil {
		err = overlayOrdered(s.ordered, "grant", state.Grants)
	}
	if err == nil {
		state.Revision++
		err = s.writeMembershipStateLocked(state)
	}
	if err == nil {
		s.membership = state
	}
	s.membershipMu.Unlock()
	if err == nil {
		s.rebuildMembershipRoutes()
	}
	return err
}
func (s *Server) recordOrderedMembers(state *nodeMembershipState) error {
	disk, err := loadNodeMembershipState(s.membershipStatePath())
	if err != nil {
		return err
	}
	before, after := membershipQuorumAuthorityState(disk), membershipQuorumAuthorityState(state)
	members, err := orderedChanges("member", before.Nodes, after.Nodes)
	if err != nil {
		return err
	}
	grants, err := orderedChanges("grant", before.Grants, after.Grants)
	if err != nil {
		return err
	}
	return commitOrderedChanges(s.ordered, append(members, grants...))
}
