package hub

import (
	"sync"
	"time"
)

// A reader verifies every bearer against its enrolled writer over the network.
// Without reuse, one MCP call with several internal hops (owner reads, history,
// Tasks) repeats that round trip, exhausts the small admission slot pool and
// hits the writer timeout; a cold first heavy call then fails with
// owner_unavailable while a retry succeeds. A verified result is therefore
// reused for a short time, bound to the exact authority generation/digest it
// was verified under.
const nodeBearerCacheTTL = 2 * time.Minute

// nodeBearerStaleWindow is how long a previously verified token may still be
// accepted when the writer cannot be reached (transport, timeout, capacity or
// writer not ready). Revocation reaches a reader through the same writer link as
// an authority snapshot, so it changes the generation and drops these entries.
const nodeBearerStaleWindow = 15 * time.Minute
const nodeBearerCacheMax = 512

type nodeBearerCacheKey struct {
	tokenDigest string
	writerID    string
}

type nodeBearerCacheEntry struct {
	claims     map[string]any
	generation uint64
	digest     string
	expires    time.Time // fresh until
	staleUntil time.Time // usable only while the writer is unreachable
}

type nodeBearerCache struct {
	mu      sync.Mutex
	entries map[nodeBearerCacheKey]nodeBearerCacheEntry
}

// bearerClaimsExpiry returns the token's own expiry, if it carries a numeric exp.
func bearerClaimsExpiry(claims map[string]any) (time.Time, bool) {
	switch v := claims["exp"].(type) {
	case float64:
		return time.Unix(int64(v), 0), true
	case int64:
		return time.Unix(v, 0), true
	case int:
		return time.Unix(int64(v), 0), true
	}
	return time.Time{}, false
}

// bearerCacheDeadline is the pure expiry rule: never beyond the TTL and never
// beyond the token's own expiry. A zero result means the entry must not be kept.
func bearerCacheDeadline(now time.Time, claims map[string]any) time.Time {
	deadline := now.Add(nodeBearerCacheTTL)
	if exp, ok := bearerClaimsExpiry(claims); ok && exp.Before(deadline) {
		deadline = exp
	}
	if !deadline.After(now) {
		return time.Time{}
	}
	return deadline
}

// cloneBearerClaims lets callers mutate their copy (e.g. drop oauth_onboarded).
func cloneBearerClaims(claims map[string]any) map[string]any {
	out := make(map[string]any, len(claims))
	for k, v := range claims {
		out[k] = v
	}
	return out
}

func (e nodeBearerCacheEntry) valid(now time.Time, generation uint64, digest string) bool {
	return now.Before(e.expires) && e.generation == generation && e.digest == digest
}

func (e nodeBearerCacheEntry) validStale(now time.Time, generation uint64, digest string) bool {
	return now.Before(e.staleUntil) && e.generation == generation && e.digest == digest
}

// bearerStaleDeadline never goes past the token's own expiry.
func bearerStaleDeadline(now time.Time, claims map[string]any) time.Time {
	deadline := now.Add(nodeBearerStaleWindow)
	if exp, ok := bearerClaimsExpiry(claims); ok && exp.Before(deadline) {
		deadline = exp
	}
	return deadline
}

func (c *nodeBearerCache) lookup(now time.Time, key nodeBearerCacheKey, generation uint64, digest string) (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !entry.valid(now, generation, digest) {
		if !entry.validStale(now, generation, digest) {
			delete(c.entries, key)
		}
		return nil, false
	}
	return cloneBearerClaims(entry.claims), true
}

// lookupStale returns a token verified within the stale window under the same
// authority generation. Callers use it only after a writer-unreachable failure.
func (c *nodeBearerCache) lookupStale(now time.Time, key nodeBearerCacheKey, generation uint64, digest string) (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !entry.validStale(now, generation, digest) {
		return nil, false
	}
	return cloneBearerClaims(entry.claims), true
}

// forget drops a verification that the writer has since taken back.
func (c *nodeBearerCache) forget(key nodeBearerCacheKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

func (c *nodeBearerCache) store(now time.Time, key nodeBearerCacheKey, generation uint64, digest string, claims map[string]any) {
	deadline := bearerCacheDeadline(now, claims)
	if deadline.IsZero() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[nodeBearerCacheKey]nodeBearerCacheEntry)
	}
	if len(c.entries) >= nodeBearerCacheMax {
		for k, e := range c.entries {
			if !now.Before(e.staleUntil) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= nodeBearerCacheMax {
			return // Bounded memory: skip caching rather than evict a live entry.
		}
	}
	c.entries[key] = nodeBearerCacheEntry{claims: cloneBearerClaims(claims), generation: generation, digest: digest, expires: deadline, staleUntil: bearerStaleDeadline(now, claims)}
}
