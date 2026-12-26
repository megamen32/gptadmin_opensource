package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/bitwarden"
	bw "github.com/megamen32/gptadmin/go-hub/internal/bitwarden/bitwardentest"
)

// Black-box checks of the Bitwarden sync. A fake Bitwarden answers over
// httptest; the hub reads it through its real HTTP client. Agents see the
// result through /mcp and secret_env, as they do in production.

const bitwardenShared = "Shared-Mail"

// bitwardenServerForTest starts a hub that syncs with the fake, and stores the
// access secret of acc in the hub's own store.
func bitwardenServerForTest(t *testing.T, f *bw.Fake, acc *bw.Account) *Server {
	t.Helper()
	s := newSecretTestServer(t)
	s.cfg.AdminPassword = "synthetic"
	s.cfg.OAuthClientSecret = "synthetic-key"
	s.cfg.MCPResource = s.cfg.PublicOrigin
	vaultProfile(t, s, "ops", []string{"secret_request", "secret_status"})
	access, err := json.Marshal(map[string]string{"email": acc.Email, "password": acc.Password,
		"client_id": acc.ClientID, "client_secret": acc.ClientSecret})
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := s.secretStore.createNamedRequest(secretOwnerFingerprintValue("bearer:ctl"), "bitwarden access", "GPTADMIN_SECRET",
		time.Minute, false, SecretRequestMeta{Name: "bitwarden-agents-sync", Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.secretStore.ConsumeRequest(token, string(access))
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.BitwardenSecretRef = ref.Ref
	s.cfg.BitwardenIdentityURL = f.URL()
	s.cfg.BitwardenAPIURL = f.URL()
	s.bitwarden = newBitwardenSync()
	return s
}

// syncRound runs one round now, ignoring any backoff.
func syncRound(t *testing.T, s *Server) {
	t.Helper()
	s.bitwarden.nextTry = time.Time{}
	s.runBitwardenRound(context.Background(), time.Now())
}

// changeBitwarden edits the fake and bumps its revision, as the server does.
func changeBitwarden(f *bw.Fake, change func()) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	change()
	f.Revision++
}

// agentCall sends one tool call to /mcp as an agent with the profile ops.
func agentCall(t *testing.T, s *Server, tool, arguments string) string {
	t.Helper()
	r := agentRequest(t, s)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
	req := httptest.NewRequest(http.MethodPost, "https://hub.example/mcp", strings.NewReader(body))
	req.Header = r.Header.Clone()
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Body.String()
}

func agentRequest(t *testing.T, s *Server) *http.Request {
	t.Helper()
	jwt := vaultJWT(t, s, "alice", "ops")
	r := httptest.NewRequest(http.MethodPost, "https://hub.example/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+jwt)
	if !s.mcpAuth(httptest.NewRecorder(), r) {
		t.Fatal("agent auth denied")
	}
	return r
}

// agentEnvValue resolves a saved secret the way secret_env does for an agent.
func agentEnvValue(t *testing.T, s *Server, name string) string {
	t.Helper()
	env, _, err := s.resolveSecretEnvForRequest(agentRequest(t, s), "shell:test", map[string]any{"secret_env": map[string]any{"X": name}})
	if err != nil {
		t.Fatalf("secret_env %s: %v", name, err)
	}
	value, _ := mapValue(env["env"])["X"].(string)
	return value
}

// bitwardenPassword reads the password and the history length of one item
// from the fake with the public client, the way a second reader would.
func bitwardenPassword(t *testing.T, f *bw.Fake, acc *bw.Account, id string) (string, int) {
	t.Helper()
	ctx := context.Background()
	c := bitwarden.Client{HTTP: f.Server.Client(), IdentityURL: f.URL(), APIURL: f.URL(), DeviceID: bitwardenDeviceID}
	tok, err := c.Login(ctx, acc.ClientID, acc.ClientSecret)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.Sync(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	v, err := bitwarden.OpenVault(raw, acc.Email, acc.Password)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := c.GetCipher(ctx, tok, id)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		PasswordHistory []json.RawMessage `json:"passwordHistory"`
	}
	if err := json.Unmarshal(cipher, &doc); err != nil {
		t.Fatal(err)
	}
	for _, l := range v.Logins {
		if l.ID == id {
			return l.Password, len(doc.PasswordHistory)
		}
	}
	t.Fatalf("item %s not in the vault", id)
	return "", 0
}

func storeRecords(s *Server) map[string]persistedSecretRequest {
	s.secretStore.mu.Lock()
	defer s.secretStore.mu.Unlock()
	out := make(map[string]persistedSecretRequest, len(s.secretStore.requests))
	for ref, r := range s.secretStore.requests {
		out[ref] = r
	}
	return out
}

func TestBitwardenLoginAppearsForAgents(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	list := agentCall(t, s, "secret_status", `{}`)
	if !strings.Contains(list, bitwardenShared) || !strings.Contains(list, `"source":"bitwarden"`) {
		t.Fatalf("agent does not list the synced login: %.400s", list)
	}
	if got := agentEnvValue(t, s, bitwardenShared); got != "shared-old-pass" {
		t.Fatalf("secret_env value = %q", got)
	}
	if found := s.secretStore.Find(sharedVault, SecretQuery{Name: "Personal-Login"}); len(found) != 0 {
		t.Fatal("a personal item was copied")
	}
	if strings.Contains(list, "shared-old-pass") {
		t.Fatal("the password appeared in the listing")
	}
}

func TestBitwardenPasswordChangedInBitwardenBecomesCurrent(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)
	changeBitwarden(f, func() {
		acc.Put("c-shared", acc.SharedLogin(t, "c-shared", "Shared Mail", "shared-new-pass", "mail.example.test"))
	})
	syncRound(t, s)

	if got := agentEnvValue(t, s, bitwardenShared); got != "shared-new-pass" {
		t.Fatalf("current value = %q", got)
	}
	if got := agentEnvValue(t, s, bitwardenShared+".old"); got != "shared-old-pass" {
		t.Fatalf("NAME.old value = %q", got)
	}
}

func TestBitwardenGeneratedPasswordIsPushedOut(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	if out := agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","generate":true}`); !strings.Contains(out, "ready") {
		t.Fatalf("generate failed: %.300s", out)
	}
	out := agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","promote":true}`)
	if !strings.Contains(out, "goes to Bitwarden by itself") {
		t.Fatalf("promote does not say that Bitwarden gets the password: %.400s", out)
	}
	current, err := s.secretStore.ResolveRefOrName(bitwardenShared, sharedVault)
	if err != nil || current == "" || current == "shared-old-pass" {
		t.Fatalf("promote did not make the new value current: %v", err)
	}
	syncRound(t, s)

	password, history := bitwardenPassword(t, f, acc, "c-shared")
	if password != current || history == 0 {
		t.Fatalf("Bitwarden password %q (history %d), want the promoted value", password, history)
	}
	if got := agentEnvValue(t, s, bitwardenShared+".old"); got != "shared-old-pass" {
		t.Fatalf("NAME.old after promote = %q", got)
	}
}

