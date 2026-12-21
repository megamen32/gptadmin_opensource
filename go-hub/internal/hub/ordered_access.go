package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// One typed operation, never a proxy for arbitrary admin paths or headers.
type orderedAccess struct {
	Writer, Method, ID, Key, Operation string
	Authorization, Session             string
	Kind, Actor                        string
	Revision                           uint64
	RosterSerial                       uint64 `json:"roster_serial,omitempty"`
	Input                              clientAccessRequest
}
type orderedAccessReply struct {
	Status int
	Body   json.RawMessage
}
type orderedAccessContext struct{}

// Recheck the forwarded serial under the final writer gate, after auth lock waits.
func (o *orderedControl) rosterWriterAllowed(ctx context.Context, writer string) bool {
	roster := o.RosterState()
	serial, forwarded := ctx.Value(orderedAccessContext{}).(uint64)
	return !roster.Limited && roster.Allows(writer) && (!forwarded || serial == roster.Serial)
}

func (s *Server) routeOrderedAccess(w http.ResponseWriter, r *http.Request, id string, input clientAccessRequest, owner bindingOwner) bool {
	o := s.ordered
	if o == nil {
		return false
	}
	roster := o.RosterState()
	serial, forwarded := r.Context().Value(orderedAccessContext{}).(uint64)
	if (forwarded && serial != roster.Serial) || (roster.Limited && r.Method != http.MethodGet) {
		writeClientAccessFailure(w, accessChangeError(503, "roster_limited", "a fresh signed roster is required for access changes"), "")
		return true
	}
	if o.mesh == nil || roster.Limited {
		return false
	}
	writer := o.liveWriter(r.Context())
	if writer != "" && writer == o.id {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	unavailable := func() bool {
		writeClientAccessFailure(w, accessChangeError(503, "authority_unavailable", "writer unavailable; check operation status before retrying"), "")
		return true
	}
	if !roster.Allows(writer) || r.Context().Value(orderedAccessContext{}) != nil || r.Header.Get("X-GPTAdmin-Airlock-Identity") != "" {
		return unavailable()
	}
	q := r.URL.Query()
	cmd := orderedAccess{Writer: writer, Method: r.Method, ID: id, Key: q.Get("request_key"), Operation: q.Get("operation_id"), Input: input, Kind: owner.kind, Actor: owner.id, Revision: owner.revision}
	cmd.RosterSerial = roster.Serial
	if s.authenticatedAdminCookie(r) {
		cookie, err := r.Cookie(adminSessionCookieName)
		if err != nil {
			return unavailable()
		}
		cmd.Session = cookie.Value
	} else {
		cmd.Authorization = r.Header.Get("Authorization")
		if cmd.Authorization == "" {
			return unavailable()
		}
	}
	body := orderedJSON(cmd)
	if len(body) > 120<<10 {
		writeClientAccessFailure(w, accessChangeError(413, "request_too_large", "access request exceeds mesh limit"), "")
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return unavailable()
	}
	raw, err := o.mesh.Send(ctx, meshcore.SendRequest{Peer: writer, Service: "gptadmin-control", TaskID: fmt.Sprintf("access-%x", nonce), Body: json.RawMessage(body)})
	var reply orderedAccessReply
	if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Status < 200 || reply.Status > 599 || len(reply.Body) == 0 || o.liveWriter(r.Context()) != writer {
		return unavailable()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.Status)
	_, _ = w.Write(reply.Body)
	return true
}

func (s *Server) answerOrderedAccess(out io.Writer, peer string, raw []byte) {
	var cmd orderedAccess
	view := s.ordered.view()
	if _, ok := view.Candidates[peer]; !ok || peer == "" || len(raw) > 120<<10 || json.Unmarshal(raw, &cmd) != nil || cmd.Writer == "" || cmd.Writer != s.ordered.id || view.Roles["coordinator"].Owner != cmd.Writer {
		return
	}
	admitted := func() bool {
		roster := s.ordered.RosterState()
		return !roster.Limited && roster.Allows(peer) && cmd.RosterSerial == roster.Serial
	}
	if !admitted() {
		return
	}
	prefix := "/admin/api/client-access/"
	switch cmd.Method {
	case http.MethodGet, http.MethodPut:
	case http.MethodDelete:
		prefix = "/admin/api/clients/"
		cmd.Input.Revoke = true
	default:
		return
	}
	id, failure := clientAccessIDFromPath(url.PathEscape(cmd.ID), "")
	if failure != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), orderedAccessContext{}, cmd.RosterSerial), 3*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, cmd.Method, prefix+url.PathEscape(id), nil)
	if err != nil {
		return
	}
	r.URL.RawQuery = url.Values{"request_key": {cmd.Key}, "operation_id": {cmd.Operation}}.Encode()
	if cmd.Session != "" {
		r.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: cmd.Session})
	} else {
		r.Header.Set("Authorization", cmd.Authorization)
	}
	recorder := httptest.NewRecorder()
	// Reauthenticate on the writer. The sender's owner fields are only fences.
	s.authSnapshotGate(s.requireCtl(func(w http.ResponseWriter, r *http.Request) {
		control := s.ownerMayGrantFullInspection(r)
		s.mu.Lock()
		owner := s.bindingOwnerLocked(r, control)
		s.mu.Unlock()
		if owner.kind != cmd.Kind || owner.id != cmd.Actor || owner.revision != cmd.Revision || !s.ordered.coordinator() || !admitted() {
			writeClientAccessFailure(w, accessChangeError(403, "owner_changed", "owner or authority changed"), "")
			return
		}
		s.serveClientAccess(w, r, id, cmd.Input)
	})).ServeHTTP(recorder, r)
	if recorder.Body.Len() <= 120<<10 && json.Valid(recorder.Body.Bytes()) {
		_, _ = out.Write(orderedJSON(orderedAccessReply{recorder.Code, recorder.Body.Bytes()}))
	}
}
