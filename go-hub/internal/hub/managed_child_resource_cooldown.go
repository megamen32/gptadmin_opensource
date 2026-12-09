package hub

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

const resourceCooldownLimit = 128
const resourceCooldownTTL = time.Minute

type resourceCooldownEntry struct {
	failures      int
	next, expires time.Time
}
type managedResourceCooldown struct {
	mu      sync.Mutex
	entries map[string]resourceCooldownEntry
}

var resourceCooldown managedResourceCooldown

func (c *managedResourceCooldown) prune(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
}

func (c *managedResourceCooldown) failed(key string, now time.Time, jitter byte) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]resourceCooldownEntry)
	}
	c.prune(now)
	entry, exists := c.entries[key]
	if !exists && len(c.entries) >= resourceCooldownLimit {
		return 0
	}
	if entry.failures < 7 {
		entry.failures++
	}
	delay := 100 * time.Millisecond * time.Duration(1<<uint(entry.failures-1))
	delay += delay * time.Duration(jitter) / 510
	if delay > 5*time.Second {
		delay = 5 * time.Second
	}
	entry.next = now.Add(delay)
	entry.expires = now.Add(resourceCooldownTTL)
	c.entries[key] = entry
	return delay
}

func (c *managedResourceCooldown) success(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *managedResourceCooldown) wait(ctx context.Context, key string, authorized func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	now := time.Now()
	c.prune(now)
	entry, exists := c.entries[key]
	full := !exists && len(c.entries) >= resourceCooldownLimit
	c.mu.Unlock()
	if full {
		return errors.New("resource reconnect cooldown capacity reached")
	}
	if delay := time.Until(entry.next); exists && delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !authorized() {
		c.success(key)
		return &resourcewire.Error{Code: resourcewire.Auth}
	}
	if exists {
		resourceRelayMetrics.reconnect.Add(1)
	}
	return nil
}
