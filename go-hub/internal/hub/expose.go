package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// expose_service gives an owner an HTTPS URL for a TCP/HTTP service running on
// any fleet host, like port forwarding in code-server. Every exposure gets its
// own origin (<port>-<host>-<id>.<base domain>) so the service can never act
// with the Hub's own origin or cookies. Private exposures (the default) are
// opened once through the Hub admin login and then keep a persistent,
// exposure-scoped cookie; public ones are open to everyone with the URL.

const (
	exposeToolName       = "expose_service"
	exposeAuthPath       = "/admin/expose-auth"
	exposeLoginPath      = "/_gptadmin/expose-login"
	exposeMaxTTL         = 86400
	exposeDefaultTTL     = 3600
	exposeCodeTTL        = 60 * time.Second
	exposeStreamOpPrefix = "expose_stream"
)

type exposeGrant struct {
	ID      string `json:"id"`
	Owner   string `json:"owner"`
	Target  string `json:"target"` // shell:<node>
	Host    string `json:"host"`   // address on that node, default 127.0.0.1
	Port    int    `json:"port"`
	Name    string `json:"name,omitempty"`
	Private bool   `json:"private"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	Revoked bool   `json:"revoked,omitempty"`
}

func (g exposeGrant) label() string {
	node := strings.TrimPrefix(g.Target, "shell:")
	slug := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(node))
	if len(slug) > 28 {
		slug = slug[:28]
	}
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "node"
	}
	return fmt.Sprintf("%d-%s-%s", g.Port, slug, g.ID)
}

type exposeState struct {
	Key        []byte                 `json:"key"`
	Grants     map[string]exposeGrant `json:"grants"`
	BaseDomain string                 `json:"base_domain,omitempty"`
}

type exposeStore struct {
	mu   sync.Mutex
	path string
	srv  *Server // optional: replicates state through the quorum authority store

	cacheAt        time.Time
	cacheState     exposeState
	cacheOK        bool
	lastLocal      []byte
	baseRetryAfter time.Time
}

const exposeAuthorityDomain, exposeAuthorityKey = "expose_service", "current"

var exposeBaseFromState atomic.Value // string; replicated base domain

// replicatedRead returns the quorum-committed exposure state when this node has
// a readable replica. Any failure means "no replica": callers fall back to the
// local file so ingress keeps serving (availability over consistency).
func (st *exposeStore) replicatedRead() (exposeState, bool) {
	var state exposeState
	if st.srv == nil || st.srv.quorumNode == nil {
		return state, false
	}
	if st.cacheOK && time.Since(st.cacheAt) < time.Second {
		return st.cacheState, true
	}
	img, err := st.srv.readQuorumAuthorityImageFor(map[string]string{exposeAuthorityDomain: exposeAuthorityKey})
	if err != nil {
		return state, false
	}
	raw := img.Values[exposeAuthorityDomain+"/"+exposeAuthorityKey]
	if len(raw) == 0 || json.Unmarshal(raw, &state) != nil || len(state.Key) != 32 {
		return exposeState{}, false
	}
	if state.Grants == nil {
		state.Grants = map[string]exposeGrant{}
	}
	st.cacheState, st.cacheAt, st.cacheOK = state, time.Now(), true
	// Keep the local file in step so a later quorum outage still serves it.
	if data, err := json.Marshal(state); err == nil && !bytes.Equal(data, st.lastLocal) {
		if writeAccessProfilesStateAtomic(st.path, data) == nil {
			st.lastLocal = data
		}
	}
	return state, true
}

func (st *exposeStore) read() (exposeState, error) {
	state, err := st.readLocalOrReplica()
	if err == nil && st.srv != nil && st.srv.ordered != nil {
		o := st.srv.ordered
		if err = overlayOrdered(o, "expose_route", state.Grants); err != nil {
			return state, err
		}
		rec, ok, e := o.Get(context.Background(), "expose_meta", "settings")
		if e != nil {
			return state, e
		}
		if ok {
			var meta exposeState
			if e = json.Unmarshal(rec.Value, &meta); e != nil {
				return state, e
			}
			state.Key = meta.Key
			state.BaseDomain = meta.BaseDomain
		}
	}
	if err == nil && state.BaseDomain != "" {
		exposeBaseFromState.Store(state.BaseDomain)
	}
	return state, err
}

func (st *exposeStore) readLocalOrReplica() (exposeState, error) {
	if rs, ok := st.replicatedRead(); ok {
		return rs, nil
	}
	var state exposeState
	data, err := os.ReadFile(st.path)
	if errors.Is(err, os.ErrNotExist) {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return state, err
		}
		return exposeState{Key: key, Grants: map[string]exposeGrant{}}, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil || len(state.Key) != 32 {
		return exposeState{}, errors.New("invalid expose state")
	}
	if state.Grants == nil {
		state.Grants = map[string]exposeGrant{}
	}
	return state, nil
}

func (st *exposeStore) write(state exposeState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if st.srv != nil {
		if err := st.srv.commitQuorumAuthorityState(exposeAuthorityDomain, exposeAuthorityKey, state); err != nil {
			// Fail open: the local copy still serves exposures on this node.
			log.Printf("expose state replication failed: %v", err)
		} else {
			st.cacheState, st.cacheAt, st.cacheOK = state, time.Now(), true
		}
	}
	if err := writeAccessProfilesStateAtomic(st.path, data); err != nil {
		return err
	}
	st.lastLocal = data
	if state.BaseDomain != "" {
		exposeBaseFromState.Store(state.BaseDomain)
	}
	return nil
}

// update runs fn on the state under the lock and persists it when fn returns nil.
func (st *exposeStore) update(fn func(*exposeState) error) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	state, err := st.read()
	if err != nil {
		return err
	}
	if st.srv != nil && st.srv.ordered != nil {
		o := st.srv.ordered
		if err := o.writable(); err != nil {
			return err
		}
		old := maps.Clone(state.Grants)
		previousDomain := state.BaseDomain
		if err := fn(&state); err != nil {
			return err
		}
		_, exists, err := o.Get(context.Background(), "expose_meta", "settings")
		if err != nil {
			return err
		}
		if !exists || previousDomain != state.BaseDomain {
			meta, err := json.Marshal(exposeState{Key: state.Key, BaseDomain: state.BaseDomain})
			if err != nil {
				return err
			}
			if _, err = o.Put(context.Background(), "expose_meta", "settings", meta, 0); err != nil {
				return err
			}
		}
		if err := writeOrderedChanges(o, "expose_route", old, state.Grants); err != nil {
			return err
		}
		if state.BaseDomain != "" {
			exposeBaseFromState.Store(state.BaseDomain)
		}
		return nil
	}
	if err := fn(&state); err != nil {
		return err
	}
	return st.write(state)
}

func (st *exposeStore) view() (exposeState, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	state, err := st.read()
	if err != nil {
		return state, err
	}
	if _, statErr := os.Stat(st.path); errors.Is(statErr, os.ErrNotExist) {
		// Persist the signing key at first use so cookies survive restarts.
		if err := st.write(state); err != nil {
			return state, err
		}
	}
	return state, nil
}

// live reports whether a grant may still serve: present, not revoked and not
// expired. An unreadable store answers false.
func (st *exposeStore) live(id string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	state, err := st.read()
	if err != nil {
		return false
	}
	g, ok := state.Grants[id]
	return ok && !g.Revoked && g.Expires > now.Unix()
}

type exposeRun struct {
	transport *http.Transport
	ctx       context.Context
	cancel    context.CancelFunc
}

type exposeRequest struct {
	Action  string `json:"action"`
	Target  string `json:"target"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Name    string `json:"name"`
	ID      string `json:"id"`
	Private *bool  `json:"private"`
	TTL     int64  `json:"ttl_seconds"`
	// BaseDomain sets the replicated wildcard domain once for the whole fleet.
	BaseDomain string `json:"base_domain"`
}

