package hub

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

func rightsSigner(t *testing.T, secret string) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	key, err := connectionrights.SigningKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	return key, key.Public().(ed25519.PublicKey)
}

func TestSignedGrantsFollowAccessState(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	profiles := map[string]AccessProfile{
		"narrow":   {ID: "narrow", AllowedTargets: []string{"hub", "shell:a", "file:a", "mcp:shell:b:child", "control:c"}},
		"wide":     {ID: "wide", AllowedTargets: []string{"*"}},
		"hub-only": {ID: "hub-only", AllowedTargets: []string{"hub"}},
		"virtual":  {ID: "virtual", AllowedTargets: []string{"shell:a", "mcp:gateway"}},
	}
	clients := map[string]oauthClientMetadata{
		"plain": {}, "narrow": {ProfileID: "narrow"}, "wide": {ProfileID: "wide"}, "hub-only": {ProfileID: "hub-only"},
		"virtual": {ProfileID: "virtual"}, "missing-profile": {ProfileID: "gone"}, "revoked": {Revoked: true},
		"unprofiled-onboarded": {Onboarded: true}, "owner": {Role: "owner", ProfileID: "narrow"}, "not-granted-yet": {FirstGrant: true},
		"child": {RegistrationID: "plain", ProfileID: "narrow"}, "orphan": {RegistrationID: "revoked"},
	}
	tokens := map[string]managedMCPToken{
		"durable":  {TokenKind: "durable", ProfileID: "narrow"},
		"inherits": {TokenKind: "durable", ClientID: "narrow"},
		"revoked":  {TokenKind: "durable", RevokedAt: 5},
		"expired":  {TokenKind: "durable", ExpiresAt: now.Unix() - 1},
		"refresh":  {TokenKind: "oauth_refresh"},
	}
	grants := connectionGrants(clients, tokens, profiles, func(p AccessProfile) AccessProfile { return p }, true, now)
	none := connectionrights.NoMachine
	want := map[connectionrights.Subject]string{
		connectionrights.SubjectOf(connectionrights.KindHub, "internal"):               "*",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "plain"):                "*",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "narrow"):               "a,b,c",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "wide"):                 "*",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "hub-only"):             none,
		connectionrights.SubjectOf(connectionrights.KindOAuth, "virtual"):              "*",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "missing-profile"):      none,
		connectionrights.SubjectOf(connectionrights.KindOAuth, "unprofiled-onboarded"): none,
		connectionrights.SubjectOf(connectionrights.KindOAuth, "owner"):                "*",
		connectionrights.SubjectOf(connectionrights.KindOAuth, "child"):                "a,b,c",
		connectionrights.SubjectOf(connectionrights.KindToken, "durable"):              "a,b,c",
		connectionrights.SubjectOf(connectionrights.KindToken, "inherits"):             "a,b,c",
	}
	for subject, machines := range want {
		grant, ok := grants[subject]
		if got := strings.Join(grant.machines, ","); !ok || got != machines {
			t.Errorf("machines = %q (present %v), want %q", got, ok, machines)
		}
	}
	if len(grants) != len(want) {
		t.Fatalf("%d live connections, want %d", len(grants), len(want))
	}
}

func TestSignedRecordLifecycle(t *testing.T) {
	signer, public := rightsSigner(t, "shared")
	subject := connectionrights.SubjectOf(connectionrights.KindOAuth, "chat")
	start := time.Unix(1_800_000_000, 0)
	clock := connectionRightsClock{generation: 3, now: start, ttl: 24 * time.Hour}
	live := map[connectionrights.Subject]connectionGrant{subject: {machines: []string{"a"}}}
	sign := func(prior connectionRecords, grants map[connectionrights.Subject]connectionGrant) connectionRecords {
		t.Helper()
		next, err := signConnectionGrants(signer, prior, grants, clock)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range next {
			if connectionrights.Verify(public, record) != nil {
				t.Fatal("unverifiable record")
			}
		}
		return next
	}
	first := sign(nil, live)
	clock.now = start.Add(30 * time.Minute)
	if again := sign(first, live); again[subject].Record.Version != first[subject].Record.Version {
		t.Fatal("an unchanged decision was signed again before its renewal")
	}
	clock.now = start.Add(61 * time.Minute)
	renewed := sign(first, live)
	if !renewed[subject].Record.NotAfter.Equal(clock.now.Add(24 * time.Hour)) {
		t.Fatalf("renewed until %v", renewed[subject].Record.NotAfter)
	}
	// Even a clock that moved back cannot order a revocation before the grant.
	clock.now = start
	revoked := sign(renewed, nil)
	if !connectionrights.Revoked(revoked[subject]) || revoked[subject].Record.Version <= renewed[subject].Record.Version ||
		revoked[subject].Record.NotAfter.Before(*renewed[subject].Record.NotAfter) {
		t.Fatal("the revocation does not cover the grant it replaces")
	}
	if kept := sign(revoked, nil); kept[subject].Record.Version != revoked[subject].Record.Version {
		t.Fatal("a revocation changed without a reason")
	}
	if restored := sign(revoked, live); connectionrights.Revoked(restored[subject]) || restored[subject].Record.Version <= revoked[subject].Record.Version {
		t.Fatal("restored access did not outrank the revocation")
	}
	clock.now = start.Add(48 * time.Hour)
	if gone := sign(revoked, nil); len(gone) != 0 {
		t.Fatal("an ended revocation is kept forever")
	}
	// A credential with an end of its own is not extended past it.
	clock.now = start
	short := sign(nil, map[connectionrights.Subject]connectionGrant{subject: {machines: []string{"a"}, until: start.Add(time.Hour)}})
	if !short[subject].Record.NotAfter.Equal(start.Add(time.Hour)) {
		t.Fatalf("short credential valid until %v", short[subject].Record.NotAfter)
	}
}

