package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Child tool schemas are read directly from their owners. Keep them outside
// the per-search FTS transaction and
// refresh only on a cold entry, descriptor change, or TTL expiry.
const (
	childSearchSchemaTTL        = 5 * time.Minute
	childSearchErrorTTL         = 20 * time.Second
	childSearchColdLimit        = 4
	childSearchWarmLimit        = 96
	childSearchConcurrency      = 6
	childSearchRefreshWait      = 750 * time.Millisecond
	childSearchSchemaLimit      = 16 << 10
	childSearchDescriptionLimit = 2000
)

// Bootstrap and heartbeat refresh cold reachable children with bounded
// concurrency. No durable execution jobs are created by schema reads.
var childSearchRefreshSlots = make(chan struct{}, childSearchConcurrency)

// childSearchUnreachable reports a child that cannot answer tools/list now.
// Such a child is listed as unreachable; it does not make coverage incomplete.
func childSearchUnreachable(child Agent) bool {
	switch strings.ToLower(strings.TrimSpace(child.Status)) {
	case "failed", "stale", "offline", "awaiting_approval":
		return true
	}
	return false
}

type childSearchSchemaEntry struct {
	catalogDigest string
	versioned     bool
	childID       string
	parentID      string
	fingerprint   string
	loadedAt      time.Time
	attemptedAt   time.Time
	tools         []map[string]any
	localFailure  bool
	err           string
	refreshing    bool
	done          chan struct{}
}

type childSearchSchemaCache struct {
	snapshotMu  sync.Mutex
	closed      bool
	wg          sync.WaitGroup
	subscribers map[string]searchCatalogSubscriber
	mu          sync.Mutex
	entries     map[string]*childSearchSchemaEntry
}

// Serialize capture with publication so a slow sibling cannot restore an
// older catalog after a successful refresh or revocation.
func (c *childSearchSchemaCache) persist(s *Server) {
	c.snapshotMu.Lock()
	defer c.snapshotMu.Unlock()
	c.mu.Lock()
	snapshot := buildSearchSnapshot(c.entries)
	c.mu.Unlock()
	s.writeSearchSnapshot("child", snapshot)
}

// registeredRootSchemaCache mirrors the child cache for independently
// registered MCP relay agents. Refreshes are per-target and bounded; queries
// never fan out across the entire registry.
type registeredRootSchemaCache struct {
	closed  bool
	wg      sync.WaitGroup
	mu      sync.Mutex
	entries map[string]*childSearchSchemaEntry
}

const registeredRootSearchMaxEntries = 512

var registeredRootSearchCaches sync.Map // map[*Server]*registeredRootSchemaCache

func (s *Server) registeredRootSearchCache() *registeredRootSchemaCache {
	if v, ok := registeredRootSearchCaches.Load(s); ok {
		return v.(*registeredRootSchemaCache)
	}
	v, _ := registeredRootSearchCaches.LoadOrStore(s, &registeredRootSchemaCache{entries: s.loadSearchSnapshot("root")})
	return v.(*registeredRootSchemaCache)
}

