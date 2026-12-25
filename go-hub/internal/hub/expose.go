package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/megamen32/gptadmin/bezhook/publisher"
	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// expose_service gives an owner an HTTPS URL for a TCP/HTTP service running on
// any fleet host, like port forwarding in code-server. Every exposure gets its
// own origin (<port>-<host>-<id>.<base domain>) so the service can never act
// with the Hub's own origin or cookies. Private exposures (the default) are
// opened once through the Hub admin login and then keep a persistent,
// exposure-scoped cookie; public ones are open to everyone with the URL.

const (
	exposeToolName       = publisher.ToolName
	exposeAuthPath       = publisher.AuthPath
	exposeLoginPath      = publisher.LoginPath
	exposeStreamOpPrefix = "expose_stream"
)

type exposeGrant = publisher.Grant
type exposeState = publisher.State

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
		changes, err := orderedChanges("expose_route", old, state.Grants)
		if err != nil {
			return err
		}
		if !exists || previousDomain != state.BaseDomain {
			meta, err := json.Marshal(exposeState{Key: state.Key, BaseDomain: state.BaseDomain})
			if err != nil {
				return err
			}
			changes = append(changes, quorum.Mutation{Namespace: "expose_meta", Key: "settings", Record: quorum.Record{Value: meta}})
		}
		if err := commitOrderedChanges(o, changes); err != nil {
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
	return ok && publisher.Live(g, now.Unix())
}

func exposeToolDefinition() map[string]any { return publisher.ToolDefinition() }

func normalizeExposeDomain(v string) string { return publisher.NormalizeDomain(v) }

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
	s.dropDeadTunnels()
	return publisher.Dispatch(args, publisher.Adapters{
		Adapter: s.exposeAdapter, Open: s.openExposeTunnel,
		Owner: s.exposeOwner(r), Now: s.now(), BaseDomain: exposeBaseDomain(), Scheme: exposeScheme(),
		NewID:         func() string { return strings.ToLower(rand.Text())[:12] },
		CanonicalNode: canonicalShellQueueName, View: s.exposures.view, Update: s.exposures.update,
		Failure: fileShareFailure, Audit: s.exposeAudit, Stop: s.stopExposeRun,
		Authorize: func(target string, callArgs map[string]any) (map[string]any, int) {
			if s.publishRoute(target) == "disabled" {
				return fileShareFailure("publishing is turned off for this machine: preferred_slots.publish is disabled", http.StatusForbidden)
			}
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
			return nil, 0
		},
		Available: func(target string) bool {
			s.mu.Lock()
			local := s.localExecutors[target] != nil
			s.mu.Unlock()
			return local || s.nodeConns.get(target) != nil
		},
	})
}

func (s *Server) stopExposeRun(id string) {
	s.exposeRuntime.Stop(id)
	s.exposeTunnels.stop(id)
}

// exposeHostID extracts the exposure id from <port>-<host>-<id>.<base>.
func exposeHostID(host string) (string, string, bool) {
	return publisher.HostID(host, exposeBaseDomain())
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
	return s.exposeRuntime.Ingress(next, s.exposeIngressAdapters())
}

// exposeAuthHTTP runs on the Hub origin: it requires a real admin login and
// hands the browser a short-lived one-time code for the exposure origin.
func (s *Server) exposeAuthHTTP(w http.ResponseWriter, r *http.Request) {
	s.exposeRuntime.AuthHTTP(w, r, s.exposeIngressAdapters())
}

func (s *Server) exposeIngressAdapters() publisher.IngressAdapters {
	return publisher.IngressAdapters{
		RestoreDomain: s.exposures.restoreBaseDomain, BaseDomain: exposeBaseDomain, Scheme: exposeScheme,
		Origin: func() string { return firstNonEmpty(os.Getenv("HUB_PUBLIC_URL"), s.cfg.PublicOrigin) },
		Now:    s.now, Nonce: func() string { return strings.ToLower(rand.Text())[:16] },
		View: s.exposures.view, Live: s.exposures.live, IsAdmin: s.authenticatedAdminCookie,
		IsSecure: isSecureRequest, AdminCookieName: adminSessionCookieName,
		IsLocal: func(target string) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.localExecutors[target] != nil
		},
		RemoteDial: func(ctx, lifetime context.Context, target, addr string) (net.Conn, error) {
			owner := s.nodeConns.get(target)
			if owner == nil {
				return nil, errors.New("executor disconnected")
			}
			return s.exposeRemoteDial(ctx, lifetime, owner, addr)
		},
	}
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

func exposeDiscoveryQuery(query string) bool { return publisher.DiscoveryQuery(query) }