// An agent may change the password again while the first change is on its way.
func TestBitwardenPromoteDuringAPushIsPushedNext(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)
	change := func() {
		agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","generate":true}`)
		agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","promote":true}`)
	}
	change()
	first := agentEnvValue(t, s, bitwardenShared)
	f.AfterPut = change
	syncRound(t, s)
	second := agentEnvValue(t, s, bitwardenShared)
	if second == first || second == "" {
		t.Fatal("fixture: the second change did not happen during the push")
	}
	if password, _ := bitwardenPassword(t, f, acc, "c-shared"); password != first {
		t.Fatal("fixture: the first change was not pushed")
	}
	syncRound(t, s)
	if password, _ := bitwardenPassword(t, f, acc, "c-shared"); password != second {
		t.Fatal("Bitwarden did not get the latest password")
	}
	if found := s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared}); len(found) != 1 || found[0].SyncProblem != "" {
		t.Fatalf("a problem is reported: %+v", found)
	}
}

// A generate call repeated after promote answers with the secret it made.
func TestBitwardenGenerateRetryAfterPromoteMakesNothingNew(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)
	generate := `{"name":"` + bitwardenShared + `","generate":true,"idempotency_key":"change-1"}`
	agentCall(t, s, "secret_request", generate)
	agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","promote":true}`)
	out := agentCall(t, s, "secret_request", generate)
	if !strings.Contains(out, bitwardenShared) || strings.Contains(out, bitwardenShared+".new") {
		t.Fatalf("the repeated call made another secret: %.400s", out)
	}
}