func TestReplicaKeepsRevocationFromNewerLeader(t *testing.T) {
	signer, public := rightsSigner(t, "shared")
	subject := connectionrights.SubjectOf(connectionrights.KindOAuth, "chat")
	now := time.Now()
	live := map[connectionrights.Subject]connectionGrant{subject: {machines: []string{"*"}}}
	granted, _ := signConnectionGrants(signer, nil, live, connectionRightsClock{generation: 5, now: now, ttl: time.Hour})
	revoked, _ := signConnectionGrants(signer, granted, nil, connectionRightsClock{generation: 6, now: now, ttl: time.Hour})
	// The former leader did not hear of the revocation and renews its grant later.
	stale, _ := signConnectionGrants(signer, granted, live, connectionRightsClock{generation: 5, now: now.Add(50 * time.Minute), ttl: time.Hour})
	merged, err := mergeConnectionRecords(revoked, []connectionrights.Record{stale[subject]}, public, now)
	if err != nil || !connectionrights.Revoked(merged[subject]) {
		t.Fatalf("a former leader restored revoked access: %v", err)
	}
	_, foreign := rightsSigner(t, "other")
	if _, err := mergeConnectionRecords(nil, []connectionrights.Record{granted[subject]}, foreign, now); err == nil {
		t.Fatal("records of another key accepted")
	}
}

func TestReaderKeepsDecisionsAcrossRestartWithLeaderDown(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	stopLeader(member)
	restart := func() {
		member.connectionRights = connectionRightsState{}
		if got := leaderDownAdmission(member, token); got.Code == http.StatusOK {
			t.Fatal("the test did not forget the decisions")
		}
		member.loadConnectionRights()
	}
	restart()
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("live connection after a restart: %d %s", got.Code, got.Body.String())
	}
	info, err := os.Stat(filepath.Join(member.cfg.ConfigDir, connectionRightsFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved set: %v %v", info, err)
	}
	revokeFixtureConnection(t, writer)
	writer.updateConnectionRights()
	bundle, _ := writer.connectionRights.current()
	if err := member.acceptConnectionRights(bundle, true); err != nil {
		t.Fatal(err)
	}
	restart()
	if got := leaderDownAdmission(member, token); got.Code != http.StatusUnauthorized {
		t.Fatalf("revoked connection after a restart: %d %s", got.Code, got.Body.String())
	}
}

func TestReaderStopsTrustingExpiredDecision(t *testing.T) {
	_, member, token, _ := signedConnectionNodes(t)
	stopLeader(member)
	member.cfg.Now = func() time.Time { return time.Now().Add(11 * time.Hour) }
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("within the window: %d %s", got.Code, got.Body.String())
	}
	member.cfg.Now = func() time.Time { return time.Now().Add(12*time.Hour + time.Minute) }
	if got := leaderDownAdmission(member, token); got.Code == http.StatusOK {
		t.Fatal("an expired access token was admitted")
	}
	// A token that outlives the decision needs the leader again.
	member.cfg.Now = nil
	member.connectionRights.mu.Lock()
	for subject, record := range member.connectionRights.records {
		past := time.Now().Add(-time.Second)
		record.Record.NotAfter = &past
		member.connectionRights.records[subject] = record
	}
	member.connectionRights.mu.Unlock()
	if got := leaderDownAdmission(member, token); got.Code == http.StatusOK {
		t.Fatal("an expired decision admitted a connection")
	}
}

