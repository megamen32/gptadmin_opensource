package hub

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBearerCacheServesStaleOnlyWhenAllowedAndWithinWindow(t *testing.T) {
	var c nodeBearerCache
	now := time.Unix(1_000_000, 0)
	key := nodeBearerCacheKey{tokenDigest: "t", writerID: "w"}
	c.store(now, key, 7, "d7", map[string]any{"sub": "admin", "exp": float64(now.Add(24 * time.Hour).Unix())})
	if _, ok := c.lookup(now.Add(nodeBearerCacheTTL+time.Second), key, 7, "d7"); ok {
		t.Fatal("a fresh lookup must miss after the TTL")
	}
	got, ok := c.lookupStale(now.Add(nodeBearerCacheTTL+time.Second), key, 7, "d7")
	if !ok || got["sub"] != "admin" {
		t.Fatal("a recently verified token may be reused while the writer is unreachable", got, ok)
	}
	got["sub"] = "changed"
	if again, _ := c.lookupStale(now.Add(time.Minute), key, 7, "d7"); again["sub"] != "admin" {
		t.Fatal("stale claims must be an independent copy")
	}
	if _, ok := c.lookupStale(now.Add(nodeBearerStaleWindow+time.Second), key, 7, "d7"); ok {
		t.Fatal("beyond the stale window the writer must decide")
	}
	if _, ok := c.lookupStale(now.Add(time.Minute), key, 8, "d7"); ok {
		t.Fatal("a new authority generation invalidates stale entries")
	}
	if _, ok := c.lookupStale(now.Add(time.Minute), key, 7, "other"); ok {
		t.Fatal("a changed authority digest invalidates stale entries")
	}
}

func TestBearerCacheNeverOutlivesTokenExpiryEvenStale(t *testing.T) {
	var c nodeBearerCache
	now := time.Unix(1_000_000, 0)
	key := nodeBearerCacheKey{tokenDigest: "t"}
	c.store(now, key, 1, "d", map[string]any{"exp": float64(now.Add(2 * time.Minute).Unix())})
	if _, ok := c.lookupStale(now.Add(3*time.Minute), key, 1, "d"); ok {
		t.Fatal("an expired token must not be served from the stale window")
	}
}

func TestStaleWhileErrorEligibleFailures(t *testing.T) {
	for _, reason := range []nodeBearerUnavailableReason{nodeBearerReasonTransport, nodeBearerReasonTimeout, nodeBearerReasonCapacity, nodeBearerReasonWriterStatus} {
		if !staleServableFailure(&nodeBearerAdmissionError{unavailable: true, reason: reason}) {
			t.Fatalf("%s must allow a stale hit", reason)
		}
	}
	for _, cause := range []string{"tls", "other", "canceled"} {
		if staleServableFailure(&nodeBearerAdmissionError{unavailable: true, reason: nodeBearerReasonTransport, cause: cause}) {
			t.Fatalf("a %s failure is not an outage", cause)
		}
	}
	for _, err := range []error{nil, &nodeBearerAdmissionError{}, &nodeBearerAdmissionError{unavailable: true, reason: nodeBearerReasonProof}, &nodeBearerAdmissionError{unavailable: true, reason: nodeBearerReasonSource}} {
		if staleServableFailure(err) {
			t.Fatalf("%v must not allow a stale hit (rejection or proof conflict)", err)
		}
	}
}

// A reader that verified a token a minute ago keeps accepting it while the
// writer cannot be reached; once the writer answers again, its verdict wins.
func TestNodeBearerAdmissionServesRecentlyVerifiedTokenDuringWriterOutage(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	var down bool
	writerHandler := writer.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		writerHandler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	member.nodeIdentity.WriterURL = proxy.URL
	req := httptest.NewRequest("POST", "https://member.example/mcp", nil)
	if _, err := member.verifyNodeWriterBearer(req, token); err != nil {
		t.Fatalf("first verification: %v", err)
	}
	// Expire the fresh window without waiting 30 s.
	member.nodeBearerCache.mu.Lock()
	for k, e := range member.nodeBearerCache.entries {
		e.expires = time.Now().Add(-time.Second)
		member.nodeBearerCache.entries[k] = e
	}
	member.nodeBearerCache.mu.Unlock()
	down = true
	if claims, err := member.verifyNodeWriterBearer(req, token); err != nil || claims["client_id"] != "fixture-oauth" {
		t.Fatalf("recently verified token must pass during the outage: %v %v", claims, err)
	}
	if _, err := member.verifyNodeWriterBearer(req, "not-a-token-the-writer-ever-saw"); err == nil {
		t.Fatal("an unknown token must still fail during the outage")
	}
}

// A rejection and a TLS failure both leave nothing to fall back on.
func TestStaleVerificationEndsWithRejectionAndNeverCoversTLS(t *testing.T) {
	_, member, token, _ := bearerAdmissionNodes(t)
	address := member.nodeIdentity.WriterURL
	req := httptest.NewRequest("POST", "https://member.example/mcp", nil)
	verify := func(url string) error {
		member.nodeBearerCache.mu.Lock()
		for k, e := range member.nodeBearerCache.entries {
			e.expires = time.Now().Add(-time.Second)
			member.nodeBearerCache.entries[k] = e
		}
		member.nodeBearerCache.mu.Unlock()
		member.nodeIdentity.WriterURL = url
		_, err := member.verifyNodeWriterBearer(req, token)
		return err
	}
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer denied.Close()
	const down = "http://127.0.0.1:1"
	if err := verify(address); err != nil {
		t.Fatal(err)
	}
	if verify(untrusted.URL) == nil {
		t.Fatal("a certificate failure was taken for an outage")
	}
	if err := verify(down); err != nil {
		t.Fatalf("an outage after a certificate failure: %v", err)
	}
	if verify(denied.URL) == nil {
		t.Fatal("a rejected token was admitted")
	}
	if verify(down) == nil {
		t.Fatal("an outage brought a rejected token back")
	}
}