func (c *registeredRootSchemaCache) refresh(s *Server, r *http.Request, agent Agent, key, fingerprint string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	entry := c.entries[key]
	if entry == nil {
		if len(c.entries) >= registeredRootSearchMaxEntries {
			oldestKey := ""
			var oldest time.Time
			for candidateKey, candidate := range c.entries {
				if candidate.refreshing {
					continue
				}
				if oldestKey == "" || candidate.loadedAt.Before(oldest) {
					oldestKey, oldest = candidateKey, candidate.loadedAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
		if len(c.entries) >= registeredRootSearchMaxEntries {
			done := make(chan struct{})
			close(done)
			return done
		}
		entry = &childSearchSchemaEntry{}
		c.entries[key] = entry
	}
	if entry.refreshing {
		return entry.done
	}
	if entry.fingerprint != "" && entry.fingerprint != fingerprint {
		entry.tools = nil
		entry.loadedAt, entry.attemptedAt = time.Time{}, time.Time{}
		entry.err = ""
	}
	entry.childID, entry.fingerprint = agent.AgentID, fingerprint
	entry.refreshing, entry.done = true, make(chan struct{})
	done := entry.done
	request := r
	if r != nil {
		request = r.Clone(r.Context())
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		value, rpcErr := s.agentToolsListForRequest(request, agent)
		var tools []map[string]any
		failure := ""
		if rpcErr == nil {
			rootResult, valid := value.(map[string]any)
			if !valid {
				failure = "registered root tools/list returned an invalid object"
			} else {
				tools = boundedSearchChildTools(searchChildToolMaps(rootResult["tools"]))
				if len(tools) == 0 {
					failure = "registered root returned no tools"
				}
			}
		} else {
			failure = "registered root schema refresh failed"
		}
		c.mu.Lock()
		if c.entries[key] == entry {
			entry.refreshing = false
			if rootSearchFingerprint(s, agent) == fingerprint {
				persist := failure == "" || (len(entry.tools) > 0 && entry.err != failure)
				entry.attemptedAt, entry.err = time.Now(), failure
				if failure == "" {
					entry.loadedAt = entry.attemptedAt
					entry.tools = cloneChildSearchTools(tools)
				}
				if persist {
					s.saveSearchSnapshot("root", c.entries)
				}
			}
		}
		close(done)
		c.mu.Unlock()
	}()
	return done
}

func rootSearchFingerprint(s *Server, agent Agent) string {
	meta := stableChildSearchDescriptor(agent.Meta)
	data, _ := json.Marshal(map[string]any{"id": agent.AgentID, "name": agent.Name, "kind": agent.Kind, "transport": agent.Transport, "meta": meta})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func rootSearchCacheKey(r *http.Request, agent Agent) string {
	return childSearchScope(r) + "\x00" + agent.AgentID
}

func (s *Server) rootSearchCatalogForRequest(r *http.Request, targetFilter string) (rows []map[string]any, coverage map[string]any) {
	coverage = map[string]any{"complete": true, "status": "complete", "missing": []string{}, "pending": 0, "failed": 0}
	// Root schemas are fetched only for an explicitly selected target. An
	// unfiltered query uses warm cache entries and never scans the network.
	s.mu.Lock()
	visible := s.publicAgentsLocked(r)
	s.mu.Unlock()
	roots := []Agent{}
	for _, agent := range visible {
		if agent.AgentID == "hub" || isChildMCPAgent(agent) || isVirtualMCPAgent(agent) || strings.HasPrefix(agent.AgentID, "shell:") || strings.HasPrefix(agent.AgentID, "file:") || strings.HasPrefix(agent.AgentID, "control:") {
			continue
		}
		if enabled, specified := agent.Meta["enabled"]; specified && !truthyAny(enabled) {
			continue
		}
		if targetFilter != "" && targetFilter != agent.AgentID && targetFilter != exposedAgentSlug(agent) {
			continue
		}
		if !profileAllowsTarget(r, agent.AgentID) || !agentOwnerConnectionAllowed(r, agent) {
			continue
		}
		roots = append(roots, agent)
	}
	cache := s.registeredRootSearchCache()
	active := map[string]bool{}
	for _, agent := range roots {
		active[rootSearchCacheKey(r, agent)] = true
	}
	cache.mu.Lock()
	for key := range cache.entries {
		if targetFilter == "" && strings.HasPrefix(key, childSearchScope(r)+"\x00") && !active[key] {
			delete(cache.entries, key)
		}
	}
	cache.mu.Unlock()
	var waits []<-chan struct{}
	if targetFilter != "" {
		for _, agent := range roots {
			key, fingerprint := rootSearchCacheKey(r, agent), rootSearchFingerprint(s, agent)
			cache.mu.Lock()
			entry := cache.entries[key]
			fresh := childSearchEntryFresh(entry, fingerprint)
			cache.mu.Unlock()
			if !fresh && len(waits) < childSearchColdLimit {
				waits = append(waits, cache.refresh(s, r, agent, key, fingerprint))
			}
		}
	}
	if len(waits) > 0 {
		waitCtx, cancelWait := context.WithTimeout(r.Context(), childSearchRefreshWait)
		defer cancelWait()
		for _, done := range waits {
			select {
			case <-done:
			case <-waitCtx.Done():
				coverage["complete"] = false
				coverage["pending"] = intFromAny(coverage["pending"]) + 1
			}
		}
	}
	for _, agent := range roots {
		if !profileAllowsTarget(r, agent.AgentID) || !agentOwnerConnectionAllowed(r, agent) {
			continue
		}
		key, fingerprint := rootSearchCacheKey(r, agent), rootSearchFingerprint(s, agent)
		cache.mu.Lock()
		entry := cache.entries[key]
		if entry != nil && entry.fingerprint == fingerprint && !entry.loadedAt.IsZero() {
			if entry.err != "" || time.Since(entry.loadedAt) >= childSearchSchemaTTL {
				coverage["stale"] = append(stringSlice(coverage["stale"]), agent.AgentID)
			}
			for _, tool := range cloneChildSearchTools(entry.tools) {
				name := firstString(tool, "name")
				if authorizeToolCall(r, agent.AgentID, name) != nil {
					continue
				}
				rows = append(rows, catalogRuleMetadata(r, agent.AgentID, name, map[string]any{"target": agent.AgentID, "name": name, "title": firstString(tool, "title"), "description": firstString(tool, "description"), "inputSchema": mapValue(tool["inputSchema"]), "labels": agent.Name + " registered MCP"}))
			}
			if entry.err != "" {
				coverage["complete"] = false
				coverage["failed"] = intFromAny(coverage["failed"]) + 1
			}
		} else {
			coverage["complete"] = false
			coverage["missing"] = append(stringSlice(coverage["missing"]), agent.AgentID)
		}
		cache.mu.Unlock()
	}
	if !truthy(coverage["complete"]) {
		coverage["status"] = "incomplete"
	}
	return rows, coverage
}

var childSearchCaches sync.Map // map[*Server]*childSearchSchemaCache

func (s *Server) childSearchCache() *childSearchSchemaCache {
	if v, ok := childSearchCaches.Load(s); ok {
		return v.(*childSearchSchemaCache)
	}
	v, _ := childSearchCaches.LoadOrStore(s, &childSearchSchemaCache{entries: s.loadSearchSnapshot("child")})
	return v.(*childSearchSchemaCache)
}

func childSearchScope(r *http.Request) string {
	// operationPrincipal includes the authenticated caller, bound profile and
	// any managed-connection scope. A profile ID alone is not a cache security
	// boundary: two credentials can share a profile while having different
	// connection ownership.
	return operationPrincipal(r)
}

func childSearchFingerprint(s *Server, child Agent) string {
	// Health is refreshed independently of configuration and can change on
	// every heartbeat. It must not force another tools/list request. Keep the
	// child identity/config and the stable parent descriptor (including
	// transport, enabled state, owner/version and connection generation).
	childMeta := stableChildSearchDescriptor(child.Meta)
	descriptor := map[string]any{"id": child.AgentID, "name": child.Name, "kind": child.Kind, "transport": child.Transport, "child": childMeta}
	parentID := firstString(child.Meta, "parent_server_id")
	s.mu.Lock()
	if parent := s.agents[parentID]; parent != nil {
		descriptor["approved"] = truthy(parent.Meta["approved"])
		descriptor["disabled"] = parent.Status == "disabled"
		for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
			candidate := mapValue(raw)
			if firstString(candidate, "ref") == firstString(child.Meta, "child_ref") {
				stable := stableChildSearchDescriptor(candidate)
				if firstString(candidate, "catalog_config_digest") != "" {
					// Connection incarnation is still checked by authorization.
					// Stable definition + separately checked catalog generation
					// govern metadata reuse across a restart.
					delete(childMeta, "connection_instance")
					delete(stable, "connection_instance")
					delete(stable, "catalog_digest")
				}
				descriptor["descriptor"] = stable
				break
			}
		}
	}
	s.mu.Unlock()
	b, _ := json.Marshal(descriptor)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stableChildSearchDescriptor(value map[string]any) map[string]any {
	if len(value) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		lower := strings.ToLower(key)
		if lower == "health" || lower == "exposed_by_default" || strings.HasPrefix(lower, "public_mcp_") || strings.HasPrefix(lower, "last_checked") || strings.HasPrefix(lower, "last_handshake") || strings.HasPrefix(lower, "heartbeat") {
			continue
		}
		// Health can be nested inside connection/probe metadata too. Recurse so
		// timestamp-only updates remain outside the cache generation hash.
		if nested, ok := item.(map[string]any); ok {
			out[key] = stableChildSearchDescriptor(nested)
			continue
		}
		out[key] = item
	}
	return out
}

func childSearchCacheKey(r *http.Request, child Agent) string {
	return childSearchScope(r) + "\x00" + child.AgentID
}

func catalogChildAllowed(r *http.Request, child Agent) bool {
	if !profileAllowsTarget(r, child.AgentID) || !agentOwnerConnectionAllowed(r, child) {
		return false
	}
	if r != nil {
		if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok {
			return scope.Target == child.AgentID && scope.Key != "" && scope.Instance != "" && scope.Instance == firstString(child.Meta, "connection_instance")
		}
	}
	return true
}

func (c *childSearchSchemaCache) recentFailureLocked(s *Server, key, fingerprint string, child Agent) *childSearchSchemaEntry {
	failure := c.entries[key]
	if failure != nil && failure.err != "" && childSearchEntryFresh(failure, fingerprint) && !s.childSearchGenerationChanged(failure, child) {
		return failure
	}
	return nil
}

func cloneChildSearchTools(tools []map[string]any) []map[string]any {
	b, _ := json.Marshal(tools)
	var out []map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		return []map[string]any{}
	}
	return out
}

// startChildSearchRefresh deduplicates cold/expired reads without durable
// Jobs. The owner performs current profile and connection checks; cache
// readers reauthorize every tool before exposing it.
func (c *childSearchSchemaCache) startChildSearchRefresh(s *Server, r *http.Request, child Agent, key, fingerprint string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	// Bound queued work as well as network concurrency. Pending children are
	// picked up by completion/heartbeat, not one waiting goroutine per target.
	if current := c.entries[key]; current != nil {
		if current.refreshing {
			return current.done
		}
		if current.err == "" && childSearchEntryFresh(current, fingerprint) && !s.childSearchGenerationChanged(current, child) {
			ready := make(chan struct{})
			close(ready)
			return ready
		}
	}
	active := 0
	for _, current := range c.entries {
		if current.refreshing {
			active++
		}
	}
	if active >= childSearchConcurrency {
		return nil
	}
	entry := c.entries[key]
	if entry == nil {
		entry = &childSearchSchemaEntry{}
		c.entries[key] = entry
	}
	if entry.fingerprint != "" && (entry.fingerprint != fingerprint || s.childSearchGenerationChanged(entry, child)) {
		entry.tools = nil
		entry.loadedAt = time.Time{}
		entry.err = ""
		entry.localFailure = false
		entry.attemptedAt = time.Time{}
		entry.fingerprint = fingerprint
	}
	entry.catalogDigest = s.childSearchCatalogDigest(child)
	generation := entry.catalogDigest
	entry.versioned = generation != ""
	entry.fingerprint = fingerprint
	entry.childID = child.AgentID
	entry.parentID = firstString(child.Meta, "parent_server_id")
	entry.refreshing, entry.done = true, make(chan struct{})
	done := entry.done
	request := r
	var cancel context.CancelFunc
	if r != nil {
		// A search can finish before a cold refresh. Retain authenticated
		// request values but bound the read independently of the client socket.
		var ctx context.Context
		ctx, cancel = context.WithTimeout(context.WithoutCancel(r.Context()), directChildSchemaTimeout)
		request = r.Clone(ctx)
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		if cancel != nil {
			defer cancel()
		}
		select {
		case childSearchRefreshSlots <- struct{}{}:
		case <-request.Context().Done():
			c.mu.Lock()
			entry.refreshing = false
			close(done)
			c.mu.Unlock()
			return
		}
		startedAt := time.Now()
		observedHealth := s.childProtocolHealthSnapshot(child)
		var response map[string]any
		if catalogChildAllowed(request, child) && s.catalogScopeOpen(request) {
			response = s.directChildSchemaForRequest(request, child)
		} else {
			response = map[string]any{"error": map[string]any{"message": "child schema access denied", "diagnostic": map[string]any{"reason_code": "access_denied"}}}
		}
		<-childSearchRefreshSlots
		open := s.catalogScopeOpen(request)
		var tools []map[string]any
		failure := ""
		body := mapValue(response["response"])
		partial := schemaEnumerationMetadata(body)["schema_completeness"] == "partial"
		diagnostic := mapValue(mapValue(response["error"])["diagnostic"])
		reason := firstString(diagnostic, "reason_code")
		if firstString(response, "status") == "completed" {
			tools = boundedSearchChildTools(searchChildToolMaps(body["tools"]))
			if partial {
				failure = "child returned an incomplete catalog"
			} else if len(tools) == 0 && !truthy(body["schema_complete"]) {
				failure = "child returned no tools"
			}
		} else {
			failure = firstString(mapValue(response["error"]), "message")
			if reason != "" && failure != "" {
				// Diagnostics originate from the bounded, allowlisted schema reader.
				failure += " [" + reason + "]"
			}
			if failure == "" {
				failure = "child schema refresh did not complete"
			}
		}
		var persistSnapshot bool
		c.mu.Lock()
		current := c.entries[key]
		if current == entry {
			current.refreshing = false
			if childSearchFingerprint(s, child) == fingerprint && s.childSearchCatalogDigest(child) == generation {
				persistSnapshot = failure == "" || partial || (len(current.tools) > 0 && current.err != failure)
				switch reason {
				case "child_authorization_required", "access_denied", "owner_denied", "connector_changed", "connection_closed":
					current.tools, current.loadedAt = nil, time.Time{}
				}
				current.fingerprint, current.attemptedAt = fingerprint, time.Now()
				current.err = failure
				current.localFailure = firstString(diagnostic, "stage") == "local_reader"
				if firstString(child.Meta, "owner_profile_id") != "" && !strings.HasPrefix(request.URL.Path, "/connection/") {
					root := request.WithContext(context.WithValue(request.Context(), connectionContextKey{}, nil))
					rootKey := childSearchCacheKey(root, child)
					if !open && failure != "" && current.localFailure {
						c.entries[rootKey] = &childSearchSchemaEntry{childID: child.AgentID, parentID: current.parentID, fingerprint: fingerprint, catalogDigest: generation, attemptedAt: current.attemptedAt, err: failure, localFailure: true}
					} else if old := c.entries[rootKey]; old != nil && old.attemptedAt.Before(startedAt) {
						delete(c.entries, rootKey)
					}
				}
				if !open {
					persistSnapshot = persistSnapshot || len(current.tools) > 0
					delete(c.entries, key)
				} else if failure == "" || partial && len(tools) > 0 {
					current.loadedAt = current.attemptedAt
					// Preserve when this successful read began as well as when it
					// completed, so an in-flight failure is not later erased.
					current.attemptedAt = startedAt
					current.tools = cloneChildSearchTools(tools)
					if failure == "" {
						s.recoverChildProtocolHealth(child, startedAt, current.loadedAt, observedHealth)
					}
				}
			}
		}
		c.mu.Unlock()
		if persistSnapshot {
			// Persist before signalling done: subscribers treat done as proof the
			// refreshed catalog is durable across a restart.
			c.persist(s)
		}
		close(done)
		c.refreshParent(s, "")
	}()
	return done
}

// An explicit authenticated tools/list can supersede an older search
// for this caller, but never a newer observation or a different generation.
func (s *Server) repairFailedChildSearch(r *http.Request, child Agent, started time.Time, body map[string]any) {
	raw := body["tools"]
	if !truthy(schemaEnumerationMetadata(body)["schema_complete"]) {
		return
	}
	c := s.childSearchCache()
	key := childSearchCacheKey(r, child)
	if r == nil || !catalogChildAllowed(r, child) || !validChildToolsArray(raw) || !s.catalogScopeOpen(r) {
		return
	}
	c.mu.Lock()
	e := c.entries[key]
	rootKey := childSearchCacheKey(r.WithContext(context.WithValue(r.Context(), connectionContextKey{}, nil)), child)
	if e == nil && rootKey != key && !strings.HasPrefix(r.URL.Path, "/connection/") {
		// A successful explicit read may be on a replacement personal scope.
		if previous := c.entries[rootKey]; previous != nil && previous.err != "" {
			e = previous
		}
	}
	if e == nil || e.refreshing || !e.attemptedAt.Before(started) || e.fingerprint != childSearchFingerprint(s, child) || s.childSearchGenerationChanged(e, child) {
		c.mu.Unlock()
		return
	}
	if rootKey != key && c.entries[rootKey] == e {
		delete(c.entries, rootKey)
	}
	e.tools = boundedSearchChildTools(searchChildToolMaps(raw))
	e.err, e.localFailure, e.attemptedAt, e.loadedAt = "", false, started, time.Now()
	c.entries[key] = e
	c.mu.Unlock()
	c.persist(s)
}

func (s *Server) childProtocolHealthSnapshot(child Agent) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.agents[firstString(child.Meta, "parent_server_id")]
	if parent != nil {
		for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
			descriptor := mapValue(raw)
			if firstString(descriptor, "ref") == firstString(child.Meta, "child_ref") {
				b, _ := json.Marshal(mapValue(mapValue(descriptor["health"])["protocol"]))
				return string(b)
			}
		}
	}
	return ""
}

