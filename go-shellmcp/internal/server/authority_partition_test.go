package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// This is a deterministic application partition, not a quorum election. Seven
// synthetic callers traverse two real loopback relays; only an owner can fence
// the executor. The unstable-key control proves the effect counter can detect a
// double execution even if both native admissions pass.
func TestSignedAuthorityAndJournalAcrossTwoRelayPartition(t *testing.T) {
	for _, stable := range []bool{false, true} {
		t.Run(fmt.Sprintf("stable_key=%t", stable), func(t *testing.T) {
			dir := t.TempDir()
			state := filepath.Join(dir, "authority")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			public, private, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			_, foreign, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			trust := authority.ExplicitTrust{Owner: "owner", Executor: "fixture", OwnerPublicKey: public, Coordinators: []string{"coord-a", "coord-b"}}
			admission, err := authority.OpenSigned(state, trust, true)
			if err != nil {
				t.Fatal(err)
			}
			signPolicy := func(p authority.Policy, key ed25519.PrivateKey) authority.SignedPolicy {
				raw, e := authority.PolicySigningBytes(p)
				if e != nil {
					t.Fatal(e)
				}
				return authority.SignedPolicy{Record: p, Signature: ed25519.Sign(key, raw)}
			}
			applyFence := func(a *authority.Admission, c string, n uint64) {
				f := authority.Fence{Owner: "owner", Executor: "fixture", Coordinator: c, Epoch: n}
				raw, e := authority.FenceSigningBytes(f)
				if e != nil {
					t.Fatal(e)
				}
				if e = a.ApplyFence(authority.SignedFence{Record: f, Signature: ed25519.Sign(private, raw)}); e != nil {
					t.Fatal(e)
				}
			}
			policy := authority.Policy{Owner: "owner", Executor: "fixture", Subject: "client", Version: 1, Rights: []string{"write"}}
			original := signPolicy(policy, private)
			if e := admission.ApplyPolicy(original); e != nil {
				t.Fatal(e)
			}
			applyFence(admission, "coord-a", 1)

			type packet struct {
				Peer              int
				Subject, Key, Job string
				Epoch             uint64
			}
			var switchMode atomic.Int32
			var latest atomic.Pointer[authority.Admission]
			latest.Store(admission)
			var executor atomic.Pointer[Server]
			receipts := make(chan hub.TaskResult, 64)
			effectPath := filepath.Join(dir, "effects.log")
			relay := func(side int, coordinator string) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/attempt" {
						var result hub.TaskResult
						if json.NewDecoder(r.Body).Decode(&result) != nil || result.ID == "" {
							w.WriteHeader(404)
							return
						}
						receipts <- result
						_, _ = w.Write([]byte(`{"ok":true}`))
						return
					}
					var p packet
					if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&p) != nil || p.Peer < 0 || p.Peer > 6 {
						w.WriteHeader(400)
						return
					}
					if switchMode.Load() == 1 && (p.Peer < 5) != (side == 0) {
						w.WriteHeader(503)
						return
					}
					req := authority.Attempt{Owner: "owner", Executor: "fixture", Subject: p.Subject, Coordinator: coordinator, Epoch: p.Epoch, Right: "write"}
					e := latest.Load().Admit(coordinator, req, func(a authority.Attempt) error { return nil }, func(a authority.Attempt) error {
						executor.Load().performOperation(p.Key, hub.TaskResult{ID: p.Job}, "identical-safe-effect", func() hub.TaskResult {
							f, e := os.OpenFile(effectPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
							if e != nil {
								return hub.TaskResult{ID: p.Job, Error: e.Error()}
							}
							_, e = f.WriteString("effect\n")
							closeErr := f.Close()
							if e != nil || closeErr != nil {
								return hub.TaskResult{ID: p.Job, Error: "test effect failed"}
							}
							return hub.TaskResult{ID: p.Job, Result: "native-effect-receipt"}
						})
						return nil
					})
					if e != nil {
						w.WriteHeader(403)
						return
					}
					if p.Job == "first" {
						w.WriteHeader(503)
						return
					} // lose response after committing
					w.WriteHeader(202)
				}))
			}
			one, two := relay(0, "coord-a"), relay(1, "coord-b")
			defer one.Close()
			defer two.Close()
			cfg := Config{Name: "fixture", HubURL: one.URL, IdentityDir: filepath.Join(dir, "id"), OutboxDir: filepath.Join(dir, "out")}
			s := New(cfg)
			executor.Store(s)
			open := true
			defer func() {
				if open {
					executor.Load().Close()
				}
			}()
			// This local fixture waits for durable writes and an inert process,
			// which can exceed two seconds under race instrumentation and
			// contended disks. The timeout bounds the test, not production
			// admission or receipt latency.
			client := &http.Client{Timeout: 10 * time.Second}
			call := func(target *httptest.Server, p packet, want int) {
				t.Helper()
				data, _ := json.Marshal(p)
				r, e := client.Post(target.URL+"/attempt", "application/json", bytes.NewReader(data))
				if e != nil {
					t.Fatal(e)
				}
				r.Body.Close()
				if r.StatusCode != want {
					t.Fatalf("job %s via peer %d: status %d, want %d", p.Job, p.Peer, r.StatusCode, want)
				}
			}
			key := strings.Repeat("a", 64)
			call(one, packet{0, "client", key, "first", 1}, 503)
			switchMode.Store(1)
			fenceBefore := latest.Load()
			applyFence(fenceBefore, "coord-b", 2)
			s.Close()
			open = false
			resumed, e := authority.OpenSigned(state, trust, true)
			if e != nil {
				t.Fatal(e)
			}
			latest.Store(resumed)
			executor.Store(New(cfg))
			open = true
			for i := 0; i < 5; i++ {
				call(one, packet{i, "client", strings.Repeat("b", 64), fmt.Sprint("stale-", i), 1}, 403)
				call(two, packet{i, "client", key, fmt.Sprint("cut-", i), 2}, 503)
			}
			retryKey := key
			if !stable {
				retryKey = strings.Repeat("c", 64)
			}
			call(two, packet{5, "client", retryKey, "retry", 2}, 202)
			call(two, packet{6, "client", retryKey, "retry-sibling", 2}, 202)
			switchMode.Store(0)
			policy.Version = 2
			policy.Rights = nil
			if e := resumed.ApplyPolicy(signPolicy(policy, private)); e != nil {
				t.Fatal(e)
			}
			if e := resumed.ApplyPolicy(original); !errors.Is(e, authority.ErrStale) {
				t.Fatalf("stale grant was not rejected: %v", e)
			}
			policy.Version = 3
			policy.Rights = []string{"write"}
			if e := resumed.ApplyPolicy(signPolicy(policy, foreign)); !errors.Is(e, authority.ErrDenied) {
				t.Fatalf("foreign signer was not rejected: %v", e)
			}
			call(two, packet{1, "client", key, "revoked-after-heal", 2}, 403)
			call(two, packet{5, "foreign-subject", key, "foreign-after-heal", 2}, 403)
			disk, e := os.ReadFile(effectPath)
			if e != nil {
				t.Fatal(e)
			}
			want := 2
			if stable {
				want = 1
			}
			if count := bytes.Count(disk, []byte("effect\n")); count != want {
				t.Fatalf("native effects: %d want %d", count, want)
			}
			seen := map[string]bool{}
			for len(receipts) > 0 {
				r := <-receipts
				if r.Result == "native-effect-receipt" {
					seen[r.ID] = true
				}
			}
			if !seen["first"] || !seen["retry"] || !seen["retry-sibling"] {
				t.Fatalf("expected retained/replayed native receipts: %v", seen)
			}
		})
	}
}
