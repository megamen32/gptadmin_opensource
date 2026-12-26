package bitwardentest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Fake answers the identity and API paths the client uses. It checks
// the client headers on every request and keeps the ciphers that a PUT changes.
type Fake struct {
	Mu          sync.Mutex
	accounts    map[string]*Account // by client id
	tokens      map[string]*Account // by access token
	BadHeaders  int
	TokenStatus int    // non-zero: the token endpoint fails with this status
	SyncStatus  int    // non-zero: GET /sync fails with this status
	Truncate    bool   // GET /sync returns half a JSON document
	RedirectTo  string // non-empty: GET /sync redirects to this URL
	Revision    int64  // the account revision date, in milliseconds
	Calls       int    // every request the fake answered
	AfterPut    func() // called once after the next stored PUT, before its answer
	Server      *httptest.Server
}

func New(t *testing.T, accounts ...*Account) *Fake {
	t.Helper()
	f := &Fake{accounts: map[string]*Account{}, tokens: map[string]*Account{}, Revision: FakeRevision}
	for _, a := range accounts {
		f.accounts[a.ClientID] = a
	}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Server.Close)
	return f
}

func (f *Fake) URL() string { return f.Server.URL }

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Calls++
	if r.Header.Get("Device-Type") != "23" || r.Header.Get("Bitwarden-Client-Name") != "cli" ||
		r.Header.Get("Bitwarden-Client-Version") != "2026.11.2" {
		f.BadHeaders++
		writeError(w, http.StatusBadRequest, "version_header_missing")
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/connect/token":
		f.token(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/accounts/revision-date":
		f.revisionDate(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/sync":
		f.sync(w, r)
	case strings.HasPrefix(r.URL.Path, "/ciphers/"):
		f.cipher(w, r, strings.TrimPrefix(r.URL.Path, "/ciphers/"))
	default:
		writeError(w, http.StatusNotFound, "not_found")
	}
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_form")
		return
	}
	if f.TokenStatus != 0 {
		writeError(w, f.TokenStatus, "rejected")
		return
	}
	form := r.PostForm
	if form.Get("grant_type") != "client_credentials" || form.Get("scope") != "api" ||
		form.Get("deviceType") != "23" || form.Get("deviceIdentifier") == "" || form.Get("deviceName") == "" {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	acc, ok := f.accounts[form.Get("client_id")]
	if !ok || acc.ClientSecret != form.Get("client_secret") {
		writeError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	token := "token-" + acc.ClientID
	f.tokens[token] = acc
	writeJSON(w, map[string]any{"access_token": token, "expires_in": 3600, "token_type": "Bearer"})
}

func (f *Fake) authorized(r *http.Request) *Account {
	return f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
}

func (f *Fake) sync(w http.ResponseWriter, r *http.Request) {
	acc := f.authorized(r)
	if acc == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if f.SyncStatus != 0 {
		writeError(w, f.SyncStatus, "throttled")
		return
	}
	if f.RedirectTo != "" {
		http.Redirect(w, r, f.RedirectTo, http.StatusTemporaryRedirect)
		return
	}
	body, err := json.Marshal(map[string]any{"object": "sync", "profile": acc.profile, "ciphers": acc.ciphers, "userDecryption": acc.userDecryption})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal")
		return
	}
	if f.Truncate {
		body = body[:len(body)/2]
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (f *Fake) cipher(w http.ResponseWriter, r *http.Request, id string) {
	acc := f.authorized(r)
	if acc == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	switch r.Method {
	case http.MethodGet:
		c := acc.cipher(id)
		if c == nil {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		writeJSON(w, c)
	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeError(w, http.StatusBadRequest, "read")
			return
		}
		var c map[string]any
		if err := json.Unmarshal(body, &c); err != nil || c == nil || !acc.setCipher(id, c) {
			writeError(w, http.StatusBadRequest, "invalid_cipher")
			return
		}
		storeLogin(c)
		if after := f.AfterPut; after != nil {
			f.AfterPut = nil
			after()
		}
		writeJSON(w, map[string]string{"id": id})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method")
	}
}

// storeLogin does what the live server does with a written login: a "data" copy
// in the request wins over the "login" object, and every answer holds both.
func storeLogin(c map[string]any) {
	login, ok := c["login"].(map[string]any)
	if !ok {
		return
	}
	var data map[string]any
	if text, _ := c["data"].(string); text != "" && json.Unmarshal([]byte(text), &data) == nil {
		login["username"], login["password"] = data["Username"], data["Password"]
	}
	text, _ := json.Marshal(map[string]any{"Username": login["username"], "Password": login["password"]})
	c["data"] = string(text)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Fake) revisionDate(w http.ResponseWriter, r *http.Request) {
	if f.authorized(r) == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeJSON(w, f.Revision)
}
