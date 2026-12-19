package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDurableProbeDistinguishesAuthorizationFromCapability(t *testing.T) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	valid := hex.EncodeToString(secret[:])
	const privateBody = "synthetic-private-diagnostic"
	const configured = "/queue/fixture-executor"
	for _, tc := range []struct {
		name, token string
		result      int
		want        string
		poll        int64
	}{
		{"configured-valid-credential", valid, http.StatusOK, "", 1},
		{"wrong-credential", valid + "-wrong", http.StatusOK, "Hub rejected durable queue authentication (HTTP 401)", 0},
		{"missing-credential", "", http.StatusOK, "Hub rejected durable queue authentication (HTTP 401)", 0},
		{"authenticated-but-denied", valid, http.StatusForbidden, "Hub denied durable queue capability (HTTP 403)", 0},
		{"capability-not-present", valid, http.StatusNotFound, "Hub does not support durable queue acceptance", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes, polls, unexpected atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case configured + "/durable-capability":
					probes.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+valid {
						http.Error(w, privateBody, http.StatusUnauthorized)
						return
					}
					if tc.result != http.StatusOK {
						http.Error(w, privateBody, tc.result)
						return
					}
					_, _ = w.Write([]byte(`{"durable_accept":1}`))
				case configured:
					polls.Add(1)
					if r.Header.Get("Authorization") != "Bearer "+valid || r.URL.Query().Get("durable_accept") != "1" {
						unexpected.Add(1)
					}
					_, _ = w.Write([]byte(`{}`))
				default:
					unexpected.Add(1)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			_, found, err := New(srv.URL, nil, tc.token, "", "").PollQueueDurable(context.Background(), Beat{Name: "fixture-executor"}, 1)
			if found || probes.Load() != 1 || polls.Load() != tc.poll || unexpected.Load() != 0 {
				t.Fatalf("unexpected probe/poll path: found=%t probes=%d polls=%d unexpected=%d", found, probes.Load(), polls.Load(), unexpected.Load())
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid credential failed: %v", err)
				}
				return
			}
			if err != nil && (strings.Contains(err.Error(), privateBody) || strings.Contains(err.Error(), valid)) {
				t.Fatal("diagnostic exposed fixture secrets or the response body")
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("expected diagnostic %q, got %v", tc.want, err)
			}

		})
	}
}
