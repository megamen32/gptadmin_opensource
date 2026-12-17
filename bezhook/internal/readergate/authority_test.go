package readergate_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
	"github.com/megamen32/gptadmin/bezhook/publisher/lease"
)

func gateCall(t *testing.T, h http.Handler, op string, content any) map[string]any {
	t.Helper()
	b, err := json.Marshal(map[string]any{"version": "0.1.0", "op": op, "content": content})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(b)))
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPersistenceFailureFailsClosed(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fail := false
	h := readergate.NewWithState("1MB", rand.Reader, func() time.Time { return now }, nil, nil, func(map[string]lease.Grant) error {
		if fail {
			return errors.New("disk failure")
		}
		return nil
	})
	metas := map[string]string{"reader_key": strings.Repeat("01", 32), "reader_name": "app", "reader_ttl": "1h"}
	login := gateCall(t, h, "Login", map[string]any{"metas": metas})["content"].(map[string]any)
	user := map[string]any{"run_id": login["run_id"], "metas": metas}
	proxy := map[string]any{"user": user, "proxy_name": "reader-app", "subdomain": "app", "proxy_type": "http"}
	if got := gateCall(t, h, "NewProxy", proxy); got["reject"] == true {
		t.Fatal(got)
	}
	fail = true
	if got := gateCall(t, h, "CloseProxy", map[string]any{"user": user, "proxy_name": "reader-app"}); got["reject"] != true {
		t.Fatal("failed release acknowledged")
	}
	if got := gateCall(t, h, "NewUserConn", map[string]any{"user": user, "proxy_name": "reader-app", "proxy_type": "http"}); got["reject"] != true {
		t.Fatal("gate did not fail closed")
	}
	if got := gateCall(t, h, "NewProxy", proxy); got["reject"] != true {
		t.Fatal("failed gate accepted retry")
	}
}

func TestClaimPersistenceFailureIsNotAcknowledged(t *testing.T) {
	h := readergate.NewWithState("1MB", rand.Reader, time.Now, nil, nil, func(map[string]lease.Grant) error { return errors.New("disk failure") })
	metas := map[string]string{"reader_key": strings.Repeat("01", 32), "reader_name": "app", "reader_ttl": "1h"}
	login := gateCall(t, h, "Login", map[string]any{"metas": metas})["content"].(map[string]any)
	user := map[string]any{"run_id": login["run_id"], "metas": metas}
	got := gateCall(t, h, "NewProxy", map[string]any{"user": user, "proxy_name": "reader-app", "subdomain": "app", "proxy_type": "http"})
	if got["reject"] != true {
		t.Fatal("failed claim acknowledged")
	}
	if got := gateCall(t, h, "NewWorkConn", map[string]any{"user": user}); got["reject"] != true {
		t.Fatal("failed claim usable")
	}
}

