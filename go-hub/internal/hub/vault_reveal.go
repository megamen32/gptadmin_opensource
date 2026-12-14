package hub

import (
	"bytes"
	"crypto/hmac"
	"io"
	"net/http"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	webauthnlib "github.com/go-webauthn/webauthn/webauthn"
)

func (s *Server) vaultReveal(w http.ResponseWriter, r *http.Request, in vaultAction) {
	cookie, err := r.Cookie(adminSessionCookieName)
	deny := func() { writeJSON(w, 403, map[string]any{"detail": "fresh owner verification required"}) }
	if err != nil || strings.TrimSpace(s.cfg.AdminPassword) == "" || r.Header.Get("X-GPTAdmin-Airlock-Identity") != "" || !isSecureRequest(r) {
		deny()
		return
	}
	kind := "vault:reveal:" + sha256Hex([]byte(cookie.Value+"\x00"+in.Ref))
	if in.Action == "reveal_begin" {
		if in.Password != "" || len(in.Assertion) != 0 || s.secretStore.visibleOwner(in.Ref, []string{"", "owner"}) == "" {
			deny()
			return
		}
		var session webauthnlib.SessionData
		var options any = map[string]any{"password": true}
		if s.webAuthnEnrolled() {
			wa, e := s.webAuthnConfigured(r)
			if e != nil {
				deny()
				return
			}
			assertion, challenge, e := wa.BeginLogin(s.webAuthnUser(), webauthnlib.WithUserVerification(protocol.VerificationRequired))
			if e != nil {
				deny()
				return
			}
			session = *challenge
			options = assertion
		}
		session.Expires = s.now().Add(webAuthnSessionTTL)
		if s.setWebAuthnSession(w, r, webAuthnSession{Kind: kind, Session: session}) != nil {
			deny()
			return
		}
		writeJSON(w, 200, options)
		return
	}
	session, ok := s.takeWebAuthnSession(r, kind)
	if !ok || !s.now().Before(session.Expires) || !s.verifyVaultOwner(r, in, session) {
		s.addSecurityAudit("vault_reveal_denied", map[string]any{"vault_id": sha256Hex([]byte(in.Ref))})
		deny()
		return
	}
	owner := s.secretStore.visibleOwner(in.Ref, []string{"", "owner"})
	if !adminSecretOwner(owner) {
		deny()
		return
	}
	value, err := s.secretStore.Resolve(in.Ref, owner)
	if err != nil {
		deny()
		return
	}
	s.addSecurityAudit("vault_reveal", map[string]any{"vault_id": sha256Hex([]byte(in.Ref)), "actor": "owner"})
	writeJSON(w, 200, map[string]any{"value": value})
}

func (s *Server) verifyVaultOwner(r *http.Request, in vaultAction, session webauthnlib.SessionData) bool {
	if len(in.Assertion) == 0 {
		if session.Challenge != "" || s.webAuthnEnrolled() || !hmac.Equal([]byte(in.Password), []byte(s.cfg.AdminPassword)) {
			return false
		}
		state := s.securitySnapshot()
		if !state.MFAEnrolledAt.IsZero() || s.securityRequiresMFA() {
			return state.TOTPSecret != "" && validTOTPCode(state.TOTPSecret, in.Code, s.now())
		}
		return true
	}
	if session.Challenge == "" || in.Password != "" || !s.webAuthnEnrolled() {
		return false
	}
	wa, err := s.webAuthnConfigured(r)
	if err != nil {
		return false
	}
	body := r.Clone(r.Context())
	body.Body = io.NopCloser(bytes.NewReader(in.Assertion))
	body.ContentLength = int64(len(in.Assertion))
	parsed, err := protocol.ParseCredentialRequestResponse(body)
	if err != nil {
		return false
	}
	s.credentialWrite.Lock()
	defer s.credentialWrite.Unlock()
	credential, err := wa.ValidateLogin(s.webAuthnUser(), session, parsed)
	return err == nil && credential.Flags.UserVerified && !credential.Authenticator.CloneWarning && s.recordAssertion(*credential) == nil
}
