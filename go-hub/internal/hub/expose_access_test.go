package hub

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// The router reads the grant and only then starts a run. A revoke or an
// expiry that lands in between must not open a stream from the old copy.
func TestExposeStreamRechecksGrantReadEarlier(t *testing.T) {
	for _, change := range []string{"revoke", "expiry"} {
		t.Run(change, func(t *testing.T) {
			t.Setenv("GPTADMIN_EXPOSE_BASE_DOMAIN", "x.test")
			t.Setenv("HUB_PUBLIC_URL", "https://hub.test")
			var hits atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = w.Write([]byte("backend " + r.URL.RequestURI()))
			}))
			t.Cleanup(backend.Close)
			u, _ := url.Parse(backend.URL)
			port, _ := strconv.Atoi(u.Port())
			base := time.Unix(1_800_000_000, 0)
			s := &Server{}
			s.cfg.AdminPassword = "fixture"
			s.cfg.Now = func() time.Time { return base }
			s.exposures.path = filepath.Join(t.TempDir(), "exposures.json")
			s.localExecutors = map[string]map[string]string{"shell:n1": {"server_id": "n1"}}
			out := exposeCreate(t, s, port, map[string]any{"private": false, "ttl_seconds": 60})
			link, id := out["url"].(string), out["id"].(string)

			// Park the request at the clock read that follows its grant
			// lookup; the grant changes while it still holds the copy it read.
			read, proceed := make(chan struct{}), make(chan struct{})
			var clockReads atomic.Int32
			s.cfg.Now = func() time.Time {
				first := clockReads.Add(1) == 1
				if first {
					close(read)
					<-proceed
				}
				if change == "expiry" && !first {
					return base.Add(time.Minute + time.Second)
				}
				return base
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				s.withExposeIngress(http.NotFoundHandler()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, link+"page", nil))
				done <- w
			}()
			<-read
			if change == "revoke" {
				res, status := s.exposeForRequest(httptest.NewRequest(http.MethodPost, "https://hub.test/mcp", nil), map[string]any{"action": "revoke", "id": id})
				if status != http.StatusOK || res["status"] != "revoked" {
					t.Fatalf("owner revoke: %d %v", status, res)
				}
			}
			close(proceed)
			w := <-done
			if hits.Load() != 0 || w.Code == http.StatusOK {
				t.Errorf("stream opened from the grant read before the %s: status %d body %q, service hits %d",
					change, w.Code, w.Body.String(), hits.Load())
			}

			// A request that reads the grant afterwards is refused outright.
			want := http.StatusNotFound
			if change == "expiry" {
				want = http.StatusGone
			}
			if w := exposeDo(s, link+"page"); w.Code != want {
				t.Errorf("request after the %s: %d, want %d", change, w.Code, want)
			}
		})
	}
}

// A grant on one target covers the services on that target's own loopback.
// Any other destination would use the target as a pivot into its network.
func TestExposeCreateRefusesDestinationBeyondTarget(t *testing.T) {
	s, _, port := exposeFixture(t)
	allowed := AccessProfile{ID: "app", Version: 1, AccessMode: accessModeFull, AllowedTargets: []string{"shell:n1"}, AllowedTools: []string{exposeToolName}}
	caller := func(profile AccessProfile) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "https://hub.test/mcp", nil)
		r = requestWithAuthClaims(r, map[string]any{"sub": "app", "client_id": "app", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull})
		return requestWithAccessProfile(r, profile)
	}
	create := func(profile AccessProfile, host string) (map[string]any, int) {
		return s.exposeForRequest(caller(profile), map[string]any{"action": "create", "target": "n1", "port": port, "host": host, "private": false})
	}

	for _, host := range []string{"", "127.0.0.1", "127.0.0.2", "::1", "localhost"} {
		res, status := create(allowed, host)
		if status != http.StatusOK {
			t.Errorf("loopback destination %q: %d %v", host, status, res)
		}
		want := host
		if want == "" {
			want = "127.0.0.1"
		}
		if status == http.StatusOK && res["host"] != want {
			t.Errorf("destination %q granted as %v", host, res["host"])
		}
	}
	for _, host := range []string{"203.0.113.10", "203.0.113.10", "169.254.169.254", "db.internal", "0.0.0.0", "::ffff:203.0.113.10", "127.0.0.1.example.com"} {
		if res, status := create(allowed, host); status != http.StatusForbidden {
			t.Errorf("destination %q outside the target: %d %v, want 403", host, status, res)
		}
	}
	// Only loopback destinations were granted.
	res, status := s.exposeForRequest(caller(allowed), map[string]any{"action": "list"})
	granted, _ := res["exposures"].([]map[string]any)
	if status != http.StatusOK || len(granted) != 5 {
		t.Fatalf("list: %d %v", status, res)
	}
	for _, g := range granted {
		host, _ := g["host"].(string)
		if host != "localhost" && !(net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()) {
			t.Errorf("grant for a destination outside the target: %v", g)
		}
	}

	// The profile still gates the tool and the target themselves.
	noTool := allowed
	noTool.ID, noTool.AllowedTools = "no-tool", []string{"status"}
	if _, status := create(noTool, "127.0.0.1"); status != http.StatusForbidden {
		t.Errorf("profile without expose_service: %d, want 403", status)
	}
	otherTarget := allowed
	otherTarget.ID, otherTarget.AllowedTargets = "other-target", []string{"shell:other"}
	if _, status := create(otherTarget, "127.0.0.1"); status != http.StatusForbidden {
		t.Errorf("profile without the target: %d, want 403", status)
	}
}