func TestNamedExpiryAndReclaim(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := readergate.NewWithClock("1MB", rand.Reader, func() time.Time { return now }, nil)
	metas := func(key string) map[string]string {
		return map[string]string{"reader_key": strings.Repeat(key, 32), "reader_name": "myapp", "reader_ttl": "1h", "reader_expires": "2099-01-01T00:00:00Z"}
	}
	login := func(m map[string]string) map[string]any {
		c := gateCall(t, h, "Login", map[string]any{"metas": m})["content"].(map[string]any)
		if _, ok := c["metas"].(map[string]any)["reader_expires"]; ok {
			t.Fatal("client expiry retained")
		}
		return map[string]any{"run_id": c["run_id"], "metas": m}
	}
	proxy := func(u map[string]any) map[string]any {
		return map[string]any{"user": u, "proxy_name": "reader-myapp", "subdomain": "myapp", "proxy_type": "http"}
	}
	connection := func(u map[string]any) map[string]any {
		return map[string]any{"user": u, "proxy_name": "reader-myapp", "proxy_type": "http"}
	}
	old := login(metas("01"))
	if got := gateCall(t, h, "NewProxy", proxy(old)); got["reject"] == true {
		t.Fatal(got)
	}
	got := gateCall(t, h, "NewUserConn", connection(old))
	exp := got["content"].(map[string]any)["user"].(map[string]any)["metas"].(map[string]any)["reader_expires"]
	if exp != now.Add(time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("expiry = %v", exp)
	}
	now = now.Add(30 * time.Minute)
	if got := gateCall(t, h, "NewProxy", proxy(old)); got["reject"] == true {
		t.Fatal(got)
	}
	now = now.Add(30 * time.Minute)
	if got := gateCall(t, h, "NewWorkConn", map[string]any{"user": old}); got["reject"] != true {
		t.Fatalf("expired work connection: %v", got)
	}
	if got := gateCall(t, h, "NewProxy", proxy(old)); got["reject"] != true {
		t.Fatalf("expired run reclaimed: %v", got)
	}
	newUser := login(metas("02"))
	if got := gateCall(t, h, "NewProxy", proxy(newUser)); got["reject"] == true {
		t.Fatal(got)
	}
	gateCall(t, h, "CloseProxy", map[string]any{"user": old, "proxy_name": "reader-myapp"})
	if got := gateCall(t, h, "NewUserConn", connection(newUser)); got["reject"] == true {
		t.Fatalf("stale close removed new grant: %v", got)
	}
}

func TestNamedLoginValidation(t *testing.T) {
	h := readergate.NewWithClock("1MB", rand.Reader, time.Now, map[string]bool{"existing": true})
	for _, tc := range []struct {
		name, ttl        string
		loginOK, proxyOK bool
	}{
		{"app", "1h", true, true}, {"admin", "1h", true, false}, {"existing", "1h", true, false},
		{"u-123", "1h", true, false}, {"123-host-abcd", "1h", true, false}, {"App", "1h", true, false},
		{"app", "0", false, false}, {"app", "73h", false, false}, {"app", "bad", false, false},
	} {
		metas := map[string]string{"reader_key": strings.Repeat("01", 32), "reader_name": tc.name, "reader_ttl": tc.ttl}
		got := gateCall(t, h, "Login", map[string]any{"metas": metas})
		if (got["reject"] != true) != tc.loginOK {
			t.Errorf("%q %q: %v", tc.name, tc.ttl, got)
			continue
		}
		if !tc.loginOK {
			continue
		}
		user := map[string]any{"run_id": got["content"].(map[string]any)["run_id"], "metas": metas}
		p := map[string]any{"user": user, "proxy_name": "reader-" + tc.name, "subdomain": tc.name, "proxy_type": "http"}
		result := gateCall(t, h, "NewProxy", p)
		if (result["reject"] != true) != tc.proxyOK {
			t.Errorf("proxy %q: %v", tc.name, result)
		}
	}
}

func TestConcurrentGateClaims(t *testing.T) {
	h := readergate.New("1MB", rand.Reader)
	users := make([]map[string]any, 2)
	for i, key := range []string{"01", "02"} {
		metas := map[string]string{"reader_key": strings.Repeat(key, 32), "reader_name": "myapp", "reader_ttl": "1h"}
		login := gateCall(t, h, "Login", map[string]any{"metas": metas})
		users[i] = map[string]any{"run_id": login["content"].(map[string]any)["run_id"], "metas": metas}
	}
	results := make([]map[string]any, 2)
	var wg sync.WaitGroup
	for i := range users {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = gateCall(t, h, "NewProxy", map[string]any{"user": users[i], "proxy_name": "reader-myapp", "subdomain": "myapp", "proxy_type": "http"})
		}(i)
	}
	wg.Wait()
	if (results[0]["reject"] == true) == (results[1]["reject"] == true) {
		t.Fatalf("expected one winner: %v", results)
	}
}