// A successful authenticated tools/list is newer evidence than a prior
// protocol failure. Do not overwrite a concurrent or undated health check.
func (s *Server) recoverChildProtocolHealth(child Agent, before, succeededAt time.Time, observedHealth string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.agents[firstString(child.Meta, "parent_server_id")]
	if parent == nil {
		return
	}
	for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
		descriptor := mapValue(raw)
		if firstString(descriptor, "ref") != firstString(child.Meta, "child_ref") {
			continue
		}
		protocol := mapValue(mapValue(descriptor["health"])["protocol"])
		currentHealth, _ := json.Marshal(protocol)
		checked, err := time.Parse(time.RFC3339Nano, firstString(protocol, "last_checked_at"))
		if observedHealth == "" || string(currentHealth) != observedHealth || (firstString(protocol, "state") != "failed" && firstString(protocol, "state") != "auth_required") || err != nil || !checked.Before(before) {
			return
		}
		protocol["state"] = "ready"
		protocol["last_checked_at"] = succeededAt.UTC().Format(time.RFC3339Nano)
		protocol["last_error"] = nil
		return
	}
}

func searchChildToolMaps(value any) []map[string]any {
	rows := outputRows(value)
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if tool := mapValue(row); len(tool) > 0 {
			out = append(out, effectschema.StripNativeHint(tool))
		}
	}
	return out
}

