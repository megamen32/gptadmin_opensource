package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// No file-only fallback for public routing: a stopped observer can leave a
// plausible winner behind. Require a fresh mirror and a matching live view.
func (o *orderedControl) liveWriter(ctx context.Context) string {
	writer, _ := o.liveWriterCause(ctx)
	return writer
}

// liveWriterCause also names why the views cannot authorize routing yet.
func (o *orderedControl) liveWriterCause(ctx context.Context) (string, string) {
	_, writer, reason := o.liveElection(ctx)
	return writer, reason
}

func (o *orderedControl) liveElection(ctx context.Context) (orderedElectorate, string, string) {
	if o.mesh == nil || o.id == "" {
		return orderedElectorate{}, "", "mesh_view_unavailable"
	}
	raw, fresh := o.mirroredView()
	mirror, mirrorErr := decodeRoleView(raw)
	var live meshRoleView
	var liveErr error
	status, err := o.mesh.Status(ctx)
	if err != nil || status == nil {
		liveErr = errors.New("mesh status unavailable")
	} else if liveErr = json.Unmarshal(status["owners"], &live.Roles); liveErr == nil {
		liveErr = json.Unmarshal(status["alive_table"], &live.Candidates)
	}
	writer, reason := trustedCoordinator(mirror, live, mirrorErr, liveErr, fresh, o.id)
	group, err := electorate(status["roster"], time.Now().Unix())
	var node string
	if raw := status["node_id"]; raw != nil && (json.Unmarshal(raw, &node) != nil || node != o.id) {
		return group, "", "node_not_in_view"
	}
	var limited bool
	if raw := status["limited"]; raw != nil && json.Unmarshal(raw, &limited) != nil {
		return group, "", "invalid_roster"
	}
	roster := o.RosterState()
	group.limited = group.limited || limited || mirror.Limited || roster.Limited
	switch {
	case group.limited:
		return group, "", "roster_limited"
	case reason != "":
		return group, "", reason
	case err != nil || !o.matchesRoster(group, roster) || !slices.Contains(group.ids, o.id) || !slices.Contains(group.ids, writer):
		return group, "", "invalid_roster"
	}
	// Skip known-dead destinations without shrinking the signed electorate.
	group.dead = make(map[string]bool)
	for _, id := range group.ids {
		var candidate struct{ Status string }
		if json.Unmarshal(live.Candidates[id], &candidate) == nil && candidate.Status == "dead" {
			group.dead[id] = true
		}
	}
	return group, writer, ""
}

// trustedCoordinator decides which coordinator public routing may name from the
// two views a Hub holds: the mirror the observer contract publishes and the live
// view. It returns that coordinator, or why neither can be trusted yet.
func trustedCoordinator(mirror, live meshRoleView, mirrorErr, liveErr error, mirrorFresh bool, self string) (string, string) {
	writer := live.Roles["coordinator"].Owner
	switch {
	case !mirrorFresh || mirrorErr != nil:
		return "", "mirror_untrusted"
	case liveErr != nil:
		return "", "mesh_view_unavailable"
	case live.Candidates[self] == nil:
		return "", "node_not_in_view"
	case writer == "":
		return "", "no_coordinator"
	case live.Candidates[writer] == nil:
		return "", "node_not_in_view"
	case writer != mirror.Roles["coordinator"].Owner:
		return "", "coordinator_in_transition"
	}
	return writer, ""
}

type orderedObservation struct {
	Node, Writer     string
	Roster           string
	Digest, Receipts string
	Generation       uint64
	Writable         bool
}

// agreementRefusal is why an ingress lookup must not name a writer from two
// observations: empty when they agree on exactly one writable coordinator.
func agreementRefusal(a, b orderedObservation) string {
	switch {
	case a.Node == "" || b.Node == "":
		return "observation_missing"
	case a.Node == b.Node:
		return "same_node"
	case a.Writer != b.Writer:
		return "coordinator_disagreement"
	case a.Roster != b.Roster:
		return "roster_disagreement"
	case a.Writable == b.Writable:
		return "no_single_writer"
	case a.Generation == 0 || b.Generation == 0:
		return "generation_unknown"
	}
	if !a.Writable {
		a, b = b, a
	}
	switch {
	case a.Node != a.Writer:
		return "writer_not_coordinator"
	case a.Generation < b.Generation:
		return "writer_behind"
	case a.Generation == b.Generation && (a.Digest != b.Digest || a.Receipts != b.Receipts):
		return "divergent_authority"
	}
	return ""
}

