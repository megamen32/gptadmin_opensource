package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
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
	if o.mesh == nil || o.id == "" {
		return "", "mesh_view_unavailable"
	}
	raw, mirrorErr := os.ReadFile(o.statusFile)
	var mirror, live meshRoleView
	if mirrorErr == nil {
		mirrorErr = json.Unmarshal(raw, &mirror)
	}
	var liveErr error
	status, err := o.mesh.Status(ctx)
	if err != nil || status == nil {
		liveErr = errors.New("mesh status unavailable")
	} else if liveErr = json.Unmarshal(status["owners"], &live.Roles); liveErr == nil {
		liveErr = json.Unmarshal(status["alive_table"], &live.Candidates)
	}
	return trustedCoordinator(mirror, live, mirrorErr, liveErr, o.statusFresh(), o.id)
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

func (s *Server) orderedAdmission() orderedObservation {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	observation, _ := s.localAdmission(ctx)
	return observation
}

// localAdmission is what this node can state about the coordinator and its own
// authority, or why it cannot state anything yet.
func (s *Server) localAdmission(ctx context.Context) (orderedObservation, string) {
	writer, reason := s.ordered.liveWriterCause(ctx)
	if writer == "" {
		return orderedObservation{}, reason
	}
	if !s.authContinuityEnabled() {
		return orderedObservation{}, "local_authority_unavailable"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskRuntimeClosed || !s.authInitialized || s.authState.Pending || s.authState.Generation == 0 {
		return orderedObservation{}, "local_authority_unavailable"
	}
	return orderedObservation{
		Node: s.ordered.id, Writer: writer, Generation: s.authState.Generation,
		Digest: s.authState.Digest, Receipts: s.authState.ClientAccessDigest,
		Writable: writer == s.ordered.id && !s.authState.ReadOnly && s.authState.WriterID == s.authLocalID && s.authLocalID != "",
	}, ""
}

// Loopback nginx auth_request. The peer is configured by the operator, never
// inferred from reachability. No client body or credentials cross this RPC.
func (s *Server) orderedIngress(w http.ResponseWriter, r *http.Request) {
	writer, reason := s.ingressDecision(r)
	if writer == "" && s.ordered != nil && s.ordered.mesh != nil && s.authContinuityEnabled() {
		path, _, _ := strings.Cut(r.Header.Get("X-GPTAdmin-Original-URI"), "?")
		switch path {
		case "/mcp", "/mcp-relay/call", "/servers":
			writer, reason = "independent", ""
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
func (s *Server) ingressDecision(r *http.Request) (string, string) {
	peer := r.URL.Query().Get("peer")
	if s.ordered == nil || s.ordered.mesh == nil {
		return "", "observer_unavailable"
	}
	if peer == "" || peer == s.ordered.id {
		return "", "peer_not_configured"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	local, reason := s.localAdmission(ctx)
	if reason != "" {
		return "", reason
	}
	raw, err := s.ordered.mesh.Send(ctx, meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: "ordered-admission-v1"})
	var remote orderedObservation
	if err != nil || json.Unmarshal(raw, &remote) != nil {
		return "", "peer_unanswered"
	}
	if remote.Node != peer {
		return "", "peer_identity_mismatch"
	}
	if reason = agreementRefusal(local, remote); reason != "" {
		return "", reason
	}
	if s.ordered.liveWriter(ctx) != local.Writer {
		return "", "coordinator_changed"
	}
	return local.Writer, ""
}

// Restrict dispatch before the ordinary snapshot, bearer and tool gates.
// No caller-supplied read-only hint, execution reference or arbitrary script.
func (s *Server) independentRequest(r *http.Request) bool {
	if s.ordered == nil || s.ordered.mesh == nil || !s.authContinuityEnabled() {
		return false
	}
	if r.Method == http.MethodGet {
		return r.URL.Path == "/mcp" || r.URL.Path == "/servers"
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