func TestBitwardenChangeOnBothSidesIsAConflict(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	if out := agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","generate":true}`); !strings.Contains(out, "ready") {
		t.Fatalf("generate failed: %.300s", out)
	}
	agentCall(t, s, "secret_request", `{"name":"`+bitwardenShared+`","promote":true}`)
	changeBitwarden(f, func() {
		acc.Put("c-shared", acc.SharedLogin(t, "c-shared", "Shared Mail", "bitwarden-side", "mail.example.test"))
	})
	syncRound(t, s)

	local, err := s.secretStore.ResolveRefOrName(bitwardenShared, sharedVault)
	if err != nil {
		t.Fatal(err)
	}
	if password, _ := bitwardenPassword(t, f, acc, "c-shared"); password != "bitwarden-side" {
		t.Fatalf("Bitwarden value was overwritten: %q", password)
	}
	found := s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared})
	if len(found) != 1 || found[0].SyncProblem != conflictText {
		t.Fatalf("sync_problem = %+v", found)
	}
	if local == "" || !strings.Contains(agentCall(t, s, "secret_status", `{}`), conflictText) {
		t.Fatal("the conflict is not shown to the agent")
	}
}

func TestBitwardenDeletedItemIsForgottenAfterTwoReads(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	changeBitwarden(f, func() { acc.Remove("c-shared") })
	syncRound(t, s)
	if len(s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared})) != 1 {
		t.Fatal("the copy was forgotten after one read")
	}
	syncRound(t, s)
	if found := s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared}); len(found) != 0 {
		t.Fatalf("the copy stayed after two reads: %+v", found)
	}
}

func TestBitwardenUnreadableItemStays(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	changeBitwarden(f, func() {
		broken := acc.Cipher("c-shared")
		broken["name"] = "2.!!!|broken"
		acc.Put("c-shared", broken)
	})
	syncRound(t, s)
	if got := agentEnvValue(t, s, bitwardenShared); got != "shared-old-pass" {
		t.Fatalf("unreadable item changed the copy: %q", got)
	}
}

func TestBitwardenFailedReadChangesNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *bw.Fake)
	}{
		{"server error", func(f *bw.Fake) { f.SyncStatus = http.StatusInternalServerError }},
		{"too many requests", func(f *bw.Fake) { f.SyncStatus = http.StatusTooManyRequests }},
		{"truncated answer", func(f *bw.Fake) { f.Truncate = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acc := bw.Accounts(t)[0]
			f := bw.New(t, acc)
			s := bitwardenServerForTest(t, f, acc)
			syncRound(t, s)
			before := storeRecords(s)

			changeBitwarden(f, func() {
				acc.Put("c-shared", acc.SharedLogin(t, "c-shared", "Shared Mail", "changed-pass", "mail.example.test"))
				tc.setup(f)
			})
			syncRound(t, s)
			if !reflect.DeepEqual(before, storeRecords(s)) {
				t.Fatal("a failed read changed the store")
			}
			if s.bitwardenStatusFor() == nil {
				t.Fatal("the failure is not reported")
			}
			if tc.name != "truncated answer" && !s.bitwarden.nextTry.After(time.Now()) {
				t.Fatal("a transient failure does not wait before the next try")
			}
		})
	}
}

