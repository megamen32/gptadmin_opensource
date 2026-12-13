package hub

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInboxRequiresBoundApproval(t *testing.T) {
	s := New(Config{ApprovalInbox: true, CtlToken: "fixture", AdminPassword: "fixture", PublicOrigin: "https://hub.example"})
	defer s.Close()
	if err := s.RegisterLocalExecutor("test", map[string]string{"server_id": "unit", "fingerprint": "unit", "public_key": "unit"}, strings.Repeat("a", 32)); err != nil {
		t.Fatal(err)
	}
	r := requestWithAccessProfile(httptest.NewRequest("POST", "/", nil), AccessProfile{ID: "profile", ApprovalMode: approvalModeAskBeforeWrite})
	pending, blocked := s.approvalGate(r, "shell:test", "shell_exec", map[string]any{"cmd": "printf harmless"}, "")
	if !blocked {
		t.Fatal("missing gate")
	}
	id := pending["approval_id"].(string)
	remote, _ := s.approvalGate(r, "shell:other", "shell_exec", map[string]any{"cmd": "printf harmless"}, "")
	req := httptest.NewRequest("POST", "/admin/api/approvals/"+remote["approval_id"].(string), strings.NewReader(`{"action":"reject"}`))
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("other Node inherited inbox: %d", w.Code)
	}
	for _, path := range []string{"/admin/api/approvals/" + id, "/admin/inbox/" + id + "/approve/finish"} {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"action":"approve"}`))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Origin", "https://hub.example")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != 403 || s.approvals[id].Status != "pending" {
			t.Fatalf("unverified %s: %d", path, w.Code)
		}
	}
	a := *s.approvals[id]
	for _, choice := range []string{"approve", "deny", "revoke"} {
		if _, ok := inboxTransition(a, choice, a.ExpiresAt); ok {
			t.Fatal("accepted expired decision")
		}
	}
}

func TestApprovalConsumptionBinding(t *testing.T) {
	now := time.Unix(1000, 0)
	request := approvalRequest{ProfileID: "profile", Actor: "client", Target: "device", Tool: "shell_exec", ArgumentsDigest: "digest", Status: "approved", ExpiresAt: now.Add(time.Minute)}
	cases := []struct {
		name                                 string
		request                              approvalRequest
		profile, actor, target, tool, digest string
		now                                  time.Time
		want                                 bool
	}{
		{"matching", request, "profile", "client", "device", "shell_exec", "digest", now, true},
		{"action changed", request, "profile", "client", "device", "shell_exec", "other", now, false},
		{"requester changed", request, "profile", "other", "device", "shell_exec", "digest", now, false},
		{"target changed", request, "profile", "client", "other", "shell_exec", "digest", now, false},
		{"profile changed", request, "other", "client", "device", "shell_exec", "digest", now, false},
		{"tool changed", request, "profile", "client", "device", "other", "digest", now, false},
		{"expired", request, "profile", "client", "device", "shell_exec", "digest", now.Add(time.Minute), false},
	}
	consumed := request
	consumed.Status = "consumed"
	cases = append(cases, struct {
		name                                 string
		request                              approvalRequest
		profile, actor, target, tool, digest string
		now                                  time.Time
		want                                 bool
	}{"replay", consumed, "profile", "client", "device", "shell_exec", "digest", now, false})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := approvalMatches(c.request, c.profile, c.actor, c.target, c.tool, c.digest, c.now); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}