func exposeToolDefinition() map[string]any {
	return map[string]any{"name": exposeToolName,
		"description": "Get a working HTTPS URL for a service listening on any fleet host (like code-server port forwarding) and open it from any browser. create {target:'node-100', port:3000} returns url; private (default true) needs one Hub admin login, then a persistent per-exposure cookie; private:false is open to anyone with the URL. list and revoke {id} manage exposures. Expires after ttl_seconds (default 3600, max 86400).",
		"inputSchema": map[string]any{"type": "object", "required": []string{"action"}, "properties": map[string]any{
			"action":      map[string]any{"type": "string", "enum": []string{"create", "list", "revoke"}},
			"target":      map[string]any{"type": "string", "description": "Fleet host, e.g. node-100 or shell:node-100."},
			"port":        map[string]any{"type": "integer", "minimum": 1, "maximum": 65535},
			"host":        map[string]any{"type": "string", "description": "Loopback address on that host where the service listens; default 127.0.0.1. Only the host's own loopback addresses are allowed (127.0.0.0/8, ::1, localhost)."},
			"private":     map[string]any{"type": "boolean", "description": "Default true: require Hub admin login once per browser. false: open to everyone."},
			"name":        map[string]any{"type": "string"},
			"id":          map[string]any{"type": "string"},
			"ttl_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": exposeMaxTTL},
			"base_domain": map[string]any{"type": "string", "description": "Wildcard domain for exposure URLs; pass once, it is stored fleet-wide (replicated)."},
		}},
	}
}

