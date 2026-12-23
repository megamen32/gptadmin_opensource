package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/hubroute"
)

func TestReviewedQueueFailbackRoute(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		marked, pin, reject  bool
		wantSeed, wantDenied bool
	}{
		{"marked_reader_pinned", true, true, false, true, false},
		{"marked_reader_no_pin", true, false, false, true, false},
		{"active_alternate_unmarked", false, true, false, false, false},
		{"legacy_unmarked_indistinguishable", false, false, false, false, false},
		{"seed_denies_auth", true, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var outage, ready atomic.Bool
			var seedLease, seedProbe, alternatePoll, alternateProbe atomic.Int32
			alt := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("wrong alternate request")
					w.WriteHeader(401)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/durable-capability") {
					alternateProbe.Add(1)
					fmt.Fprint(w, `{"durable_accept":1}`)
					return
				}
				alternatePoll.Add(1)
				if tc.marked {
					w.Header().Set("X-GPTAdmin-Queue-Route", "reader")
				}
				fmt.Fprint(w, `{}`)
			}))
			defer alt.Close()
			seed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("wrong seed request")
					w.WriteHeader(401)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/durable-capability") {
					seedProbe.Add(1)
					if outage.Load() {
						w.WriteHeader(503)
						return
					}
					if ready.Load() && tc.reject {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"durable_accept":1}`)
					return
				}
				if outage.Load() {
					t.Error("leased during seed outage")
					w.WriteHeader(503)
					return
				}
				w.Header().Set(hubroute.Header, alt.URL)
				if ready.Load() {
					if r.URL.Query().Get("durable_accept") != "1" {
						t.Error("unverified lease")
					}
					seedLease.Add(1)
					fmt.Fprint(w, `{"id":"fixture-pending","tool_name":"fixture"}`)
					return
				}
				fmt.Fprint(w, `{}`)
			}))
			defer seed.Close()
			seedURL := seed.URL
			pin := ""
			if tc.pin {
				u, _ := url.Parse(seed.URL)
				u.Host = "example.com:" + u.Port()
				seedURL = u.String()
				pin = "127.0.0.1"
			}
			client := New(seedURL, nil, "fixture", "", pin)
			// Retain actual production dialer and redirect refusal; install only the
			// httptest certificate trust. It covers example.com and loopback IP.
			transport := client.HTTP.Transport.(*http.Transport)
			transport.TLSClientConfig = seed.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			client.unpinned = alt.Client()
			ctx := context.Background()
			beat := Beat{Name: "fixture"}
			if _, ok, err := client.PollQueueDurable(ctx, beat, 1); err != nil || ok {
				t.Fatalf("initial seed poll ok=%v err=%v", ok, err)
			}
			outage.Store(true)
			if _, ok, err := client.PollQueueDurable(ctx, beat, 1); err == nil || ok || alternatePoll.Load() != 0 {
				t.Fatalf("failed seed request replayed or hidden: %v %v", ok, err)
			}
			ready.Store(true)
			outage.Store(false)
			if _, ok, err := client.PollQueueDurable(ctx, beat, 1); err != nil || ok || alternatePoll.Load() != 1 {
				t.Fatalf("alternate request ok=%v err=%v polls=%d", ok, err, alternatePoll.Load())
			}
			before := seedProbe.Load()
			job, ok, err := client.PollQueueDurable(ctx, beat, 1)
			if tc.wantDenied {
				if err != ErrDurableQueueForbidden || ok || seedLease.Load() != 0 || alternatePoll.Load() != 1 {
					t.Fatalf("denied seed became fallback/lease: %v %v leases=%d", ok, err, seedLease.Load())
				}
				return
			}
			if tc.wantSeed {
				if err != nil || !ok || job.ID != "fixture-pending" || seedLease.Load() != 1 || seedProbe.Load() != before+1 || alternatePoll.Load() != 1 {
					t.Fatalf("marked reader failback failed: job=%q ok=%v err=%v seedProbe=%d seedLease=%d alternatePoll=%d", job.ID, ok, err, seedProbe.Load(), seedLease.Load(), alternatePoll.Load())
				}
			} else if err != nil || ok || seedLease.Load() != 0 || seedProbe.Load() != before || alternatePoll.Load() != 2 || alternateProbe.Load() != 2 {
				t.Fatalf("unmarked authorized alternate was displaced: ok=%v err=%v seedLease=%d seedProbe=%d alternatePoll=%d", ok, err, seedLease.Load(), seedProbe.Load(), alternatePoll.Load())
			}
		})
	}
}
