package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const catalogIndexHeader = "X-GPTAdmin-Catalog-Index"

const nodePeerHopHeader = "X-Gptadmin-Node-Hop"

type nodePeerRoute struct {
	private   bool
	NodeID    string `json:"node_id,omitempty"`
	URL       string `json:"url"`
	ConnectTo string `json:"connect_to,omitempty"`
	// LocalID pins the route to a previously approved shell identity.
	LocalID          string `json:"-"`
	LocalFingerprint string `json:"-"`
	CatalogFresh     bool   `json:"-"`
	OutboundWS       bool   `json:"-"`
}

type remoteJobOwner struct {
	Target   string
	Endpoint string
	Recorded time.Time
}

const remoteJobOwnerTTL = 30 * time.Minute

func (s *Server) rememberRemoteJobOwner(receipt map[string]json.RawMessage) {
	var jobID, target, endpoint string
	if raw := receipt["job_id"]; raw != nil {
		_ = json.Unmarshal(raw, &jobID)
	}
	if raw := receipt["owner_target"]; raw != nil {
		_ = json.Unmarshal(raw, &target)
	}
	if raw := receipt["owner_endpoint"]; raw != nil {
		_ = json.Unmarshal(raw, &endpoint)
	}
	if jobID == "" || !strings.HasPrefix(target, "shell:") || endpoint == "" {
		return
	}
	s.mu.Lock()
	if s.remoteJobOwners == nil {
		s.remoteJobOwners = map[string]remoteJobOwner{}
	}
	s.remoteJobOwners[jobID] = remoteJobOwner{Target: target, Endpoint: endpoint, Recorded: time.Now()}
	s.mu.Unlock()
}

// forwardRememberedRemoteJob reads a receipt from the owner recorded when an
// upstream call returned a background job. The endpoint is only a consistency
// pin; the actual destination is always the enrolled node peer route.
func (s *Server) forwardRememberedRemoteJob(w http.ResponseWriter, r *http.Request, jobID string, detail string, ack bool) bool {
	s.mu.Lock()
	owner, ok := s.remoteJobOwners[jobID]
	route, routed := s.nodePeerRouteLocked(owner.Target)
	meshPeer := s.meshCommandPeerLocked(owner.Target)
	if ok && time.Since(owner.Recorded) > remoteJobOwnerTTL {
		delete(s.remoteJobOwners, jobID)
		ok = false
	}
	s.mu.Unlock()
	if !ok || !routed || route.URL != owner.Endpoint {
		return false
	}
	path := "/mcp-relay/job/" + url.PathEscape(jobID)
	query := url.Values{}
	if detail != "" {
		query.Set("detail", detail)
	}
	if ack {
		query.Set("ack", "true")
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	newRequest := func(origin string) *http.Request {
		request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, origin+path, nil)
		if err != nil {
			return nil
		}
		request.Header.Set("Authorization", r.Header.Get("Authorization"))
		request.Header.Set(nodePeerHopHeader, "1")
		return request
	}
	if meshPeer != "" {
		if request := newRequest(meshPeerOrigin); request != nil {
			// A receipt read may be repeated over HTTPS after any mesh failure.
			if response, err := s.meshRouter.Do(request, meshPeer, s.nodePeerClient.Timeout, func() {}); err == nil && writeRemoteJob(w, response) {
				return true
			}
		}
	}
	request := newRequest(route.URL)
	if request == nil {
		return false
	}
	client := s.nodePeerClient
	if route.ConnectTo != "" {
		s.mu.Lock()
		client = s.nodePeerPinnedClients[route]
		if client == nil {
			client = newPinnedNodePeerClient(s.cfg.DefaultTimeout+10*time.Second, route)
			s.nodePeerPinnedClients[route] = client
		}
		s.mu.Unlock()
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	return writeRemoteJob(w, response)
}

// writeRemoteJob writes nothing unless the owner's whole answer arrived.
func writeRemoteJob(w http.ResponseWriter, response *http.Response) bool {
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil || len(data) > 64<<20 {
		return false
	}
	for _, name := range []string{"WWW-Authenticate", "MCP-Protocol-Version"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(data)
	return true
}

// One pool per logical origin and physical IP. The standard TLS transport
// verifies the URL hostname, independent of this TCP-only address override.
func newPinnedNodePeerClient(timeout time.Duration, route nodePeerRoute) *http.Client {
	client := newNodePeerClient(timeout)
	transport := client.Transport.(*http.Transport)
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(route.ConnectTo, port))
	}
	return client
}