func normalizeExposeDomain(v string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(v), "."))
}

// exposeBaseDomain prefers the replicated setting, then the per-node env.
func exposeBaseDomain() string {
	if v, _ := exposeBaseFromState.Load().(string); v != "" {
		return v
	}
	return normalizeExposeDomain(os.Getenv("GPTADMIN_EXPOSE_BASE_DOMAIN"))
}

func exposeScheme() string {
	if strings.EqualFold(os.Getenv("GPTADMIN_EXPOSE_SCHEME"), "http") {
		return "http"
	}
	return "https"
}

func (s *Server) exposeAudit(event string, fields map[string]any) {
	s.mu.Lock()
	s.addAuditLocked(event, fields)
	s.mu.Unlock()
}

func (s *Server) exposeForRequest(r *http.Request, args map[string]any) (map[string]any, int) {
	if r == nil || !profileAllowsTool(r, exposeToolName) {
		return fileShareFailure("expose_service requires an authorized caller", http.StatusForbidden)
	}
	raw, err := json.Marshal(args)
	var req exposeRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		return fileShareFailure("invalid expose_service arguments", http.StatusBadRequest)
	}
	owner := s.exposeOwner(r)
	now := s.now()
	switch req.Action {
	case "list":
		state, err := s.exposures.view()
		if err != nil {
			return fileShareFailure("expose storage unavailable", http.StatusServiceUnavailable)
		}
		out := []map[string]any{}
		for _, g := range state.Grants {
			if g.Owner == owner && !g.Revoked && g.Expires > now.Unix() {
				out = append(out, s.exposeReceipt(g))
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
		return map[string]any{"exposures": out}, http.StatusOK
	case "revoke":
		if req.ID == "" {
			return fileShareFailure("id is required", http.StatusBadRequest)
		}
		// Only a grant this caller owns is revoked, and only its run is
		// stopped: another owner's id answers "not found" and changes nothing.
		revoked := false
		err := s.exposures.update(func(st *exposeState) error {
			revoked = exposeRevoke(st, req.ID, owner)
			return nil
		})
		if err != nil {
			return fileShareFailure("expose storage unavailable", http.StatusServiceUnavailable)
		}
		if !revoked {
			return fileShareFailure("exposure not found", http.StatusNotFound)
		}
		s.stopExposeRun(req.ID)
		s.exposeAudit("expose_service.revoke", map[string]any{"id": req.ID, "owner": owner})
		return map[string]any{"id": req.ID, "status": "revoked"}, http.StatusOK
	case "create":
	default:
		return fileShareFailure("unknown expose_service action", http.StatusBadRequest)
	}
	if bd := normalizeExposeDomain(req.BaseDomain); bd != "" {
		if strings.ContainsAny(bd, "/\\:@ ?#") || !strings.Contains(bd, ".") {
			return fileShareFailure("invalid base_domain", http.StatusBadRequest)
		}
		if err := s.exposures.update(func(st *exposeState) error { st.BaseDomain = bd; return nil }); err != nil {
			return fileShareFailure("expose storage unavailable", http.StatusServiceUnavailable)
		}
	} else if env := normalizeExposeDomain(os.Getenv("GPTADMIN_EXPOSE_BASE_DOMAIN")); env != "" && exposeBaseDomain() == "" {
		_ = s.exposures.update(func(st *exposeState) error { st.BaseDomain = env; return nil })
	}
	base := exposeBaseDomain()
	if base == "" {
		return fileShareFailure("pass base_domain once (a wildcard-DNS/TLS domain routing *.<domain> to the Hub; it is stored fleet-wide) or set GPTADMIN_EXPOSE_BASE_DOMAIN to a wildcard-DNS/TLS domain that routes *.<domain> to this Hub", http.StatusServiceUnavailable)
	}
	node := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(req.Target), "shell:"), "file:")
	if node == "" || node != canonicalShellQueueName(node) || strings.ContainsAny(node, "/\\:") {
		return fileShareFailure("target must be a fleet host such as node-100", http.StatusBadRequest)
	}
	if req.Port < 1 || req.Port > 65535 {
		return fileShareFailure("port must be 1-65535", http.StatusBadRequest)
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	if strings.ContainsAny(host, "/\\@? #") {
		return fileShareFailure("invalid host", http.StatusBadRequest)
	}
	if refusal := exposeDestinationRefusal(host); refusal != "" {
		return fileShareFailure(refusal, http.StatusForbidden)
	}
	if req.TTL == 0 {
		req.TTL = exposeDefaultTTL
	}
	if req.TTL < 1 || req.TTL > exposeMaxTTL {
		return fileShareFailure("ttl_seconds must be 1-86400", http.StatusBadRequest)
	}
	target := "shell:" + node
	callArgs := map[string]any{"action": "create", "port": req.Port, "host": host}
	if err := authorizeToolAction(r, target, exposeToolName, callArgs); err != nil {
		return fileShareFailure(err.Error(), http.StatusForbidden)
	}
	if err := s.authorizeMCPConnectionOwner(r, target, exposeToolName, callArgs); err != nil {
		return fileShareFailure(err.Error(), http.StatusForbidden)
	}
	if response, blocked := s.approvalGate(r, target, exposeToolName, callArgs, firstString(args, "approval_id")); blocked {
		return response, http.StatusPreconditionRequired
	}
	if response, blocked := s.boundedAutonomousGate(r, target, exposeToolName, callArgs); blocked {
		return response, http.StatusTooManyRequests
	}
	s.mu.Lock()
	local := s.localExecutors[target] != nil
	s.mu.Unlock()
	if !local && s.nodeConns.get(target) == nil {
		return fileShareFailure("host "+node+" has no live node connection", http.StatusBadGateway)
	}
	private := true
	if req.Private != nil {
		private = *req.Private
	}
	id := strings.ToLower(rand.Text())[:12]
	grant := exposeGrant{ID: id, Owner: owner, Target: target, Host: host, Port: req.Port, Name: req.Name,
		Private: private, Created: now.Unix(), Expires: now.Add(time.Duration(req.TTL) * time.Second).Unix()}
	if len(grant.label()) > 63 {
		return fileShareFailure("host name too long for a DNS label", http.StatusBadRequest)
	}
	if err := s.exposures.update(func(st *exposeState) error {
		for k, g := range st.Grants { // drop long-dead entries
			if g.Expires < now.Unix()-86400 {
				delete(st.Grants, k)
			}
		}
		st.Grants[id] = grant
		return nil
	}); err != nil {
		return fileShareFailure("expose storage unavailable", http.StatusServiceUnavailable)
	}
	s.exposeAudit("expose_service.create", map[string]any{"id": id, "owner": owner, "target": target, "host": host, "port": req.Port, "private": private, "expires": grant.Expires})
	return s.exposeReceipt(grant), http.StatusOK
}