func TestNamedIdentityAndProxyRestrictions(t *testing.T) {
	h := readergate.New("1MB", rand.Reader)
	key := strings.Repeat("01", 32)
	login := func(name string) map[string]any {
		metas := map[string]string{"reader_key": key, "reader_name": name, "reader_ttl": "1h"}
		result := gateCall(t, h, "Login", map[string]any{"metas": metas})
		return map[string]any{"run_id": result["content"].(map[string]any)["run_id"], "metas": metas}
	}
	first := login("app")
	second := login("other")
	proxy := func(u map[string]any, name, kind string) map[string]any {
		return map[string]any{"user": u, "proxy_name": "reader-" + name, "subdomain": name, "proxy_type": kind}
	}
	if got := gateCall(t, h, "NewProxy", proxy(first, "app", "http")); got["reject"] == true {
		t.Fatal(got)
	}
	if got := gateCall(t, h, "NewProxy", proxy(second, "other", "http")); got["reject"] != true {
		t.Fatalf("identity claimed two names: %v", got)
	}
	if got := gateCall(t, h, "NewProxy", proxy(first, "app", "tcp")); got["reject"] != true {
		t.Fatalf("tcp accepted: %v", got)
	}
	if got := gateCall(t, h, "NewProxy", proxy(first, "app", "http")); got["reject"] == true {
		t.Fatalf("active retry rejected: %v", got)
	}
	forged := map[string]any{"run_id": first["run_id"], "metas": map[string]string{"reader_key": strings.Repeat("02", 32), "reader_name": "app", "reader_ttl": "1h"}}
	if got := gateCall(t, h, "NewUserConn", map[string]any{"user": forged, "proxy_name": "reader-app", "proxy_type": "http"}); got["reject"] != true {
		t.Fatalf("foreign identity accepted: %v", got)
	}
}

func TestPendingRunExpires(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := readergate.NewWithClock("1MB", rand.Reader, func() time.Time { return now }, nil)
	metas := map[string]string{"reader_key": strings.Repeat("01", 32), "reader_name": "app", "reader_ttl": "1h"}
	login := gateCall(t, h, "Login", map[string]any{"metas": metas})["content"].(map[string]any)
	user := map[string]any{"run_id": login["run_id"], "metas": metas}
	now = now.Add(5 * time.Minute)
	got := gateCall(t, h, "NewProxy", map[string]any{"user": user, "proxy_name": "reader-app", "subdomain": "app", "proxy_type": "http"})
	if got["reject"] != true {
		t.Fatalf("expired pending run accepted: %v", got)
	}
}

func TestDerivedReaderConnectionHooks(t *testing.T) {
	h := readergate.New("1MB", rand.Reader)
	key := strings.Repeat("01", 32)
	meta := map[string]string{"reader_key": key, "reader_expires": "forged"}
	login := gateCall(t, h, "Login", map[string]any{"metas": meta})["content"].(map[string]any)
	user := map[string]any{"run_id": login["run_id"], "metas": meta}
	raw, _ := hex.DecodeString(key)
	sum := sha256.Sum256(raw)
	name := "u-" + hex.EncodeToString(sum[:16])
	if got := gateCall(t, h, "NewProxy", map[string]any{"user": user, "proxy_name": "reader-" + name, "subdomain": name, "proxy_type": "http"}); got["reject"] == true {
		t.Fatal(got)
	}
	if got := gateCall(t, h, "NewWorkConn", map[string]any{"user": user}); got["reject"] == true {
		t.Fatal(got)
	}
	got := gateCall(t, h, "NewUserConn", map[string]any{"user": user, "proxy_name": "reader-" + name, "proxy_type": "http"})
	if got["reject"] == true {
		t.Fatal(got)
	}
	if _, ok := got["content"].(map[string]any)["user"].(map[string]any)["metas"].(map[string]any)["reader_expires"]; ok {
		t.Fatalf("forged expiry retained: %v", got)
	}
}
