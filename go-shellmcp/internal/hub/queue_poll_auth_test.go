package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDurableLeaseAuthRefusalAfterAcceptedCapability(t *testing.T) {
	const privateBody = "inert-proxy-auth-diagnostic"
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"authentication", http.StatusUnauthorized, ErrDurableQueueUnauthorized},
		{"authorization", http.StatusForbidden, ErrDurableQueueForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes, polls, other atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/queue/fixture-executor/durable-capability":
					probes.Add(1)
					_, _ = w.Write([]byte(`{"durable_accept":1}`))
				case "/queue/fixture-executor":
					polls.Add(1)
					http.Error(w, privateBody, tc.status)
				default:
					other.Add(1)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			_, found, err := New(srv.URL, nil, "inert-fixture-token", "", "").PollQueueDurable(context.Background(), Beat{Name: "fixture-executor"}, 1)
			if found || probes.Load() != 1 || polls.Load() != 1 || other.Load() != 0 {
				t.Fatalf("unexpected queue traffic: found=%t probe=%d poll=%d other=%d", found, probes.Load(), polls.Load(), other.Load())
			}
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "queue poll") {
				t.Fatal("expected a classified authentication/authorization error at the poll stage")
			}
			if strings.Contains(err.Error(), privateBody) {
				t.Fatal("queue poll error exposed raw HTTP response content")
			}
		})
	}
}