func (s *Server) exposeReceipt(g exposeGrant) map[string]any {
	link := exposeScheme() + "://" + g.label() + "." + exposeBaseDomain() + "/"
	next := "Open the url in a browser."
	if g.Private {
		next = "Open the url in a browser; the first visit asks for the Hub admin login, later visits keep a cookie until expiry."
	}
	return map[string]any{"id": g.ID, "url": link, "target": g.Target, "host": g.Host, "port": g.Port, "name": g.Name,
		"private": g.Private, "expires_at": time.Unix(g.Expires, 0).UTC(), "next_step": next}
}

func (s *Server) stopExposeRun(id string) {
	if v, ok := s.exposeRuns.LoadAndDelete(id); ok {
		run := v.(*exposeRun)
		run.cancel()
		run.transport.CloseIdleConnections()
	}
}

// exposeRevoke marks the caller's own grant revoked. Another owner's grant or
// an unknown id leaves the state untouched.
func exposeRevoke(st *exposeState, id, owner string) bool {
	g, ok := st.Grants[id]
	if !ok || g.Owner != owner {
		return false
	}
	g.Revoked = true
	st.Grants[id] = g
	return true
}

// exposeDestinationRefusal is the authorization rule for the destination
// address. A grant on one target covers only the services on that target's
// own loopback: any other address would use the target as a pivot into its
// network, which no target permission implies. The Hub cannot tell whether a
// remote address belongs to the target, so it admits loopback only.
func exposeDestinationRefusal(host string) string {
	if host == "" || strings.EqualFold(host, "localhost") {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ""
	}
	return "host must be a loopback address of the target (127.0.0.0/8, ::1 or localhost); other destinations are not allowed"
}