func TestBitwardenOnlyTheWriterTalksToBitwarden(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	s.cfg.AuthMode = "reader"
	before := f.Calls
	syncRound(t, s)
	if f.Calls != before {
		t.Fatalf("a reader sent %d requests", f.Calls-before)
	}
	if len(s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared})) != 0 {
		t.Fatal("a reader copied a secret")
	}
}

func TestBitwardenWrongSettingIsReportedNotHidden(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	s.cfg.BitwardenSecretRef = "no-such-access-secret"
	syncRound(t, s)

	list := callSecretMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"secret_status","arguments":{}}}`).Body.String()
	if !strings.Contains(list, `"bitwarden_sync"`) || !strings.Contains(list, "access secret is missing or malformed") {
		t.Fatalf("wrong setting not reported: %.400s", list)
	}
	if strings.Contains(list, "no-such-access-secret") {
		t.Fatal("the reference of the access secret was shown")
	}
}

// sharedCopyForTest stores an unlinked shared secret, as an older version
// left it behind.
func sharedCopyForTest(t *testing.T, s *Server, name, value string) {
	t.Helper()
	_, token, err := s.secretStore.createNamedRequest(sharedVault, name, "GPTADMIN_SECRET", time.Minute, false,
		SecretRequestMeta{Name: name, Remember: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.secretStore.ConsumeRequest(token, value); err != nil {
		t.Fatal(err)
	}
}

func TestBitwardenAdoptsAnUnlinkedCopyInsteadOfCopyingTwice(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	sharedCopyForTest(t, s, bitwardenShared, "shared-old-pass")
	syncRound(t, s)

	found := s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared})
	if len(found) != 1 || found[0].Source != "bitwarden" {
		t.Fatalf("copies after sync = %+v", found)
	}
	if got := agentEnvValue(t, s, bitwardenShared); got != "shared-old-pass" {
		t.Fatalf("adopted value = %q", got)
	}
}

func TestBitwardenStateSurvivesReload(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	syncRound(t, s)

	s.secretStore = reopenSecretStoreForTest(t, s)
	before := storeRecords(s)
	syncRound(t, s)
	if !reflect.DeepEqual(before, storeRecords(s)) {
		t.Fatal("a reopened store changed without a change in Bitwarden")
	}
	if got := agentEnvValue(t, s, bitwardenShared); got != "shared-old-pass" {
		t.Fatalf("after reload = %q", got)
	}
	if found := s.secretStore.Find(sharedVault, SecretQuery{Name: bitwardenShared}); len(found) != 1 || found[0].Source != "bitwarden" {
		t.Fatalf("link lost on reload: %+v", found)
	}
}

func TestBitwardenRefusedSignInWaitsBeforeTheNextTry(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	acc.ClientSecret = "another-secret"
	syncRound(t, s)
	if !s.bitwarden.nextTry.After(time.Now()) {
		t.Fatal("a refused sign-in is repeated without a wait")
	}
	calls := f.Calls
	s.runBitwardenRound(context.Background(), time.Now())
	if f.Calls != calls {
		t.Fatal("the hub asked Bitwarden again during the wait")
	}
}

func TestBitwardenWithoutASecretStoreReportsAnError(t *testing.T) {
	acc := bw.Accounts(t)[0]
	f := bw.New(t, acc)
	s := bitwardenServerForTest(t, f, acc)
	s.secretStore, s.secretStoreErr = nil, ErrSecretStoreCorrupt
	syncRound(t, s)
	if s.bitwardenStatusFor() == nil || f.Calls != 0 {
		t.Fatalf("status %v, calls %d", s.bitwardenStatusFor(), f.Calls)
	}
}
