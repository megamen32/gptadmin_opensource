package hub

import (
	"testing"
	"time"
)

func TestBearerCacheDeadlineBoundedByTTLAndTokenExpiry(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	if got := bearerCacheDeadline(now, map[string]any{}); !got.Equal(now.Add(nodeBearerCacheTTL)) {
		t.Fatal("no exp must use TTL", got)
	}
	soon := float64(now.Add(5 * time.Second).Unix())
	if got := bearerCacheDeadline(now, map[string]any{"exp": soon}); !got.Equal(now.Add(5 * time.Second)) {
		t.Fatal("exp before TTL must win", got)
	}
	if got := bearerCacheDeadline(now, map[string]any{"exp": float64(now.Unix())}); !got.IsZero() {
		t.Fatal("expired token must not be cached", got)
	}
}

func TestBearerCacheBindsToGenerationAndExpiry(t *testing.T) {
	var c nodeBearerCache
	now := time.Unix(1_000_000, 0)
	key := nodeBearerCacheKey{tokenDigest: "t", writerID: "w"}
	c.store(now, key, 7, "d7", map[string]any{"sub": "admin"})
	got, ok := c.lookup(now.Add(time.Second), key, 7, "d7")
	if !ok || got["sub"] != "admin" {
		t.Fatal("expected hit", got, ok)
	}
	got["sub"] = "mutated"
	if again, _ := c.lookup(now.Add(time.Second), key, 7, "d7"); again["sub"] != "admin" {
		t.Fatal("callers must receive an independent copy")
	}
	if _, ok := c.lookup(now.Add(time.Second), key, 8, "d7"); ok {
		t.Fatal("new generation must miss")
	}
	c.store(now, key, 7, "d7", map[string]any{"sub": "admin"})
	if _, ok := c.lookup(now.Add(time.Second), key, 7, "other"); ok {
		t.Fatal("changed authority digest must miss")
	}
	c.store(now, key, 7, "d7", map[string]any{"sub": "admin"})
	if _, ok := c.lookup(now.Add(nodeBearerCacheTTL+time.Second), key, 7, "d7"); ok {
		t.Fatal("entry must expire")
	}
}

func TestBearerCacheBoundedMemory(t *testing.T) {
	var c nodeBearerCache
	now := time.Unix(1_000_000, 0)
	for i := 0; i < nodeBearerCacheMax+50; i++ {
		c.store(now, nodeBearerCacheKey{tokenDigest: string(rune('a'+i%26)) + time.Duration(i).String()}, 1, "d", map[string]any{})
	}
	if len(c.entries) > nodeBearerCacheMax {
		t.Fatal("cache grew past bound", len(c.entries))
	}
}