// exposeHostID extracts the exposure id from <port>-<host>-<id>.<base>.
func exposeHostID(host string) (string, string, bool) {
	base := exposeBaseDomain()
	if base == "" {
		return "", "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	label, ok := strings.CutSuffix(host, "."+base)
	if !ok || label == "" || strings.Contains(label, ".") {
		return "", "", false
	}
	i := strings.LastIndex(label, "-")
	if i < 0 || len(label)-i-1 != 12 || label[0] < '0' || label[0] > '9' || !strings.Contains(label[:i], "-") {
		return "", "", false
	}
	for _, c := range label[i+1:] {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return "", "", false
		}
	}
	// Only <port>-<host>-<id> labels belong to exposures; other names under
	// the same wildcard (for example the Hub's own staging host) pass through.
	return label[i+1:], label, true
}

// restoreBaseDomain makes saved exposure hosts recognizable on the first HTTP
// request after a restart. Read only metadata here: view would materialize local
// state and scan every ordered route even for requests to the Hub itself.
func (st *exposeStore) restoreBaseDomain() {
	if v, _ := exposeBaseFromState.Load().(string); v != "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if v, _ := exposeBaseFromState.Load().(string); v != "" {
		return
	}
	// Missing or unreadable metadata must not cause storage I/O on every
	// ordinary Hub request. Retry so newly available settings still recover.
	now := time.Now()
	if now.Before(st.baseRetryAfter) {
		return
	}
	st.baseRetryAfter = now.Add(time.Second)
	publish := func(raw []byte) bool {
		var meta struct {
			Key        []byte `json:"key"`
			BaseDomain string `json:"base_domain"`
		}
		if json.Unmarshal(raw, &meta) != nil || len(meta.Key) != 32 {
			return false
		}
		if meta.BaseDomain != "" {
			exposeBaseFromState.Store(meta.BaseDomain)
			st.baseRetryAfter = time.Time{}
		}
		return true
	}
	if st.srv != nil && st.srv.ordered != nil {
		rec, ok, err := st.srv.ordered.Get(context.Background(), "expose_meta", "settings")
		if err != nil {
			return
		}
		if ok {
			publish(rec.Value)
			return
		}
	}
	if st.srv != nil && st.srv.quorumNode != nil {
		img, err := st.srv.readQuorumAuthorityImageFor(map[string]string{exposeAuthorityDomain: exposeAuthorityKey})
		if err == nil && publish(img.Values[exposeAuthorityDomain+"/"+exposeAuthorityKey]) {
			return
		}
	}
	if raw, err := os.ReadFile(st.path); err == nil {
		publish(raw)
	}
}

func (s *Server) withExposeIngress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.exposures.restoreBaseDomain()
		if id, label, ok := exposeHostID(r.Host); ok {
			s.serveExpose(w, r, id, label)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) exposeMAC(state exposeState, purpose, payload string) string {
	mac := hmac.New(sha256.New, state.Key)
	_, _ = mac.Write([]byte(purpose + ":" + payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) exposeCookieValue(state exposeState, g exposeGrant) string {
	payload := g.ID + "." + strconv.FormatInt(g.Expires, 10)
	return payload + "." + s.exposeMAC(state, "cookie", payload)
}

// exposeViewerAllowed is the viewer check. Keeping it a single method lets a
// later profile or SSO model replace the cookie test without touching the proxy.
func (s *Server) exposeViewerAllowed(r *http.Request, state exposeState, g exposeGrant) bool {
	if !g.Private {
		return true
	}
	cookie, err := r.Cookie(exposureSessionCookieName)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(cookie.Value), []byte(s.exposeCookieValue(state, g)))
}

func exposeSafeNext(v string) string {
	if v == "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.ContainsAny(v, "\r\n\\") {
		return "/"
	}
	return v
}