func TestReaderBehindOlderLeaderKeepsAskingIt(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	member.connectionRights = connectionRightsState{}
	asked := 0
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == connectionRightsPath {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown nodes endpoint"})
			return
		}
		if r.URL.Path == nodeBearerAdmissionPath {
			asked++
		}
		writer.Handler().ServeHTTP(w, r)
	}))
	defer older.Close()
	route := func() { // A heartbeat reply restores the leader's own address.
		member.mu.Lock()
		member.nodeIdentity.WriterURL = older.URL
		member.mu.Unlock()
	}
	route()
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	route()
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK || asked != 1 {
		t.Fatalf("older leader: %d, asked %d times", got.Code, asked)
	}
}

func TestSignedTokenKeepsOrdinaryShapeForOlderNodes(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	parts := strings.Split(token, ".")
	claims, err := writer.verifyJWT(token)
	if err != nil || len(parts) != 3 {
		t.Fatalf("the ordinary check refuses the token: %v", err)
	}
	if _, leaked := claims[connectionrights.TokenHeader]; leaked {
		t.Fatal("the issuer signature is visible in the claims")
	}
	raw, _ := json.Marshal(decodeJWTClaimsUnverified(token))
	if strings.Contains(string(raw), connectionrights.TokenHeader) {
		t.Fatal("the issuer signature reaches the audit log")
	}
	stopLeader(member)
	other := b64url([]byte(`{"sub":"admin","client_id":"fixture-oauth"}`))
	for name, changed := range map[string]string{
		"payload":      parts[0] + "." + other + "." + parts[2],
		"no signature": b64url([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + parts[1] + "." + parts[2],
		"short mac":    parts[0] + "." + parts[1] + ".AAAA",
	} {
		if got := leaderDownAdmission(member, changed); got.Code == http.StatusOK {
			t.Errorf("%s admitted", name)
		}
	}
}

func TestConnectionRightsEndpointIsForEnrolledNodes(t *testing.T) {
	writer, member, _, key := signedConnectionNodes(t)
	if got := membershipHTTP(writer, http.MethodGet, connectionRightsPath, "", nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", got.Code)
	}
	if got := membershipHTTP(writer, http.MethodGet, connectionRightsPath, "fixture-owner", nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("not a node: %d", got.Code)
	}
	if got := membershipHTTP(member, http.MethodGet, connectionRightsPath, key, nil); got.Code == http.StatusOK {
		t.Fatal("a reader served the set as a leader")
	}
	first := membershipHTTP(writer, http.MethodGet, connectionRightsPath, key, nil)
	var bundle connectionRightsBundle
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &bundle) != nil || len(bundle.Records) == 0 {
		t.Fatalf("set: %d %s", first.Code, first.Body.String())
	}
	if strings.Contains(first.Body.String(), "fixture-oauth") {
		t.Fatal("the set names a connection in clear text")
	}
	again := membershipHTTP(writer, http.MethodGet, connectionRightsPath+"?known="+bundle.Revision, key, nil)
	var unchanged connectionRightsBundle
	if json.Unmarshal(again.Body.Bytes(), &unchanged) != nil || !unchanged.Unchanged || len(unchanged.Records) != 0 {
		t.Fatalf("unchanged set was sent again: %s", again.Body.String())
	}
}

func TestQueueOfferCarriesDecisionOfItsOwnConnection(t *testing.T) {
	writer, _, _, _ := signedConnectionNodes(t)
	writer.mu.Lock()
	writer.oauthClients["second"] = oauthClientMetadata{CreatedAt: time.Now().Unix()}
	err := writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	writer.updateConnectionRights()
	offer := func(query, connection string) connectionrights.Record {
		t.Helper()
		job := &shellJob{ID: "job", Server: "member-a", ToolName: "shell_exec", Arguments: map[string]any{"cmd": "true"}}
		if connection != "" {
			job.Caller = &taskCaller{ClientID: connection, CallerOrigin: &executionOrigin{Source: "authenticated_mcp", ConnectionID: connection}}
		}
		writer.mu.Lock()
		raw, err := writer.encodeShellQueueJobLocked(job, httptest.NewRequest(http.MethodGet, "/queue/member-a?protected_output=1&"+query, nil))
		writer.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		if payload[connectionrights.Field] == nil {
			return connectionrights.Record{}
		}
		record, err := connectionrights.Decode(payload[connectionrights.Field])
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	first, second, own := offer("connection_rights=1", "fixture-oauth"), offer("connection_rights=1", "second"), offer("connection_rights=1", "")
	if !connectionrights.AllowsMachine(first, "member-a") || connectionrights.AllowsMachine(first, "other") {
		t.Fatal("the offer does not carry the profile of its connection")
	}
	if !connectionrights.AllowsMachine(second, "other") || first.Record.Subject == second.Record.Subject {
		t.Fatal("two connections share one decision")
	}
	if own.Record.Subject != hubConnectionSubject {
		t.Fatal("work started by the Hub has no decision of its own")
	}
	if older := offer("", "fixture-oauth"); older.Record.Version != 0 {
		t.Fatal("an executor that did not ask received a new field")
	}
	if unknown := offer("connection_rights=1", "never-registered"); unknown.Record.Version != 0 {
		t.Fatal("an unknown connection received a decision")
	}
}

func TestProfileChangeReachesNextCommandWithoutWaiting(t *testing.T) {
	writer, _, token, _ := signedConnectionNodes(t)
	subject := connectionrights.SubjectOf(connectionrights.KindOAuth, "fixture-oauth")
	if _, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profile := profiles["fixture"]
		profile.AllowedTargets = []string{"shell:other"}
		profile.Version++
		profiles["fixture"] = profile
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, writer.cfg.PublicOrigin+"/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if w := httptest.NewRecorder(); !writer.mcpAuth(w, r) {
		t.Fatalf("refused: %d %s", w.Code, w.Body.String())
	}
	_, records := writer.connectionRights.current()
	if !connectionrights.AllowsMachine(records[subject], "other") || connectionrights.AllowsMachine(records[subject], "member-a") {
		t.Fatal("the next command would carry the former machines")
	}
}

func TestRevocationIsAnnouncedToIdleExecutors(t *testing.T) {
	writer, _, _, _ := signedConnectionNodes(t)
	announced := func(settings map[string]any) []string {
		updates, _ := settings[connectionrights.UpdatesField].([]string)
		return updates
	}
	idle := func(query string) []string {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		return announced(writer.idleExecutorSettingsLocked(httptest.NewRequest(http.MethodGet, "/queue/member-a?"+query, nil)))
	}
	beat := func() []string {
		settings := map[string]any{}
		writer.announceRevocations(settings)
		return announced(settings)
	}
	checks := connectionrights.Capability + "=1"
	if len(idle(checks)) != 0 || len(beat()) != 0 {
		t.Fatal("an ordinary reply grew")
	}
	revokeFixtureConnection(t, writer)
	writer.updateConnectionRights()
	if len(idle("")) != 0 {
		t.Fatal("an executor that checks no rights got revocations")
	}
	for name, updates := range map[string][]string{"heartbeat": beat(), "idle poll": idle(checks)} {
		if len(updates) != 1 {
			t.Fatalf("%s: %d revocations announced", name, len(updates))
		}
		record, err := connectionrights.Decode([]byte(updates[0]))
		if err != nil || !connectionrights.Revoked(record) || record.Record.Subject != connectionrights.SubjectOf(connectionrights.KindOAuth, "fixture-oauth") {
			t.Fatalf("%s: wrong announcement: %v", name, err)
		}
	}
}

// Revoking many connections at once must leave the room for the command. An
// executor of 1277 refuses an offer above 16 KB.
func TestManyRevocationsDoNotGrowCommands(t *testing.T) {
	writer, _, _, _ := signedConnectionNodes(t)
	size := func() int {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		job := &shellJob{ID: "job-1", Server: "member-a", ToolName: "shell_exec", Cmd: "echo " + strings.Repeat("x", 3000), Timeout: 30}
		raw, err := writer.encodeShellQueueJobLocked(job, httptest.NewRequest(http.MethodGet, "/queue/member-a?protected_output=1&"+connectionrights.Capability+"=1", nil))
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	before := size()
	writer.mu.Lock()
	for i := range 65 {
		writer.oauthClients[fmt.Sprintf("bulk-%d", i)] = oauthClientMetadata{CreatedAt: time.Now().Unix(), ProfileID: "fixture"}
	}
	err := writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	writer.updateConnectionRights()
	writer.mu.Lock()
	for i := range 65 {
		client := writer.oauthClients[fmt.Sprintf("bulk-%d", i)]
		client.Revoked = true
		writer.oauthClients[fmt.Sprintf("bulk-%d", i)] = client
	}
	err = writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	writer.updateConnectionRights()
	if announced := len(writer.connectionRights.revocations()); announced != connectionRightsMaxUpdates {
		t.Fatalf("%d revocations are announced", announced)
	}
	if after := size(); after != before || after > 16<<10 {
		t.Fatalf("one command takes %d bytes, %d before the revocations", after, before)
	}
}

// One setting bounds a node cut off from every leader, for an access token too.
func TestOneSettingLimitsAccessOnCutOffNode(t *testing.T) {
	writer, member, token, _ := signedConnectionNodes(t)
	for _, wrong := range []any{0, 721, "day"} {
		if _, err := validateHubSettingValue(connectionRightsTTLSetting, wrong); err == nil {
			t.Errorf("accepted %v hours", wrong)
		}
	}
	writer.mu.Lock()
	writer.settings.Values = map[string]any{connectionRightsTTLSetting: 2}
	writer.mu.Unlock()
	writer.connectionRights.install(connectionRightsBundle{}, nil, nil, time.Now())
	member.connectionRights.install(connectionRightsBundle{}, nil, nil, time.Now())
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	stopLeader(member)
	member.cfg.Now = func() time.Time { return time.Now().Add(110 * time.Minute) }
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("within two hours: %d %s", got.Code, got.Body.String())
	}
	member.cfg.Now = func() time.Time { return time.Now().Add(121 * time.Minute) }
	if got := leaderDownAdmission(member, token); got.Code == http.StatusOK {
		t.Fatal("a cut off node outlived the configured limit")
	}
}

// The Hub itself never locks a permanent token out because leaders are gone.
// Only an executor that checks decisions applies the limit to it.
func TestPermanentTokenKeepsWorkingOnCutOffNode(t *testing.T) {
	writer, member, _, _ := signedConnectionNodes(t)
	token, _, err := writer.issueManagedMCPToken("fixture-oauth", 0, "https://member.example", "https://member.example/mcp")
	if err != nil {
		t.Fatal(err)
	}
	member.membershipMemberTick(&http.Client{Timeout: 5 * time.Second}, false)
	stopLeader(member)
	member.cfg.Now = func() time.Time { return time.Now().Add(100 * time.Hour) }
	if got := leaderDownAdmission(member, token); got.Code != http.StatusOK {
		t.Fatalf("permanent token: %d %s", got.Code, got.Body.String())
	}
}

func TestHealthNamesTheSigningKey(t *testing.T) {
	writer, member, _, _ := signedConnectionNodes(t)
	key := func(s *Server) (map[string]any, string) {
		w := httptest.NewRecorder()
		s.healthz(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		var body struct {
			Rights map[string]any `json:"connection_rights"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return body.Rights, firstString(body.Rights, "key")
	}
	leader, first := key(writer)
	reader, second := key(member)
	if first == "" || first != second || leader["signer"] != true || reader["signer"] != false {
		t.Fatalf("leader %v, reader %v", leader, reader)
	}
}

// Decisions and the access state travel separately. The state must follow, so
// that this node does not undo a revocation when it becomes the leader.
func TestReaderStateIsNotOlderThanItsDecisions(t *testing.T) {
	writer, member, _, _ := signedConnectionNodes(t)
	revokeFixtureConnection(t, writer)
	client := &http.Client{Timeout: 5 * time.Second}
	member.mu.Lock()
	address := member.nodeIdentity.WriterURL
	member.mu.Unlock()
	member.pullConnectionRights(client, address, true)
	member.mu.Lock()
	revoked := member.oauthClients["fixture-oauth"].Revoked
	member.mu.Unlock()
	bundle, records := member.connectionRights.current()
	if !connectionrights.Revoked(records[connectionrights.SubjectOf(connectionrights.KindOAuth, "fixture-oauth")]) {
		t.Fatal("the revocation did not arrive")
	}
	if !revoked || member.writerAuthGeneration() < bundle.Generation {
		t.Fatal("the reader carries a revocation that its own access state does not know")
	}
}

func TestUnlistedConnectionDoesNotCostAPassPerRequest(t *testing.T) {
	writer, _, _, _ := signedConnectionNodes(t)
	subject := connectionrights.SubjectOf(connectionrights.KindOAuth, "never-registered")
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	writer.ensureConnectionRights(r, map[string]any{"client_id": "never-registered"})
	if !writer.connectionRights.recentlyTried(subject, []string{"*"}, time.Now()) {
		t.Fatal("the next request would repeat the whole pass")
	}
	if writer.connectionRights.recentlyTried(subject, []string{"*"}, time.Now().Add(connectionRightsInterval+time.Second)) {
		t.Fatal("a later request is never tried again")
	}
}