func boundedSearchChildTools(tools []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, raw := range tools {
		tool := mapValue(redactPublicMetadata(raw))
		if description := firstString(tool, "description"); len([]rune(description)) > childSearchDescriptionLimit {
			tool["description"] = string([]rune(description)[:childSearchDescriptionLimit])
		}
		schema := tool["inputSchema"]
		encoded, err := json.Marshal(schema)
		if err != nil || len(encoded) > childSearchSchemaLimit {
			// Search indexes every capability, not only small input schemas.
			// Exact schemas remain available through the schema endpoint.
			tool["inputSchema"] = map[string]any{"type": "object", "schema_truncated": true}
		}
		out = append(out, tool)
	}
	return out
}

// A failed read should be retried soon without stampeding a temporarily
// unreachable host. Valid successful schemas can keep their longer TTL.
func childSearchEntryFresh(entry *childSearchSchemaEntry, fingerprint string) bool {
	if entry == nil || entry.fingerprint != fingerprint {
		return false
	}
	ttl := childSearchSchemaTTL
	if entry.err != "" {
		attempted := entry.attemptedAt
		if attempted.IsZero() {
			attempted = entry.loadedAt
		}
		return !attempted.IsZero() && time.Since(attempted) < childSearchErrorTTL
	}
	if entry.loadedAt.IsZero() {
		return false
	}
	if entry.err == "" && entry.versioned {
		return true
	} // Descriptor/heartbeat generation, not wall-clock TTL, invalidates successful schemas.
	return time.Since(entry.loadedAt) < ttl
}

