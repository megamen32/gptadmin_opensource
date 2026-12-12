package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// No file-only fallback for public routing: a stopped observer can leave a
// plausible winner behind. Require a fresh mirror and a matching live view.
func (o *orderedControl) liveWriter(ctx context.Context) string {
	if o.mesh == nil || o.id == "" || !o.statusFresh() {
		return ""
	}
	raw, err := os.ReadFile(o.statusFile)
	var mirror, live meshRoleView
	if err != nil || json.Unmarshal(raw, &mirror) != nil {
		return ""
	}
	status, err := o.mesh.Status(ctx)
	if err != nil || json.Unmarshal(status["owners"], &live.Roles) != nil || json.Unmarshal(status["alive_table"], &live.Candidates) != nil {
		return ""
	}
	writer := live.Roles["coordinator"].Owner
	if live.Candidates[o.id] == nil || live.Candidates[writer] == nil || writer != mirror.Roles["coordinator"].Owner {
		return ""
	}
	return writer
}

type orderedObservation struct {
	Node, Writer     string
	Digest, Receipts string
	Generation       uint64
	Writable         bool
}

func agreedWriter(a, b orderedObservation) string {
	if a.Node == "" || b.Node == "" || a.Node == b.Node || a.Writer != b.Writer || a.Writable == b.Writable || a.Generation == 0 || b.Generation == 0 {
		return ""
	}
	if !a.Writable {
		a, b = b, a
	}
	if a.Node != a.Writer || a.Generation < b.Generation {
		return ""
	}
	if a.Generation == b.Generation && (a.Digest != b.Digest || a.Receipts != b.Receipts) {
		return ""
	}
	return a.Node
}

func (s *Server) orderedAdmission() orderedObservation {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	writer := s.ordered.liveWriter(ctx)
	if writer == "" || !s.authContinuityEnabled() {
		return orderedObservation{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskRuntimeClosed || !s.authInitialized || s.authState.Pending || s.authState.Generation == 0 {
		return orderedObservation{}
	}
	return orderedObservation{
		Node: s.ordered.id, Writer: writer, Generation: s.authState.Generation,
		Digest: s.authState.Digest, Receipts: s.authState.ClientAccessDigest,
		Writable: writer == s.ordered.id && !s.authState.ReadOnly && s.authState.WriterID == s.authLocalID && s.authLocalID != "",
	}
}

// Loopback nginx auth_request. The peer is configured by the operator, never
// inferred from reachability. No client body or credentials cross this RPC.
func (s *Server) orderedIngress(w http.ResponseWriter, r *http.Request) {
	writer := s.ingressWriter(r)
	if writer == "" && s.ordered != nil && s.ordered.mesh != nil && s.authContinuityEnabled() {
		path, _, _ := strings.Cut(r.Header.Get("X-GPTAdmin-Original-URI"), "?")
		switch path {
		case "/mcp", "/mcp-relay/call", "/servers":
			writer = "independent"
		}
	}
	if writer == "" {
		w.WriteHeader(403)
		return
	}
	w.Header().Set("X-GPTAdmin-Writer", writer)
	w.WriteHeader(204)
}

func (s *Server) ingressWriter(r *http.Request) string {
	peer := r.URL.Query().Get("peer")
	if s.ordered == nil || s.ordered.mesh == nil || peer == "" || peer == s.ordered.id {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	local := s.orderedAdmission()
	if local.Writer == "" {
		return ""
	}
	raw, err := s.ordered.mesh.Send(ctx, meshcore.SendRequest{Peer: peer, Service: "gptadmin-control", TaskID: newRequestTraceID(), Body: "ordered-admission-v1"})
	var remote orderedObservation
	if err != nil || json.Unmarshal(raw, &remote) != nil || remote.Node != peer || agreedWriter(local, remote) == "" || s.ordered.liveWriter(ctx) != local.Writer {
		return ""
	}
	return local.Writer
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