func agreedWriter(a, b orderedObservation) string {
	if agreementRefusal(a, b) != "" {
		return ""
	}
	if !a.Writable {
		a, b = b, a
	}
	return a.Node
}

// orderedAdmission is this node's answer to a peer's witness request.
func (s *Server) orderedAdmission() orderedObservation {
	if s.requireSequencePromotion() != nil {
		return orderedObservation{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	observation, _ := s.routingAdmission(ctx)
	return observation
}

// orderedDestinationWait bounds how long a routed request waits for the
// coordinator to finish writing its own authority. Nothing has run yet.
const orderedDestinationWait = 10 * time.Second

// writableDestination is the last check before a routed request runs here. It
// uses only finished authority, so it outlasts a commit instead of refusing.
func (s *Server) writableDestination(ctx context.Context) bool {
	if s.requireSequencePromotion() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, orderedDestinationWait)
	defer cancel()
	observation, _ := s.localAdmission(ctx)
	return observation.Writable
}

// Publish under s.mu at each authority transition. Mesh witnesses must not
// queue behind unrelated task database commits on that lock.
func (s *Server) publishAdmissionLocked() {
	if s.taskRuntimeClosed || !s.authInitialized || s.authState.Pending || s.authState.Generation == 0 {
		s.admissionState.Store(nil)
		return
	}
	s.admissionState.Store(&orderedObservation{
		Generation: s.authState.Generation, Digest: s.authState.Digest, Receipts: s.authState.ClientAccessDigest,
		Writable: !s.authState.ReadOnly && s.authState.WriterID == s.authLocalID && s.authLocalID != "",
	})
}

func (s *Server) markAuthPendingLocked() {
	s.admissionState.Store(nil)
	s.authState.Pending = true
}

// beginAuthCommitLocked closes admission for one commit and keeps the authority
// it replaces for routing only. Call the returned function when the commit ends:
// a failed one leaves nothing to route by.
func (s *Server) beginAuthCommitLocked() func() {
	previous := s.admissionState.Load()
	s.markAuthPendingLocked()
	if previous == nil {
		return func() {}
	}
	s.admissionCommitting.Store(previous)
	return func() { s.admissionCommitting.Store(nil) }
}

// routingAdmission is localAdmission for choosing where a request goes. While
// this node writes a new authority, which takes seconds on a loaded disk, it
// states the one just replaced. The destination still waits for the commit.
func (s *Server) routingAdmission(ctx context.Context) (orderedObservation, string) {
	if state := s.admissionCommitting.Load(); state != nil {
		return s.admissionFrom(ctx, state)
	}
	return s.localAdmission(ctx)
}

// localAdmission is what this node can state about the coordinator and its own
// authority, or why it cannot state anything yet.
func (s *Server) localAdmission(ctx context.Context) (orderedObservation, string) {
	group, writer, reason := s.ordered.liveElection(ctx)
	if writer == "" {
		return orderedObservation{}, reason
	}
	state := s.admissionState.Load()
	if state == nil && s.authContinuityEnabled() {
		// A failed commit leaves the witness absent after mu is released.
		retry := time.NewTicker(10 * time.Millisecond)
		defer retry.Stop()
		for s.admissionState.Load() == nil {
			if s.mu.TryLock() {
				s.mu.Unlock()
				break
			}
			select {
			case <-ctx.Done():
				return orderedObservation{}, "local_authority_unavailable"
			case <-retry.C:
			}
		}
		if s.ordered.liveWriter(ctx) != writer {
			return orderedObservation{}, "coordinator_changed"
		}
		state = s.admissionState.Load()
	}
	return s.describeAdmission(ctx, group, writer, state)
}

func (s *Server) admissionFrom(ctx context.Context, state *orderedObservation) (orderedObservation, string) {
	group, writer, reason := s.ordered.liveElection(ctx)
	if writer == "" {
		return orderedObservation{}, reason
	}
	return s.describeAdmission(ctx, group, writer, state)
}

func (s *Server) describeAdmission(ctx context.Context, group orderedElectorate, writer string, state *orderedObservation) (orderedObservation, string) {
	if !s.authContinuityEnabled() || state == nil || ctx.Err() != nil {
		return orderedObservation{}, "local_authority_unavailable"
	}
	view := *state
	view.Node, view.Writer = s.ordered.id, writer
	view.Roster = group.fingerprint
	if writer == view.Node && s.requireSequencePromotion() != nil {
		return orderedObservation{}, "local_authority_unavailable"
	}
	view.Writable = view.Writable && writer == view.Node
	return view, ""
}

// Loopback nginx auth_request. The peer is configured by the operator, never
// inferred from reachability. No client body or credentials cross this RPC.
func (s *Server) orderedIngress(w http.ResponseWriter, r *http.Request) {
	writer, reason := s.ingressDecision(r)
	if writer == "" && s.ordered != nil && s.ordered.mesh != nil && s.authContinuityEnabled() {
		path, _, _ := strings.Cut(r.Header.Get("X-GPTAdmin-Original-URI"), "?")
		switch path {
		case "/mcp", "/mcp-relay/call", "/servers", oauthResourceMetadataPath, oauthServerMetadataPath:
			writer, reason = "independent", ""
		default:
			if strings.HasPrefix(path, "/mcp-relay/job/") || limitedAccessPath(path) && s.ordered.RosterState().Limited {
				writer, reason = "independent", ""
			}
		}
	}
	if writer == "" {
		if reason != "" {
			w.Header().Set("X-GPTAdmin-Writer-Reason", reason)
			log.Printf("ordered ingress refused reason=%s peer=%s", reason, r.URL.Query().Get("peer"))
		}
		w.WriteHeader(403)
		return
	}
	w.Header().Set("X-GPTAdmin-Writer", writer)
	w.WriteHeader(204)
}

// ingressDecision is the resolver's answer: the agreed writer, or the reason it
// refused. Operators read the reason to tell a restarting, unreachable, fenced
// or superseded writer from a reader that is merely ahead of it.
// ingressDecision asks every signed roster member. The peer= parameter of the
// former single-peer resolver is accepted and ignored, so the live vhost keeps
// answering during rollout.
func (s *Server) ingressDecision(r *http.Request) (string, string) {
	if peer := r.URL.Query().Get("peer"); peer != "" && s.ordered != nil && s.ordered.mesh != nil {
		log.Printf("ordered ingress peer parameter ignored peer=%s", peer)
	}
	return s.rosterIngressDecision(r)
}

// The resolver answers inside nginx's proxy_read_timeout (3s).
const (
	orderedIngressBudget  = 2500 * time.Millisecond
	orderedWitnessTimeout = 2 * time.Second
)

func (s *Server) ingressWriter(r *http.Request) string {
	writer, _ := s.rosterIngressDecision(r)
	return writer
}

// rosterIngressDecision is the roster resolver's answer: the agreed writer,
// or the reason it refused. One deadline covers admission, the roster read,
// the witness requests and the live-writer re-check, so the answer stays
// inside nginx's proxy_read_timeout.
func (s *Server) rosterIngressDecision(r *http.Request) (string, string) {
	if s.ordered == nil || s.ordered.mesh == nil {
		return "", "observer_unavailable"
	}
	ctx, cancel := context.WithTimeout(r.Context(), orderedIngressBudget)
	defer cancel()
	for {
		writer, reason := s.rosterIngressAttempt(ctx)
		if reason != "coordinator_changed" && reason != "writer_unanswered" {
			return writer, reason
		}
		select {
		case <-ctx.Done():
			return "", reason
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (s *Server) rosterIngressAttempt(ctx context.Context) (string, string) {
	// A silent peer cannot consume the final live coordinator check's budget.
	witnesses, stop := context.WithTimeout(ctx, orderedWitnessTimeout)
	defer stop()
	local, reason := s.routingAdmission(ctx)
	// Let the observer mirror catch up before collecting any witnesses or dispatching.
	for delay := 25 * time.Millisecond; reason == "coordinator_in_transition"; delay *= 2 {
		select {
		case <-witnesses.Done():
			return "", reason
		case <-time.After(delay):
			local, reason = s.routingAdmission(witnesses)
		}
	}
	if reason != "" {
		return "", reason
	}
	group, owner, cause := s.ordered.liveElection(ctx)
	if cause != "" || owner != local.Writer || group.fingerprint != local.Roster {
		return "", "coordinator_changed"
	}
	roster := group.ids
	remotes := s.rosterObservations(witnesses, local, group)
	writer := agreeRosterWriter(local, remotes, roster)
	if writer == "" {
		// Ask a coordinator that said nothing once more while there is time.
		// An answer that disagrees stands.
		if writerObservation(local, remotes, owner).Node == "" {
			return "", "writer_unanswered"
		}
		return "", "peer_unanswered"
	}
	// The writer must not lag the local authority or carry a different one at
	// the local generation, whichever pair agreed on it.
	if !rosterWriterAgreed(local, remotes, writer) {
		return "", "writer_behind"
	}
	if current, owner, reason := s.ordered.liveElection(ctx); reason != "" || owner != writer || current.fingerprint != local.Roster {
		return "", "coordinator_changed"
	}
	return writer, ""
}

// writerObservation is the named writer as its witnesses described it; the
// local node is its own witness.
func writerObservation(local orderedObservation, remotes []orderedObservation, writer string) orderedObservation {
	if local.Node == writer {
		return local
	}
	for _, remote := range remotes {
		if remote.Node == writer {
			return remote
		}
	}
	return orderedObservation{}
}

// Count distinct members that agree with the writer's authority. Two-member
// public ingress keeps its existing requirement that both members agree.
func agreeRosterWriter(local orderedObservation, remotes []orderedObservation, roster []string) string {
	member := make(map[string]bool, len(roster))
	for _, id := range roster {
		member[id] = true
	}
	if !member[local.Node] {
		return ""
	}
	observations := map[string]orderedObservation{local.Node: local}
	for _, remote := range remotes {
		if member[remote.Node] && remote.Node != local.Node {
			if old, ok := observations[remote.Node]; ok && old != remote {
				return ""
			}
			observations[remote.Node] = remote
		}
	}
	var writer string
	for _, candidate := range observations {
		if !candidate.Writable || candidate.Node == "" || candidate.Node != candidate.Writer || candidate.Roster != local.Roster {
			continue
		}
		votes := 1
		for _, witness := range observations {
			if agreedWriter(candidate, witness) == candidate.Node {
				votes++
			}
		}
		if votes >= 2 {
			if writer != "" || votes <= len(member)/2 {
				return ""
			}
			writer = candidate.Node
		}
	}
	return writer
}

// rosterSettled reports whether the answers so far already decide writer: the
// local node and every answering member name it and at most one member is
// still silent, so no later answer can add a second agreed writer.
func rosterSettled(writer string, local orderedObservation, remotes []orderedObservation, silent int) bool {
	if writer == "" || silent > 1 || local.Writer != writer {
		return false
	}
	// A member still to answer may name another writer, so every answering
	// member must name this one. A reader ahead of the writer would be caught
	// by the final writer check, so a remote writer is settled only once
	// every member answered; a local writer already has its majority here.
	for _, remote := range remotes {
		if remote.Node != "" && remote.Writer != writer {
			return false
		}
	}
	return silent == 0 || local.Node == writer
}

// rosterWriterAgreed is the final writer check, applied to every answer the
// resolver collected. A remote writer must not lag the local authority or
// carry a different one at the local generation, and no answering reader may
// be ahead of it: such a reader saw a newer authority. Readers are compared
// with the writer only, so two readers of different generations both agree
// with a newer writer. The local writer is its own authority; readers ahead
// of it are compared with it the same way.
func rosterWriterAgreed(local orderedObservation, remotes []orderedObservation, writer string) bool {
	writerView := writerObservation(local, remotes, writer)
	if writerView.Node == "" {
		return false
	}
	if local.Node != writer && agreementRefusal(local, writerView) != "" {
		return false
	}
	for _, remote := range remotes {
		if remote.Node != "" && !remote.Writable && remote.Node != writer && remote.Writer == writer && agreementRefusal(remote, writerView) != "" {
			return false
		}
	}
	return true
}

// rosterObservations asks every other roster member at once and stops once the
// silent members cannot change the decision: one down member must not delay
// every public request by its timeout.
func (s *Server) rosterObservations(ctx context.Context, local orderedObservation, group orderedElectorate) []orderedObservation {
	roster := group.ids
	replies := make(chan orderedObservation, len(roster))
	peers := 0
	for _, peer := range roster {
		if peer == local.Node || group.dead[peer] {
			continue
		}
		peers++
		go func() {
			// Share only an in-flight observation. A down member must not occupy
			// every MeshD connection, including the live coordinator recheck.
			flight := s.ordered.witnesses.DoChan(peer, func() (any, error) {
				if !s.ordered.rosterPeer(peer) {
					return orderedObservation{}, nil
				}
				probe, cancel := context.WithTimeout(context.Background(), orderedWitnessTimeout)
				defer cancel()
				request := meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: "ordered-admission-v1"}
				raw, err := s.ordered.mesh.Send(probe, request)
				// Retry only a lost read of the named writer, never a dissenting observation.
				if err != nil && peer == local.Writer && probe.Err() == nil && s.ordered.rosterPeer(peer) {
					request.TaskID = newRequestTraceID()
					raw, err = s.ordered.mesh.Send(probe, request)
				}
				var remote orderedObservation
				if err != nil || json.Unmarshal(raw, &remote) != nil || remote.Node != peer {
					return orderedObservation{}, nil
				}
				return remote, nil
			})
			select {
			case result := <-flight:
				replies <- result.Val.(orderedObservation)
			case <-ctx.Done():
			}
		}()
	}
	var remotes []orderedObservation
	for silent := peers; silent > 0; silent-- {
		select {
		case remote := <-replies:
			remotes = append(remotes, remote)
		case <-ctx.Done():
			return remotes
		}
		if rosterSettled(agreeRosterWriter(local, remotes, roster), local, remotes, silent-1) {
			break
		}
	}
	return remotes
}

// OAuth discovery is built from configuration alone, so any node may serve it.
const (
	oauthResourceMetadataPath = "/.well-known/oauth-protected-resource"
	oauthServerMetadataPath   = "/.well-known/oauth-authorization-server"
)

func limitedAccessPath(path string) bool {
	const prefix = "/admin/api/client-access/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	_, failure := clientAccessIDFromPath(path, prefix)
	return failure == nil
}

// Restrict dispatch before the ordinary snapshot, bearer and tool gates.
// No caller-supplied read-only hint, execution reference or arbitrary script.
func (s *Server) independentRequest(r *http.Request) bool {
	if s.ordered == nil || s.ordered.mesh == nil || !s.authContinuityEnabled() {
		return false
	}
	if r.Method == http.MethodGet {
		if id, ok := strings.CutPrefix(r.URL.Path, "/mcp-relay/job/"); ok {
			handle, scoped, err := decodeOwnerHandle(id)
			if err != nil || !scoped && !validHandlePart(id) || (r.URL.RawQuery != "" && r.URL.RawQuery != "detail=full") {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if scoped && (handle.Kind != "task" || handle.OwnerID != s.localReadbackOwnerIDLocked()) {
				return false
			}
			job := s.shellJobs[id]
			return job != nil && job.ToolName == systemResourceSummaryTool && job.ReceiptTarget == "shell:"+job.Server &&
				s.localShellIdentityLocked(job.ReceiptTarget) != nil && s.relayJobs[id] == nil
		}
		return r.URL.Path == "/mcp" || r.URL.Path == "/servers" || r.URL.Path == oauthResourceMetadataPath || r.URL.Path == oauthServerMetadataPath || limitedAccessPath(r.URL.Path) && s.ordered.RosterState().Limited
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/mcp" && r.URL.Path != "/mcp-relay/call") {
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nilWriter{}, r.Body, 64<<10))
	var body map[string]any
	if err != nil || json.Unmarshal(raw, &body) != nil {
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if r.URL.Path == "/mcp" {
		switch body["method"] {
		case "initialize", "notifications/initialized", "server/discover", "tools/list":
			return true
		}
		return false
	}
	target, _ := body["target"].(string)
	args, ok := body["arguments"].(map[string]any)
	if len(body) != 3 || !ok || len(args) != 0 || body["tool"] != "system_resource_summary" || !strings.HasPrefix(target, "shell:") {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localShellIdentityLocked(target) != nil
}