// childSearchCatalogForRequest returns cached schemas for currently visible,
// enabled child targets. Cold searches start bounded in-memory read-only
// refreshes (never durable Jobs). At most childSearchConcurrency reads run at
// once; the request waits for a short shared window. `coverage` reports
// failed and pending refreshes; callers must not imply complete coverage.
func (s *Server) childSearchCatalogForRequest(r *http.Request, targetFilter string) (rows []map[string]any, coverage map[string]any) {
	coverage = map[string]any{"complete": true, "status": "complete", "missing": []string{}, "pending": 0, "failed": 0, "failure_reasons": map[string]string{}}
	if targetFilter != "" && !strings.HasPrefix(targetFilter, "child:") && !strings.HasPrefix(targetFilter, "mcp:") {
		return []map[string]any{}, coverage
	}
	s.mu.Lock()
	visible := s.publicAgentsLocked(r)
	localParents := make(map[string]bool, len(s.localExecutors))
	for id, executor := range s.localExecutors {
		localParents[id] = executor != nil
	}
	// Include visible parents even when their retained catalog has zero children.
	incomplete := map[string]bool{}
	for _, parent := range visible {
		if !strings.HasPrefix(parent.AgentID, "shell:") || firstString(parent.Meta, "membership_catalog_status") != "incomplete" {
			continue
		}
		_, scoped := r.Context().Value(connectionContextKey{}).(connectionScope)
		incomplete[parent.AgentID] = !scoped && profileAllowsTarget(r, parent.AgentID) && agentOwnerConnectionAllowed(r, parent)
		if targetFilter == "" && incomplete[parent.AgentID] {
			coverage["complete"] = false
			coverage["failure_reasons"].(map[string]string)[parent.AgentID] = "member executor catalog incomplete"
		}
	}
	s.mu.Unlock()
	children := make([]Agent, 0)
	requests := make(map[string]*http.Request)
	for _, child := range visible {
		if !isChildMCPAgent(child) || (targetFilter != "" && targetFilter != child.AgentID && targetFilter != exposedAgentSlug(child) && targetFilter != "child:"+exposedAgentSlug(child)) {
			continue
		}
		childRequest := s.personalChildRequest(r, child)
		if !catalogChildAllowed(childRequest, child) {
			continue
		}
		parent := firstString(child.Meta, "parent_server_id")
		if allowed, partial := incomplete[parent]; partial {
			id := child.AgentID
			if allowed {
				id = parent
			}
			coverage["complete"] = false
			coverage["failure_reasons"].(map[string]string)[id] = "member executor catalog incomplete"
		}
		requests[child.AgentID] = childRequest
		children = append(children, child)
	}
	cache := s.childSearchCache()
	bootstrap := cache.subscribe(s, r)
	active := map[string]bool{}
	for _, child := range children {
		active[childSearchCacheKey(requests[child.AgentID], child)] = true
		active[childSearchCacheKey(r, child)] = true
	}
	cache.mu.Lock()
	for key := range cache.entries {
		if targetFilter == "" && strings.HasPrefix(key, childSearchScope(r)+"\x00") && !active[key] {
			delete(cache.entries, key)
		}
	}
	cache.mu.Unlock()
	type refresh struct{ done <-chan struct{} }
	refreshes := make([]refresh, 0, childSearchColdLimit)
	refill := false
	for _, child := range children {
		rootKey := childSearchCacheKey(r, child)
		r := requests[child.AgentID]
		key, fingerprint := childSearchCacheKey(r, child), childSearchFingerprint(s, child)
		cache.mu.Lock()
		entry := cache.entries[key]
		fresh := childSearchEntryFresh(entry, fingerprint) && !s.childSearchGenerationChanged(entry, child)
		if entry == nil && rootKey != key && targetFilter == "" && cache.recentFailureLocked(s, rootKey, fingerprint, child) != nil {
			cache.mu.Unlock()
			continue
		}
		if fresh && targetFilter != "" && entry.localFailure {
			// An explicit read may retry immediately. Background work keeps the backoff.
			fresh = false
		}
		// A heartbeat can replay an older failure after a successful schema
		// read. A matching fresh snapshot is evidence even after reload.
		if fresh && entry.err == "" && !entry.refreshing {
			observed := s.childProtocolHealthSnapshot(child)
			before := entry.loadedAt
			if !entry.attemptedAt.IsZero() && entry.attemptedAt.Before(before) {
				before = entry.attemptedAt
			}
			s.recoverChildProtocolHealth(child, before, entry.loadedAt, observed)
		}
		cache.mu.Unlock()
		if targetFilter == "" {
			if fresh || !s.childCatalogRefreshable(child) {
				continue
			}
			refill = true
			// Join a bounded set of embedded reads, never wait for remote owners.
			if !localParents[firstString(child.Meta, "parent_server_id")] || len(refreshes) >= childSearchColdLimit {
				continue
			}
		}
		if !fresh && len(refreshes) < childSearchWarmLimit {
			if done := cache.startChildSearchRefresh(s, r, child, key, fingerprint); done != nil {
				refreshes = append(refreshes, refresh{done})
			} else {
				coverage["complete"] = false
				coverage["failure_reasons"].(map[string]string)[child.AgentID] = "child schema refresh capacity is busy"
			}
		} else if !fresh {
			coverage["complete"] = false
			coverage["failure_reasons"].(map[string]string)[child.AgentID] = "child schema refresh admission limit reached"
		}
	}
	if refill && !bootstrap {
		// Local catalog replacement need not arrive via a network heartbeat.
		cache.scheduleRefresh(s, "", childSearchScope(r))
	}
	waitCtx, cancelWait := context.WithTimeout(r.Context(), childSearchRefreshWait)
	defer cancelWait()
waitRefreshes:
	for _, item := range refreshes {
		select {
		case <-item.done:
		case <-waitCtx.Done():
			break waitRefreshes
		}
	}
	// A refresh may have reconciled protocol health while the search waited.
	// Re-read the projection before computing coverage, including parent status.
	s.mu.Lock()
	currentChildren := make(map[string]Agent)
	for _, child := range s.publicAgentsLocked(r) {
		if isChildMCPAgent(child) {
			currentChildren[child.AgentID] = child
		}
	}
	s.mu.Unlock()
	unreachable := []string{}
	for i, child := range children {
		if current, ok := currentChildren[child.AgentID]; ok && catalogChildAllowed(requests[child.AgentID], current) {
			children[i] = current
			if childSearchUnreachable(current) && !containsString(unreachable, current.AgentID) {
				unreachable = append(unreachable, current.AgentID)
			}
		} else {
			delete(currentChildren, child.AgentID)
		}
	}
	coverage["unreachable"] = unreachable
	for _, child := range children {
		if _, ok := currentChildren[child.AgentID]; !ok {
			continue
		}
		// Recheck ACL immediately before copying schema into the caller's catalog.
		rootKey := childSearchCacheKey(r, child)
		r := requests[child.AgentID]
		if !catalogChildAllowed(r, child) {
			continue
		}
		if !s.catalogScopeOpen(r) {
			reason := "child catalog connection is closed"
			fingerprint := childSearchFingerprint(s, child)
			cache.mu.Lock()
			if failure := cache.recentFailureLocked(s, rootKey, fingerprint, child); failure != nil {
				reason = failure.err
			}
			cache.mu.Unlock()
			coverage["complete"] = false
			coverage["failed"] = intFromAny(coverage["failed"]) + 1
			coverage["failure_reasons"].(map[string]string)[child.AgentID] = reason
			continue
		}
		key, fingerprint := childSearchCacheKey(r, child), childSearchFingerprint(s, child)
		cache.mu.Lock()
		entry := cache.entries[key]
		if entry == nil && rootKey != key {
			entry = cache.recentFailureLocked(s, rootKey, fingerprint, child)
		}
		if entry != nil && entry.fingerprint != "" && (entry.fingerprint != fingerprint || s.childSearchGenerationChanged(entry, child)) {
			delete(cache.entries, key)
			entry = nil
		}
		terminallyUnreachable := childSearchUnreachable(child)
		if entry != nil && entry.fingerprint == fingerprint && !entry.loadedAt.IsZero() {
			if terminallyUnreachable || entry.err != "" || !childSearchEntryFresh(entry, fingerprint) {
				if len(entry.tools) > 0 {
					coverage["complete"] = false
				}
				if coverage["last_successful_refresh"] == nil {
					coverage["last_successful_refresh"] = map[string]string{}
				}
				coverage["last_successful_refresh"].(map[string]string)[child.AgentID] = entry.loadedAt.UTC().Format(time.RFC3339Nano)
				coverage["stale"] = append(stringSlice(coverage["stale"]), child.AgentID)
			}
			for _, tool := range cloneChildSearchTools(entry.tools) {
				if authorizeToolCall(r, child.AgentID, firstString(tool, "name")) != nil {
					continue
				}
				rows = append(rows, catalogRuleMetadata(r, child.AgentID, firstString(tool, "name"), map[string]any{"target": child.AgentID, "name": firstString(tool, "name"), "title": firstString(tool, "title"), "description": firstString(tool, "description"), "inputSchema": mapValue(tool["inputSchema"]), "labels": child.Name + " " + exposedAgentSlug(child) + " child MCP"}))
			}
			if entry.err != "" {
				coverage["failed"] = intFromAny(coverage["failed"]) + 1
				if !containsString(stringSlice(coverage["unreachable"]), child.AgentID) {
					coverage["unreachable"] = append(stringSlice(coverage["unreachable"]), child.AgentID)
				}
				coverage["failure_reasons"].(map[string]string)[child.AgentID] = entry.err
			}
			cache.mu.Unlock()
			continue
		}

		// A completed failure or an offline child is terminal evidence for this
		// search. It is unavailable, not still loading; keep the rest of the
		// reachable catalog complete and do not ask the client to poll again.
		failedRead := entry != nil && entry.err != "" && !entry.refreshing
		if terminallyUnreachable || failedRead {
			if terminallyUnreachable && s.childCatalogRefreshable(child) && !failedRead {
				coverage["complete"] = false
				coverage["pending"] = intFromAny(coverage["pending"]) + 1
			}
			if !containsString(stringSlice(coverage["unreachable"]), child.AgentID) {
				coverage["unreachable"] = append(stringSlice(coverage["unreachable"]), child.AgentID)
			}
			if failedRead {
				coverage["complete"] = false
				coverage["failed"] = intFromAny(coverage["failed"]) + 1
				coverage["failure_reasons"].(map[string]string)[child.AgentID] = entry.err
			}
			cache.mu.Unlock()
			continue
		}

		coverage["complete"] = false
		if !containsString(stringSlice(coverage["missing"]), child.AgentID) {
			coverage["missing"] = append(stringSlice(coverage["missing"]), child.AgentID)
		}
		if (entry == nil && targetFilter == "") || (entry != nil && entry.refreshing) {
			coverage["pending"] = intFromAny(coverage["pending"]) + 1
		} else {
			coverage["failed"] = intFromAny(coverage["failed"]) + 1
		}
		cache.mu.Unlock()
	}
	if !truthy(coverage["complete"]) {
		coverage["status"] = "incomplete"
		if intFromAny(coverage["pending"]) > 0 {
			coverage["retry_hint"] = "children are still loading in the background; repeat the search in a few seconds"
		}
	}
	return rows, coverage
}

