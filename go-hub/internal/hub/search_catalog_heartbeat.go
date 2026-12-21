package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
)

type searchCatalogSubscriber struct {
	request *http.Request
	seen    time.Time
}

// Never reuse the subscriber's authority snapshot on an open connection.
func (s *Server) currentCatalogRequest(captured *http.Request) (*http.Request, bool) {
	ctx := context.WithValue(captured.Context(), accessProfileContextKey{}, nil)
	ctx = context.WithValue(ctx, authClaimsContextKey{}, nil)
	ctx = context.WithValue(ctx, personalRootKey{}, nil)
	ctx = context.WithValue(ctx, authAdmissionReleaseKey{}, nil)
	r := captured.Clone(ctx)
	if s.authContinuityEnabled() {
		guard := &authAdmissionGuard{}
		defer guard.release()
		var err error
		r, err = s.acquireAuthSnapshotAdmission(r, guard)
		if err != nil {
			return nil, false
		}
	}
	if !s.mcpAuth(httptest.NewRecorder(), r) || childSearchScope(r) != childSearchScope(captured) || !s.catalogScopeOpen(r) {
		return nil, false
	}
	before, _ := captured.Context().Value(personalRootKey{}).(AccessProfile)
	after, _ := r.Context().Value(personalRootKey{}).(AccessProfile)
	if before.ID != after.ID || before.Version != after.Version {
		return nil, false
	}
	return r, true
}

func (s *Server) catalogScopeOpen(r *http.Request) bool {
	scope, scoped := r.Context().Value(connectionContextKey{}).(connectionScope)
	if !scoped {
		return true
	}
	if !s.managedConnectionStreamAuthorized(r, scope.Target) {
		return false
	}
	principal, now := connectionPrincipal(r), time.Now()
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	for _, session := range s.connectionSessions {
		if session.Scope == scope.Key && session.Target == scope.Target && session.Instance == scope.Instance && session.Principal == principal && !session.Closing && now.Before(session.Expires) {
			if id := r.Header.Get("Mcp-Session-Id"); id != "" && strings.HasPrefix(r.URL.Path, "/connection/") {
				bound, ok := s.connectionSessions[id]
				return ok && bound.Scope == scope.Key && !bound.Closing && now.Before(bound.Expires)
			}
			return true
		}
	}
	return false
}

