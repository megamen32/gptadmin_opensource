package hub

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
)

//go:embed approval_inbox.html
var inboxHTML []byte

//go:embed approval_worker.js
var inboxWorker []byte

func inboxTransition(a approvalRequest, choice string, now time.Time) (string, bool) {
	if a.inboxAction == "" || sha256Hex([]byte(a.inboxAction)) != a.ArgumentsDigest || !now.Before(a.ExpiresAt) {
		return "", false
	}
	switch choice {
	case "approve":
		return "approved", a.Status == "pending"
	case "deny":
		return "rejected", a.Status == "pending"
	case "revoke":
		return "revoked", a.Status == "approved"
	}
	return "", false
}

func inboxKind(a approvalRequest, choice string) string {
	// The random challenge lives only in this one-use server session. The
	// serialized record includes the action digest, identity, status and deadline.
	data, _ := json.Marshal(a)
	return "inbox:" + choice + ":" + sha256Hex(data)
}

func (s *Server) adminInbox(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline' 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	if s.cfg.AdminPassword == "" || !s.adminSessionValid(r) {
		http.Error(w, "admin session required", 403)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/inbox/")
	if r.Method == "GET" && path == "worker.js" {
		w.Header().Set("Content-Type", "text/javascript")
		w.Write(inboxWorker)
		return
	}
	if r.Method == "GET" && path == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(inboxHTML)
		return
	}
	if r.Method == "GET" && path == "items" {
		type item struct {
			approvalRequest
			Action string `json:"action,omitempty"`
		}
		items := []item{}
		s.mu.Lock()
		for _, a := range s.approvalSnapshotLocked() {
			if a.inboxAction != "" {
				action := ""
				if a.Status == "pending" || a.Status == "approved" {
					action = a.inboxAction
				}
				items = append(items, item{a, action})
			}
		}
		s.mu.Unlock()
		writeJSON(w, 200, items)
		return
	}
	if r.Method != "POST" || r.Header.Get("Origin") == "" || r.Header.Get("Origin") != strings.TrimRight(s.cfg.PublicOrigin, "/") {
		http.Error(w, "same origin required", 403)
		return
	}
	if path == "notifications" {
		s.pushSettings(w, r)
		return
	}
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	id, choice, step := parts[0], parts[1], parts[2]
	s.mu.Lock()
	var a approvalRequest
	if p := s.approvals[id]; p != nil {
		a = *p
	}
	s.mu.Unlock()
	if _, ok := inboxTransition(a, choice, s.now()); !ok {
		http.Error(w, "request unavailable", 409)
		return
	}
	kind := inboxKind(a, choice)
	wa, err := s.webAuthnConfigured(r)
	if err != nil {
		http.Error(w, "WebAuthn unavailable", 412)
		return
	}
	if step == "begin" {
		options, session, err := wa.BeginLogin(s.webAuthnUser(), webauthnlib.WithUserVerification(protocol.VerificationRequired))
		if err != nil {
			http.Error(w, "enroll a passkey first", 412)
			return
		}
		session.Expires = a.ExpiresAt
		if err = s.setWebAuthnSession(w, r, webAuthnSession{Kind: kind, Session: *session}); err != nil {
			http.Error(w, "ceremony unavailable", 503)
			return
		}
		writeJSON(w, 200, options)
		return
	}
	if step != "finish" {
		http.NotFound(w, r)
		return
	}
	session, ok := s.takeWebAuthnSession(r, kind)
	if !ok {
		http.Error(w, "fresh assertion required", 403)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	parsed, err := protocol.ParseCredentialRequestResponse(r)
	if err != nil {
		http.Error(w, "invalid assertion", 403)
		return
	}
	s.credentialWrite.Lock()
	defer s.credentialWrite.Unlock()
	credential, err := wa.ValidateLogin(s.webAuthnUser(), session, parsed)
	if err != nil || !credential.Flags.UserVerified || credential.Authenticator.CloneWarning {
		http.Error(w, "invalid assertion", 403)
		return
	}
	if err = s.recordAssertion(*credential); err != nil {
		http.Error(w, "credential unavailable", 503)
		return
	}
	s.mu.Lock()
	current := s.approvals[id]
	status, valid := inboxTransition(a, choice, s.now())
	if current == nil || *current != a || !valid {
		s.mu.Unlock()
		http.Error(w, "already decided or expired", 409)
		return
	}
	current.Status = status
	result := *current
	s.mu.Unlock()
	s.addApprovalAudit(result)
	writeJSON(w, 200, result)
}