// isChildCatalogTarget checks the live enabled/visible catalog and current ACL.
func isChildCatalogTarget(s *Server, target string, r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, child := range s.publicAgentsLocked(r) {
		if isChildMCPAgent(child) && (target == child.AgentID || target == exposedAgentSlug(child) || target == "child:"+exposedAgentSlug(child)) && profileAllowsTarget(r, child.AgentID) && agentOwnerConnectionAllowed(r, child) {
			return true
		}
	}
	return false
}

// childSearchToolDefinitions returns schemas already cached by an authorized
// refresh. The caller must first pass isChildCatalogTarget and apply its normal
// per-tool authorization before exposing a result.
func childSearchToolDefinitions(s *Server, target string) []map[string]any {
	v, ok := childSearchCaches.Load(s)
	if !ok {
		return nil
	}
	s.mu.Lock()
	child, exists := s.exposedAgentByIDLocked(target)
	s.mu.Unlock()
	if !exists || !isChildMCPAgent(child) {
		return nil
	}
	fingerprint := childSearchFingerprint(s, child)
	cache := v.(*childSearchSchemaCache)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	var out []map[string]any
	for _, entry := range cache.entries {
		if entry.childID != target || entry.fingerprint != fingerprint || entry.loadedAt.IsZero() || s.childSearchGenerationChanged(entry, child) {
			continue
		}
		for _, tool := range cloneChildSearchTools(entry.tools) {
			out = append(out, tool)
		}
	}
	return out
}

