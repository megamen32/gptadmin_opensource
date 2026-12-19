package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPlannedCapabilityRejectsUnboundChallenges(t *testing.T) {
	now := time.Unix(100, 0)
	actual := plannedCapabilityIdentity{
		PID: 900, Build: "1251", Invocation: strings.Repeat("a", 32), Commit: strings.Repeat("b", 40),
		Node: "enrolled-b", Coordinator: "mesh-a", Generation: 7,
	}
	for _, tc := range []struct {
		name   string
		status int
		change func(*plannedCapabilityChallenge, *http.Request, *bool)
	}{
		{"exact", 200, func(_ *plannedCapabilityChallenge, _ *http.Request, _ *bool) {}},
		{"no auth", 401, func(_ *plannedCapabilityChallenge, r *http.Request, _ *bool) { r.Header.Del("Authorization") }},
		{"untrusted bearer", 401, func(_ *plannedCapabilityChallenge, r *http.Request, _ *bool) {
			r.Header.Set("Authorization", "Bearer other")
		}},
		{"nonlocal", 403, func(_ *plannedCapabilityChallenge, r *http.Request, _ *bool) { r.RemoteAddr = "192.0.2.1:1234" }},
		{"forwarded", 403, func(_ *plannedCapabilityChallenge, r *http.Request, _ *bool) {
			r.Header.Set("X-Forwarded-For", "192.0.2.1")
		}},
		{"expired nonce", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expires = now.Unix() }},
		{"future expiry", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expires = now.Add(time.Hour).Unix() }},
		{"wrong PID", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expected.PID++ }},
		{"wrong invocation", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) {
			c.Expected.Invocation = strings.Repeat("c", 32)
		}},
		{"wrong commit", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) {
			c.Expected.Commit = strings.Repeat("c", 40)
		}},
		{"wrong member", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expected.Node = "other" }},
		{"wrong coordinator", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expected.Coordinator = "other" }},
		{"wrong generation", 412, func(c *plannedCapabilityChallenge, _ *http.Request, _ *bool) { c.Expected.Generation++ }},
		{"legacy or unverified capability", 412, func(_ *plannedCapabilityChallenge, _ *http.Request, available *bool) { *available = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := plannedCapabilityChallenge{Nonce: strings.Repeat("d", 32), Expires: now.Add(time.Second).Unix(), Expected: actual}
			req := httptest.NewRequest(http.MethodPost, plannedCapabilityPath, nil)
			req.RemoteAddr = "127.0.0.1:9123"
			req.Header.Set("Authorization", "Bearer ctl-proof")
			available := true
			tc.change(&c, req, &available)
			b, _ := json.Marshal(c)
			req.Body = reqWithBodyForCapabilityTest(string(b)).Body
			recorder := httptest.NewRecorder()
			probe := plannedCapabilityProbe("ctl-proof", func() time.Time { return now },
				func(context.Context) (plannedCapabilityIdentity, bool) { return actual, available })
			probe(recorder, req)
			if recorder.Code != tc.status {
				t.Fatalf("got %d, want %d", recorder.Code, tc.status)
			}
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("cache policy: %s", got)
			}
			if recorder.Code == 200 {
				var proof plannedCapabilityProof
				if err := json.Unmarshal(recorder.Body.Bytes(), &proof); err != nil {
					t.Fatal(err)
				}
				if proof.Nonce != c.Nonce || proof.Identity != actual || !proof.ExactReceipt || !proof.LocalWriteFence {
					t.Fatalf("invalid proof: %#v", proof)
				}
			} else if strings.Contains(recorder.Body.String(), actual.Commit) {
				t.Fatal("failed challenge disclosed the serving instance")
			}
		})
	}
}

func reqWithBodyForCapabilityTest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, plannedCapabilityPath, strings.NewReader(body))
}