func newNodePeerClient(timeout time.Duration) *http.Client {
	if timeout < 20*time.Second {
		timeout = 20 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Routes are operator configuration, never caller-selected URLs. They confer
// no authority: the destination must independently accept the original bearer.
func parseNodePeers(raw string) (map[string]nodePeerRoute, error) {
	peers := map[string]nodePeerRoute{}
	if strings.TrimSpace(raw) == "" {
		return peers, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("GPTADMIN_NODE_PEERS must be a JSON object of shell targets and origins")
	}
	for target, entry := range entries {
		var route nodePeerRoute
		if json.Unmarshal(entry, &route.URL) != nil {
			decoder := json.NewDecoder(bytes.NewReader(entry))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&route); err != nil {
				return nil, fmt.Errorf("invalid node peer route for %q", target)
			}
		}
		origin := route.URL
		name := strings.TrimPrefix(target, "shell:")
		if !strings.HasPrefix(target, "shell:") || name == "" || name != canonicalShellQueueName(name) || strings.ContainsAny(name, "/\\") {
			return nil, fmt.Errorf("invalid node peer target %q", target)
		}
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
			return nil, fmt.Errorf("node peer %q requires an http(s) origin without credentials, path, query or fragment", target)
		}
		if route.ConnectTo != "" {
			ip := net.ParseIP(route.ConnectTo)
			if u.Scheme != "https" || ip == nil {
				return nil, fmt.Errorf("node peer %q connect_to requires HTTPS and a literal IP", target)
			}
			route.ConnectTo = ip.String()
		}
		route.URL = strings.TrimSuffix(origin, "/")
		peers[target] = route
	}
	return peers, nil
}

// forwardNodePeerCall runs before any local enqueue/idempotency reservation.
// Receipts remain at the destination. A failed delivery is not retried here:
// the caller can inspect/retry the SAME key directly at the explicit owner.
func (s *Server) forwardNodePeerCall(w http.ResponseWriter, r *http.Request, target string, body []byte) bool {
	return s.forwardNodePeerRequest(w, r, target, body, "/mcp-relay/call")
}

func nodePeerJobTool(name string) bool {
	return name == "job" || name == "get_mcp_job" || name == "getMcpJob"
}