func (s *Server) serveExpose(w http.ResponseWriter, r *http.Request, id, label string) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	state, err := s.exposures.view()
	if err != nil {
		http.Error(w, "exposure storage unavailable", http.StatusServiceUnavailable)
		return
	}
	g, ok := state.Grants[id]
	if !ok || g.Revoked || g.label() != label {
		http.NotFound(w, r)
		return
	}
	if g.Expires <= s.now().Unix() {
		s.stopExposeRun(id)
		http.Error(w, "this exposure has expired", http.StatusGone)
		return
	}
	if r.URL.Path == exposeLoginPath {
		s.exposeLogin(w, r, state, g)
		return
	}
	if !s.exposeViewerAllowed(r, state, g) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			hub := strings.TrimRight(firstNonEmpty(os.Getenv("HUB_PUBLIC_URL"), s.cfg.PublicOrigin), "/")
			if hub == "" {
				http.Error(w, "hub public origin is not configured", http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, hub+exposeAuthPath+"?id="+url.QueryEscape(id)+"&next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		http.Error(w, "login required", http.StatusUnauthorized)
		return
	}
	run := s.exposeRunFor(g)
	stripExposureCredentials(r)
	proxy := &httputil.ReverseProxy{
		Transport:     run.transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = net.JoinHostPort(g.Host, strconv.Itoa(g.Port))
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			if isSecureRequest(pr.In) || exposeScheme() == "https" {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "the exposed service is unreachable: "+exposeDialHint(err), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func exposeDialHint(err error) string {
	if errors.Is(err, context.Canceled) {
		return "request canceled"
	}
	return "nothing is listening there, or the host is offline"
}

func (s *Server) exposeLogin(w http.ResponseWriter, r *http.Request, state exposeState, g exposeGrant) {
	code := r.URL.Query().Get("code")
	parts := strings.Split(code, ".")
	if len(parts) != 4 || parts[0] != g.ID {
		http.Error(w, "invalid login code", http.StatusForbidden)
		return
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	payload := strings.Join(parts[:3], ".")
	if err != nil || exp < s.now().Unix() || !hmac.Equal([]byte(parts[3]), []byte(s.exposeMAC(state, "code", payload))) {
		http.Error(w, "invalid or expired login code", http.StatusForbidden)
		return
	}
	if _, used := s.exposeCodes.LoadOrStore(code, exp); used {
		http.Error(w, "login code already used", http.StatusForbidden)
		return
	}
	s.exposeCodes.Range(func(k, v any) bool { // forget codes that can no longer verify
		if v.(int64) < s.now().Unix() {
			s.exposeCodes.Delete(k)
		}
		return true
	})
	http.SetCookie(w, &http.Cookie{Name: exposureSessionCookieName, Value: s.exposeCookieValue(state, g), Path: "/",
		Expires: time.Unix(g.Expires, 0), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, exposeSafeNext(r.URL.Query().Get("next")), http.StatusFound)
}

// exposeAuthHTTP runs on the Hub origin: it requires a real admin login and
// hands the browser a short-lived one-time code for the exposure origin.
func (s *Server) exposeAuthHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authenticatedAdminCookie(r) {
		http.Redirect(w, r, "/admin/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	state, err := s.exposures.view()
	g, ok := state.Grants[r.URL.Query().Get("id")]
	if err != nil || !ok || g.Revoked || !g.Private || g.Expires <= s.now().Unix() {
		http.NotFound(w, r)
		return
	}
	nonce := strings.ToLower(rand.Text())[:16]
	payload := g.ID + "." + strconv.FormatInt(s.now().Add(exposeCodeTTL).Unix(), 10) + "." + nonce
	code := payload + "." + s.exposeMAC(state, "code", payload)
	dest := exposeScheme() + "://" + g.label() + "." + exposeBaseDomain() + exposeLoginPath + "?code=" + url.QueryEscape(code) + "&next=" + url.QueryEscape(exposeSafeNext(r.URL.Query().Get("next")))
	http.Redirect(w, r, dest, http.StatusFound)
}

func (s *Server) exposeRunFor(g exposeGrant) *exposeRun {
	if v, ok := s.exposeRuns.Load(g.ID); ok {
		return v.(*exposeRun)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(g.Expires, 0))
	run := &exposeRun{ctx: ctx, cancel: cancel}
	addr := net.JoinHostPort(g.Host, strconv.Itoa(g.Port))
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	run.transport = &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4, MaxConnsPerHost: 16, IdleConnTimeout: 20 * time.Second,
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			// The router read this copy before the run existed. A revoke or an
			// expiry since then must not open a stream from the old copy.
			if !s.exposures.live(g.ID, s.now()) {
				return nil, errors.New("exposure revoked, expired or unavailable")
			}
			s.mu.Lock()
			local := s.localExecutors[g.Target] != nil
			s.mu.Unlock()
			if local {
				return dialer.DialContext(dctx, "tcp", addr)
			}
			owner := s.nodeConns.get(g.Target)
			if owner == nil {
				return nil, errors.New("executor disconnected")
			}
			return s.exposeRemoteDial(dctx, run.ctx, owner, addr)
		}}
	actual, loaded := s.exposeRuns.LoadOrStore(g.ID, run)
	if loaded {
		cancel()
		return actual.(*exposeRun)
	}
	return run
}

func (s *Server) exposeRemoteDial(dctx, lifetime context.Context, owner *nodeConn, addr string) (net.Conn, error) {
	waiting := &fileShareRendezvous{target: owner.name, ctx: lifetime, conn: make(chan net.Conn)}
	ticket := rand.Text()
	s.fileShareStreams.Store(ticket, waiting)
	defer s.fileShareStreams.Delete(ticket)
	if err := owner.write(nodeConnFrame{Op: exposeStreamOpPrefix, ID: ticket, Endpoint: addr}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case conn := <-waiting.conn:
		return conn, nil
	case <-dctx.Done():
		return nil, dctx.Err()
	case <-owner.done:
		return nil, errors.New("executor disconnected")
	case <-timer.C:
		return nil, errors.New("executor did not attach the stream")
	}
}

// attachExposeStream runs on the node: it opens the TCP connection to the
// service and bridges it to the Hub through the attached websocket.
func (s *Server) attachExposeStream(ctx context.Context, writer, key string, client *http.Client, ticket, addr string) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return
	}
	backend, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	defer backend.Close()
	endpoint, err := url.Parse(nodeConnDialURL(writer))
	if err != nil || endpoint.Host == "" {
		return
	}
	endpoint.Path = fileShareAttachPath
	ws, _, err := websocket.Dial(ctx, endpoint.String(), &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, "X-GPTAdmin-File-Stream": {ticket}},
	})
	if err != nil {
		return
	}
	tunnel := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer tunnel.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(backend, tunnel); done <- struct{}{} }()
	go func() { _, _ = io.Copy(tunnel, backend); done <- struct{}{} }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) exposeOwner(r *http.Request) string {
	owner := s.actorForRequest(r)
	if caller := taskCallerFromRequest(r); caller != nil {
		owner = sha256Hex([]byte(caller.ClientID + "\x00" + caller.TokenID + "\x00" + caller.Subject + "\x00" + caller.ProfileID))
	}
	return owner
}

// attachNodeStream serves one stream ticket; expose tickets carry "@host:port".
func (s *Server) attachNodeStream(ctx context.Context, writer, key string, client *http.Client, spec string) {
	if ticket, addr, ok := strings.Cut(spec, "@"); ok {
		s.attachExposeStream(ctx, writer, key, client, ticket, addr)
		return
	}
	s.attachFileShareStream(ctx, writer, key, client, spec)
}

func exposeDiscoveryQuery(query string) bool {
	switch strings.ToLower(strings.TrimSpace(query)) {
	case "expose", "expose service", "open port", "port forward", "service url", "web preview":
		return true
	}
	return false
}
