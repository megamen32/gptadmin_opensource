package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	oauthCodeLifetime = 5 * time.Minute
	// A connected request keeps answering "already done": its state is spent.
	oauthConnectedLifetime = time.Hour
)

// oauthSubmission is one confirmed consent form. Pressing the button twice used
// to issue a second code whose state the application had already consumed, so it
// reported a failed connection over one that worked.
type oauthSubmission struct {
	ready    chan struct{} // closed once the first request has been answered
	code     string
	location string
	issued   time.Time
	taken    bool // the application is exchanging the code or has done so
}

// oauthSubmissionKey names one form of one authorization attempt. Without PKCE
// and state an attempt has no identity, and every submission stands alone.
func oauthSubmissionKey(form url.Values) string {
	if form.Get("state") == "" || form.Get("code_challenge") == "" {
		return ""
	}
	same := copyOAuthForm(form)
	same.Del("password")
	sum := sha256.Sum256([]byte(same.Encode()))
	return hex.EncodeToString(sum[:])
}

// claimOAuthSubmission returns the claim of the first submission of a form. A
// repeat gets nil after it has been answered with the outcome of the first.
func (s *Server) claimOAuthSubmission(w http.ResponseWriter, r *http.Request, key string) *oauthSubmission {
	for {
		s.mu.Lock()
		now := time.Now()
		for name, old := range s.oauthSubmissions {
			if (!old.issued.IsZero() && !old.taken && now.Sub(old.issued) > oauthCodeLifetime) || (old.taken && now.Sub(old.issued) > oauthConnectedLifetime) {
				delete(s.oauthSubmissions, name)
			}
		}
		first := s.oauthSubmissions[key]
		if first == nil {
			claim := &oauthSubmission{ready: make(chan struct{})}
			s.oauthSubmissions[key] = claim
			s.mu.Unlock()
			return claim
		}
		location, taken := first.location, first.taken
		s.mu.Unlock()
		switch {
		case taken:
			s.authAudit("oauth_authorize_repeated", r, map[string]any{"client_id": r.Form.Get("client_id"), "reason": "already confirmed"})
			writeOAuthAlreadyConfirmed(w, r)
			return nil
		case location != "":
			s.authAudit("oauth_authorize_repeated", r, map[string]any{"client_id": r.Form.Get("client_id"), "reason": "same code"})
			http.Redirect(w, r, location, http.StatusFound)
			return nil
		}
		select { // The first submission is still being processed.
		case <-first.ready:
		case <-r.Context().Done():
			return nil
		}
	}
}

// settleOAuthSubmission publishes the answer of the first submission. A refused
// form issued no code, so it is forgotten and can be corrected and sent again.
func (s *Server) settleOAuthSubmission(key string, claim *oauthSubmission) {
	s.mu.Lock()
	if claim.location == "" && s.oauthSubmissions[key] == claim {
		delete(s.oauthSubmissions, key)
	}
	s.mu.Unlock()
	close(claim.ready)
}

// takeOAuthCode hands a code to its single exchange. The returned function ends
// that exchange: after a failed one the same form may ask for a new code.
func (s *Server) takeOAuthCode(code string) (oauthCode, bool, func(connected bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.oauthCodes[code]
	delete(s.oauthCodes, code)
	for key, sent := range s.oauthSubmissions {
		if ok && sent.code == code {
			sent.taken = true
			return data, ok, func(connected bool) {
				s.mu.Lock()
				defer s.mu.Unlock()
				if !connected && s.oauthSubmissions[key] == sent {
					delete(s.oauthSubmissions, key)
				}
			}
		}
	}
	return data, ok, func(bool) {}
}

func writeOAuthAlreadyConfirmed(w http.ResponseWriter, r *http.Request) {
	if !wantsHTML(r) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "this authorization request has already been confirmed"})
		return
	}
	setOAuthConsentHeaders(w)
	_, _ = fmt.Fprint(w, `<!doctype html><html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Подключение подтверждено</title><style>body{font-family:system-ui,sans-serif;background:#070a12;color:#e5eefc;display:grid;place-items:center;min-height:100vh;margin:0}.card{max-width:560px;padding:28px;border:1px solid #1e293b;border-radius:24px;background:#0f1623}</style></head><body><main class="card"><h1>Подключение уже подтверждено</h1><p>Повторно нажимать не нужно. Вернитесь в приложение. Если инструментов там нет, начните подключение заново из него.</p></main></body></html>`)
}

// oauthSubmitOnce turns the button off after the first press. The form has left
// by then. Coming back through browser history makes the button work again.
const oauthSubmitOnce = `<script>
(() => {
 const form = document.querySelector('form'), button = form.querySelector('button[type=submit]'), label = button.textContent;
 form.addEventListener('submit', () => { button.disabled = true; button.textContent = 'Подключаю…'; });
 window.addEventListener('pageshow', () => { button.disabled = false; button.textContent = label; });
})();
</script>`