// A receipt hint selects an enrolled executor, never an arbitrary URL. No job
// index is replicated and no peer is searched when the owner is unknown.
func (s *Server) routeNodePeerJob(w http.ResponseWriter, r *http.Request, args map[string]any, body []byte) bool {
	if !legacyJobTarget(args) && (r.Header.Get(nodePeerHopHeader) == "" || lookupHint(args) != (ownerHint{})) {
		return false
	}
	rawTarget, hinted := args["owner_target"]
	if !hinted && r.Header.Get(nodePeerHopHeader) == "" {
		return false // Existing local job reads retain their contract.
	}
	fail := func(status int, detail string) bool {
		var envelope map[string]json.RawMessage
		_ = json.Unmarshal(body, &envelope)
		rpc := map[string]any{"code": -32000, "message": detail}
		switch status {
		case http.StatusNotFound:
			rpc = readMissing.rpc()
		case http.StatusServiceUnavailable:
			rpc = readOffline.rpc()
		}
		writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": envelope["id"], "error": rpc})
		return true
	}
	target, ok := rawTarget.(string)
	if ok {
		if childReceipt, allowed := s.childSchemaHintAllowed(r, firstString(args, "id", "job_id"), target); childReceipt {
			if !allowed {
				return fail(http.StatusForbidden, "receipt hint does not match an authorized child schema owner")
			}
			return false // Local exact child receipt; never search peers by child ID.
		}
	}
	name := strings.TrimPrefix(target, "shell:")
	if !ok || !strings.HasPrefix(target, "shell:") || name == "" || name != canonicalShellQueueName(name) || strings.ContainsAny(name, "/\\") {
		return fail(http.StatusBadRequest, "owner_target must identify an explicit shell executor")
	}
	jobID := firstString(args, "id", "job_id")
	if jobID == "" {
		return fail(http.StatusBadRequest, "job id is required")
	}
	// The hint selects transport only. A paired surface grant may reach its
	// owner, which must validate the persisted original target and caller.
	transportAllowed := profileAllowsTarget(r, target)
	if !transportAllowed {
		s.mu.Lock()
		for _, surface := range []string{"file:" + name, "control:" + name} {
			if agent, exists := s.exposedAgentByIDLocked(surface); exists && firstString(agent.Meta, "backing_server_id") == target && profileAllowsTarget(r, surface) {
				transportAllowed = true
			}
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	err := s.refreshTaskRecordsLocked(jobID)
	local := s.localExecutors[target] != nil
	enrolled := local
	if agent := s.agents[target]; agent != nil {
		// A persisted relay receipt can belong to an approved queued shell,
		// whose enrollment survives a Hub restart without an in-process pin.
		enrolled = (agent.Kind == "shell" || agent.Kind == "virtual_shell") && truthy(agent.Meta["approved"])
	}
	job := s.shellJobs[jobID]
	relay := s.relayJobs[jobID]
	// Snapshot authorization metadata under the same lock as owner lookup.
	receiptTarget := target
	var receiptCaller *taskCaller
	var receiptACL *filesystemACLPolicy
	if relay == nil && job != nil {
		if job.ReceiptTarget != "" {
			receiptTarget = job.ReceiptTarget
		}
		if job.Caller != nil {
			copy := *job.Caller
			receiptCaller = &copy
		}
		receiptACL = cloneFilesystemACLPolicy(job.FilesystemACL)
	}
	jobExists := job != nil || relay != nil
	owned := job != nil && "shell:"+job.Server == target
	if relay != nil {
		// The local job reader returns relay receipts before shell receipts.
		// Validate that same record, including when both maps contain the ID.
		owned = relay.AgentID == target
	}
	s.mu.Unlock()
	if err != nil {
		return fail(http.StatusServiceUnavailable, "task state unavailable")
	}
	if jobExists {
		if relay == nil && job != nil {
			if !profileAllowsTarget(r, receiptTarget) || s.authorizeTaskReceipt(r, receiptCaller, receiptACL) != nil {
				return fail(http.StatusForbidden, "task receipt is not available to this MCP client")
			}
		} else if !profileAllowsTarget(r, target) {
			return fail(http.StatusForbidden, "access profile denies the receipt owner target")
		}
		// A supplied hint must never override a locally stored job's owner.
		if !enrolled || !owned {
			return fail(http.StatusNotFound, "job does not belong to the requested local executor")
		}
		return false
	}
	if !transportAllowed {
		return fail(http.StatusForbidden, "access profile denies the receipt owner target")
	}
	if local {
		return fail(http.StatusNotFound, "unknown job at requested owner")
	}
	if s.forwardNodePeerRequest(w, r, target, body, "/mcp") {
		return true
	}
	return fail(http.StatusServiceUnavailable, "receipt owner has no active route")
}

// finalizeNodePeerReceipt applies the owner metadata contract shared by the
// HTTP-dial and live-connection delivery paths. It returns nil when the
// payload is not a JSON object receipt.
func finalizeNodePeerReceipt(endpoint, target, origin string, data []byte) []byte {
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(data, &receipt); err != nil || receipt == nil {
		return nil
	}
	receipt["owner_target"], _ = json.Marshal(target)
	receipt["owner_endpoint"], _ = json.Marshal(origin)
	if endpoint == "/mcp" && receipt["result"] != nil {
		var result map[string]json.RawMessage
		if json.Unmarshal(receipt["result"], &result) == nil && result != nil {
			meta := map[string]json.RawMessage{}
			_ = json.Unmarshal(result["_meta"], &meta)
			if meta == nil {
				meta = map[string]json.RawMessage{}
			}
			meta["owner_target"] = receipt["owner_target"]
			meta["owner_endpoint"] = receipt["owner_endpoint"]
			result["_meta"], _ = json.Marshal(meta)
			receipt["result"], _ = json.Marshal(result)
		}
	}
	out, _ := json.Marshal(receipt)
	return out
}

// Both consumer protocols use this transport; each destination keeps its own
// admission, approval and queue path. MCP is never converted to a CTL call.
func (s *Server) forwardNodePeerRequest(w http.ResponseWriter, r *http.Request, target string, body []byte, endpoint string) bool {
	target = strings.TrimSpace(target)
	s.mu.Lock()
	queueTarget := target
	local := s.localExecutors[target] != nil
	if !local {
		// Child MCPs and paired file/control surfaces share their catalogued
		// shell owner. Resolve ownership from the registry, not the call body.
		if agent, ok := s.exposedAgentByIDLocked(target); ok {
			if isChildMCPAgent(agent) {
				queueTarget = firstString(agent.Meta, "parent_server_id")
			} else if agent.Kind == "virtual_file" || agent.Kind == "virtual_control" {
				if backing := firstString(agent.Meta, "backing_server_id"); strings.HasPrefix(backing, "shell:") {
					queueTarget = backing
				}
			}
			local = s.localExecutors[queueTarget] != nil
		}
	}
	// Transport, mesh proof, drain admission and receipt ownership all belong
	// to the enrolled parent executor. Keep the original public target in body
	// so the destination still authorizes and dispatches that exact surface.
	target = queueTarget
	route, routed := s.nodePeerRouteLocked(target)
	meshPeer := s.meshCommandPeerLocked(target)
	approved := local || routed || meshPeer != "" || s.nodeConns.get(target) != nil
	if a := s.agents[target]; a != nil && truthy(a.Meta["approved"]) {
		approved = true
	}
	var pinned *http.Client
	if routed && route.ConnectTo != "" {
		if pinned = s.nodePeerPinnedClients[route]; pinned == nil {
			pinned = newPinnedNodePeerClient(s.cfg.DefaultTimeout+10*time.Second, route)
			s.nodePeerPinnedClients[route] = pinned
		}
	}
	s.mu.Unlock()
	origin := route.URL
	var requestEnvelope map[string]any
	if endpoint == "/mcp" {
		_ = json.Unmarshal(body, &requestEnvelope)
	}
	readingJob := endpoint == ownerReadPath || endpoint == "/mcp" && firstString(requestEnvelope, "method") == "tools/call" && nodePeerJobTool(firstString(mapValue(requestEnvelope["params"]), "name"))
	fail := func(status int, detail string, unknown bool) {
		s.writeNodePeerFailure(w, target, origin, endpoint, body, status, detail, unknown)
	}
	if s.nodePeersErr != nil {
		fail(http.StatusServiceUnavailable, "invalid node peer configuration", false)
		return true
	}
	// A forwarded request may only execute at its actual local owner. Check
	// this before the unapproved fallback to prevent an unknown child from
	// entering a legacy queue or being routed a second time.
	if r.Header.Get(nodePeerHopHeader) != "" && !local {
		fail(http.StatusLoopDetected, "peer destination does not own the requested local executor", false)
		return true
	}
	// Do not pick a newly appeared route after an unverified snapshot. Its
	// next request can observe enrollment; this request performs no dispatch.
	if !approved && (s.meshCore != nil || s.meshCoreErr != nil) {
		return false
	}
	// Authorization and registry ownership remain at this product edge. The
	// shared core verifies the exact owner before any enqueue or network write.
	if approved && (s.meshCoreErr != nil || s.meshCore.Verify(r.Context(), strings.TrimPrefix(target, "shell:")) != nil) {
		fail(http.StatusServiceUnavailable, "shared mesh core unavailable", false)
		return true
	}
	// A static route can never replace the process's pinned local executor.
	if local {
		return false
	}
	// Schema reads never create durable tasks and must reach the owner directly.
	if !readingJob && (endpoint == "/mcp-relay/call" || endpoint == "/mcp") {
		useQueue, err := s.quorumExecutorUsesLeaderQueue(r.Context(), queueTarget)
		if err != nil {
			fail(http.StatusServiceUnavailable, err.Error(), false)
			return true
		}
		if useQueue {
			if r.Header.Get("Authorization") == "" {
				fail(http.StatusUnauthorized, "node peer calls require the original bearer credential", false)
				return true
			}
			return false
		}
	}
	if !routed && meshPeer == "" && s.nodeConns.get(target) == nil {
		return false
	}
	if r.Header.Get("Authorization") == "" {
		fail(http.StatusUnauthorized, "node peer calls require the original bearer credential", false)
		return true
	}
	// Drain boundary: relayed submissions are rejected before the outbound
	// request exists; receipt reads (readingJob) stay available.
	releaseSubmission := func() {}
	if !readingJob {
		var admitted bool
		if releaseSubmission, admitted = s.beginNodeSubmission(target, ""); !admitted {
			s.writeNodeDrainFailure(w, endpoint, body, target, origin)
			return true
		}
	}
	defer releaseSubmission()
	// A physical voter can retain an earlier writer's ordinary reader slot.
	// Send catalog reads to its enrolled private listener with a Raft fence.
	var catalogPeer string
	if endpoint == "/mcp-relay/tools" && s.quorumControlOnly() && s.quorumNode != nil && s.quorumPrivateTLS != nil {
		s.mu.Lock()
		owner, err := s.executorEnrollmentLocked(target)
		s.mu.Unlock()
		if err != nil {
			fail(http.StatusServiceUnavailable, err.Error(), false)
			return true
		}
		if owner != nil && owner.voter {
			catalogPeer = owner.NodeID
		}
	}
	// The mesh route is tried first. It falls through only while the owner has
	// not received a byte, so the routes below never repeat a command.
	if catalogPeer == "" && meshPeer != "" && s.forwardOverMesh(w, r, meshPeer, target, origin, body, endpoint, readingJob) {
		return true
	}
	// The live outbound connection wins over the advertised-origin dial:
	// it reaches members behind NAT or with unreachable origins. A frame
	// that was actually written is never retried over HTTP — the call may
	// already have executed at the owner.
	if catalogPeer == "" && s.forwardOverNodeConn(w, r, target, origin, body, endpoint, readingJob) {
		return true
	}
	if route.OutboundWS && !readingJob && endpoint != "/mcp-relay/tools" {
		fail(http.StatusServiceUnavailable, "executor WebSocket is reconnecting", false)
		return true
	}
	if !routed && catalogPeer == "" {
		return false
	}
	failure := func(detail string) {
		if readingJob {
			detail = strings.TrimSuffix(detail, "; execution outcome may be unknown")
		}
		fail(http.StatusBadGateway, detail, !readingJob)
	}
	upstream, err := s.newNodePeerUpstream(r, origin+endpoint, target, body, endpoint)
	if err != nil {
		failure("cannot construct node peer request")
		return true
	}
	// The owner reauthorizes; the ingress must not hold auth sync during delivery.
	releaseAuthAdmission(r)
	client := s.nodePeerClient
	if route.ConnectTo != "" {
		client = pinned
	}
	if catalogPeer != "" {
		if err := s.quorumNode.VerifyLeader(r.Context()); err != nil {
			fail(http.StatusServiceUnavailable, "catalog leader verification failed", false)
			return true
		}
		peer := s.quorumPrivateTLS.peers[catalogPeer]
		privateURL, err := url.Parse(strings.TrimRight(peer.InternalHubURL, "/") + endpoint)
		if err != nil {
			fail(http.StatusServiceUnavailable, "invalid private catalog route", false)
			return true
		}
		transport, err := s.quorumPrivateTLS.transport(catalogPeer)
		if err != nil {
			fail(http.StatusServiceUnavailable, "private catalog identity unavailable", false)
			return true
		}
		defer transport.CloseIdleConnections()
		upstream.URL, upstream.Host = privateURL, privateURL.Host
		upstream.Header.Set(catalogIndexHeader, strconv.FormatUint(s.quorumNode.ExternalAppliedIndex(), 10))
		client = &http.Client{Transport: transport, Timeout: s.nodePeerClient.Timeout, CheckRedirect: refuseNodeRedirect}
	}
	response, err := client.Do(upstream)
	if err != nil {
		failure("node peer delivery failed; execution outcome may be unknown")
		return true
	}
	defer response.Body.Close()
	receipt, detail := readNodePeerReceipt(response)
	if detail != "" {
		failure(detail)
		return true
	}
	s.writeNodePeerReceipt(w, response, receipt, target, origin, endpoint)
	return true
}

// newNodePeerUpstream rebuilds the call for its owner. Only the headers the
// peer route needs cross to another node.
func (s *Server) newNodePeerUpstream(r *http.Request, address, target string, body []byte, endpoint string) (*http.Request, error) {
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	upstream.Header.Set("Authorization", r.Header.Get("Authorization"))
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set(nodePeerHopHeader, "1")
	if s.addressedMemberIngress(r, target) {
		upstream.Header.Set(memberIngressHeader, "1")
	}
	if token := instructionToken(r); token != "" {
		upstream.Header.Set(instructionContextHeader, token)
	}
	callerHeaders(r, upstream.Header.Set)
	if endpoint == "/mcp" {
		for _, name := range []string{"Accept", "MCP-Protocol-Version", "Mcp-Method", "Mcp-Name"} {
			if value := r.Header.Get(name); value != "" {
				upstream.Header.Set(name, value)
			}
		}
	}
	// Keep pooled connections, but never make this nonempty POST replayable.
	// Go's HTTP/1 shouldRetryRequest/isReplayable and HTTP/2 shouldRetryRequest
	// refuse replay after body delivery when GetBody is nil. Do not copy HTTP
	// Idempotency-Key headers; application deduplication lives only at the owner.
	upstream.GetBody = nil
	return upstream, nil
}

// readNodePeerReceipt returns the owner's receipt or the reason there is none.
func readNodePeerReceipt(response *http.Response) (map[string]json.RawMessage, string) {
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, "node peer redirects are forbidden"
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil || len(data) > 64<<20 {
		return nil, "node peer receipt could not be read; execution outcome may be unknown"
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(data, &receipt); err != nil || receipt == nil {
		return nil, "node peer returned an invalid receipt; execution outcome may be unknown"
	}
	return receipt, ""
}

func (s *Server) writeNodePeerReceipt(w http.ResponseWriter, response *http.Response, receipt map[string]json.RawMessage, target, origin, endpoint string) {
	receipt["owner_target"], _ = json.Marshal(target)
	receipt["owner_endpoint"], _ = json.Marshal(origin)
	s.rememberRemoteJobOwner(receipt)
	if endpoint == "/mcp" && receipt["result"] != nil {
		var result map[string]json.RawMessage
		if json.Unmarshal(receipt["result"], &result) == nil && result != nil {
			meta := map[string]json.RawMessage{}
			_ = json.Unmarshal(result["_meta"], &meta)
			if meta == nil {
				meta = map[string]json.RawMessage{}
			}
			meta["owner_target"] = receipt["owner_target"]
			meta["owner_endpoint"] = receipt["owner_endpoint"]
			result["_meta"], _ = json.Marshal(meta)
			receipt["result"], _ = json.Marshal(result)
		}
	}
	for _, name := range []string{"WWW-Authenticate", "MCP-Protocol-Version"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	writeJSON(w, response.StatusCode, receipt)
}