// Keep authentication only in memory and only for recently active callers.
// Persisted catalog keys contain a digest, not reusable credentials.
func (c *childSearchSchemaCache) subscribe(s *Server, r *http.Request) bool {
	if r == nil {
		return false
	}
	key := childSearchScope(r)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	if c.subscribers == nil {
		c.subscribers = map[string]searchCatalogSubscriber{}
	}
	_, exists := c.subscribers[key]
	if !exists && len(c.subscribers) >= 512 {
		oldestKey := ""
		var oldest time.Time
		for k, item := range c.subscribers {
			if oldestKey == "" || item.seen.Before(oldest) {
				oldestKey = k
				oldest = item.seen
			}
		}
		delete(c.subscribers, oldestKey)
	}
	c.subscribers[key] = searchCatalogSubscriber{r.Clone(context.WithoutCancel(r.Context())), time.Now()}
	c.mu.Unlock()
	if !exists {
		c.scheduleRefresh(s, "", key)
	}
	return !exists
}
func (c *childSearchSchemaCache) refreshParent(s *Server, parentID string, onlyScope ...string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	requests := []*http.Request{}
	for key, item := range c.subscribers {
		if len(onlyScope) > 0 && key != onlyScope[0] {
			continue
		}
		if time.Since(item.seen) > 15*time.Minute {
			delete(c.subscribers, key)
			continue
		}
		requests = append(requests, item.request)
	}
	c.mu.Unlock()
	for _, captured := range requests {
		// Re-run the normal authentication/binding path. A client can be
		// revoked or bound to a restricted profile after its last search.
		r, valid := s.currentCatalogRequest(captured)
		if !valid {
			c.mu.Lock()
			key := childSearchScope(captured)
			if c.subscribers[key].request == captured {
				delete(c.subscribers, key)
			}
			c.mu.Unlock()
			continue
		}
		s.mu.Lock()
		visible := s.publicAgentsLocked(r)
		s.mu.Unlock()
		for _, child := range visible {
			if !isChildMCPAgent(child) || (parentID != "" && firstString(child.Meta, "parent_server_id") != parentID) || !s.childCatalogRefreshable(child) || !profileAllowsTarget(r, child.AgentID) || !agentOwnerProfileAllowed(r, child) {
				continue
			}
			fp := childSearchFingerprint(s, child)
			// A failed personal read can retire its own scope. Apply its retry
			// delay before allocating a replacement, never to a sibling.
			if firstString(child.Meta, "owner_profile_id") != "" {
				c.mu.Lock()
				backoff := c.recentFailureLocked(s, childSearchCacheKey(r, child), fp, child) != nil
				c.mu.Unlock()
				if backoff {
					continue
				}
			}
			childRequest := s.personalChildRequest(r, child)
			if !catalogChildAllowed(childRequest, child) {
				continue
			}
			key := childSearchCacheKey(childRequest, child)
			c.mu.Lock()
			fresh := childSearchEntryFresh(c.entries[key], fp) && !s.childSearchGenerationChanged(c.entries[key], child)
			c.mu.Unlock()
			if !fresh {
				c.startChildSearchRefresh(s, childRequest, child, key, fp)
			}
		}
	}
}

func (s *Server) childCatalogRefreshable(child Agent) bool {
	if !childSearchUnreachable(child) {
		return true
	}
	if child.Status != "failed" {
		return false
	}
	// A failed protocol probe is recoverable while its executor is online.
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.agents[firstString(child.Meta, "parent_server_id")]
	return parent != nil && parent.Status == "online" && truthy(parent.Meta["approved"]) && firstString(mapValue(mapValue(child.Meta["health"])["process"]), "state") != "exited"
}
func (s *Server) refreshSearchCatalogHeartbeat(parentID string) {
	if parentID != "" && !strings.HasPrefix(parentID, "shell:") {
		parentID = "shell:" + parentID
	}
	if v, ok := childSearchCaches.Load(s); ok {
		v.(*childSearchSchemaCache).scheduleRefresh(s, parentID)
	}
}

func (s *Server) childSearchCatalogDigest(child Agent) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parent := s.agents[firstString(child.Meta, "parent_server_id")]
	if parent == nil {
		return ""
	}
	for _, raw := range sliceValue(parent.Meta["mcp_agents"]) {
		descriptor := mapValue(raw)
		if firstString(descriptor, "ref") == firstString(child.Meta, "child_ref") {
			return firstString(descriptor, "catalog_digest")
		}
	}
	return ""
}

func (c *childSearchSchemaCache) scheduleRefresh(s *Server, parentID string, scope ...string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.wg.Add(1)
	c.mu.Unlock()
	go func() { defer c.wg.Done(); c.refreshParent(s, parentID, scope...) }()
}
func (c *childSearchSchemaCache) close() {
	c.mu.Lock()
	c.closed = true
	c.subscribers = nil
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *registeredRootSchemaCache) close() { c.mu.Lock(); c.closed = true; c.mu.Unlock(); c.wg.Wait() }

func (s *Server) childSearchGenerationChanged(entry *childSearchSchemaEntry, child Agent) bool {
	if entry == nil {
		return false
	}
	generation := s.childSearchCatalogDigest(child)
	if generation == "" {
		// Allow a restart to republish the digest, but never keep a now
		// unversioned snapshot fresh forever.
		return entry.versioned && time.Since(entry.loadedAt) >= childSearchSchemaTTL
	}
	return generation != entry.catalogDigest
}