// searchCatalogCoverage gives the main catalog builder a truthful snapshot.
// It never triggers a refresh; the request path calls childSearchCatalogForRequest
// once before indexing, which performs the bounded cold population.
func searchCatalogCoverage(s *Server, agents []Agent) map[string]any {
	coverage := map[string]any{"complete": true, "status": "complete", "missing": []string{}, "pending": 0, "failed": 0, "children": 0}
	cache, ok := childSearchCaches.Load(s)
	for _, agent := range agents {
		if !isChildMCPAgent(agent) {
			continue
		}
		coverage["children"] = intFromAny(coverage["children"]) + 1
		if !ok {
			coverage["complete"] = false
			coverage["pending"] = intFromAny(coverage["pending"]) + 1
			continue
		}
		c := cache.(*childSearchSchemaCache)
		c.mu.Lock()
		found, fresh, pending, failed := false, false, false, false
		for _, entry := range c.entries {
			if entry.childID != agent.AgentID {
				continue
			}
			found = true
			pending = pending || entry.refreshing
			failed = failed || entry.err != ""
			fresh = fresh || !entry.loadedAt.IsZero() && time.Since(entry.loadedAt) < childSearchSchemaTTL
		}
		c.mu.Unlock()
		if !found || !fresh || failed {
			coverage["complete"] = false
			coverage["missing"] = append(stringSlice(coverage["missing"]), agent.AgentID)
		}
		if pending {
			coverage["pending"] = intFromAny(coverage["pending"]) + 1
		}
		if !found || failed || !fresh && !pending {
			coverage["failed"] = intFromAny(coverage["failed"]) + 1
		}
	}
	if !truthy(coverage["complete"]) {
		coverage["status"] = "incomplete"
	}
	return coverage
}

// invalidateChildSearchSchemas removes cached descriptors for a parent. It is
// called by configuration/catalog lifecycle owners after add, edit, disable,
// or removal; fingerprint checks independently prevent stale rows meanwhile.
func (s *Server) invalidateChildSearchSchemas(parentID string) {
	v, ok := childSearchCaches.Load(s)
	if !ok {
		return
	}
	cache := v.(*childSearchSchemaCache)
	cache.mu.Lock()
	for key, entry := range cache.entries {
		if entry.parentID == parentID {
			delete(cache.entries, key)
		}
	}
	cache.mu.Unlock()
	cache.persist(s)
}
