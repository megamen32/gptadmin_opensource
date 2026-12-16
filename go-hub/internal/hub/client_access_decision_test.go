package hub

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

func clientAccessPureFixture() authSnapshot {
	profiles := map[string]AccessProfile{}
	for _, p := range []AccessProfile{
		{ID: "owner-superuser", Name: "Owner", InstructionSetID: "default", AccessMode: "full", ApprovalMode: "bounded_autonomous", AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, Version: 1},
		{ID: "preset-worker", Name: "Worker", InstructionSetID: "default", AccessMode: "full", ApprovalMode: "bounded_autonomous", AllowedTargets: []string{"shell:test"}, AllowedTools: []string{"*"}, Version: 1},
		{ID: "preset-readonly", Name: "Read", InstructionSetID: "default", AccessMode: "readonly", ApprovalMode: "read_only", AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, Version: 1},
	} {
		profiles[p.ID] = p
	}
	token := managedMCPToken{ID: "managed", ClientID: "app", TokenKind: "managed_jwt", Role: "client", ProfileID: "preset-readonly", BindingRevision: 7, AccessMode: "full", IssuedAt: 1, ExpiresAt: 2000}
	delegated := token
	delegated.ID = "delegated"
	delegated.ProfileVersion = 1
	delegated.AccessMode = "readonly"
	restricted := token
	restricted.ID = "restricted"
	restricted.AccessMode = "readonly"
	revoked := token
	revoked.ID = "revoked"
	revoked.RevokedAt = 10
	return authSnapshot{Version: 1, WriterID: "writer", Generation: 11, Tokens: &managedMCPTokenState{Tokens: map[string]managedMCPToken{"managed": token, "delegated": delegated, "restricted": restricted, "revoked": revoked}},
		Clients: &oauthClientsState{Clients: map[string]oauthClientMetadata{"oauth": {Role: "client", CreatedAt: 1, BindingRevision: 7, ProfileID: "preset-readonly"}, "modern": {Role: "client", Onboarded: true, CreatedAt: 1, BindingRevision: 7, ProfileID: "preset-readonly"}}}, Profiles: &accessProfilesState{Profiles: profiles}}
}
func clientAccessPureRequest() clientAccessRequest {
	version := int64(1)
	revision := uint64(7)
	return clientAccessRequest{Level: "owner", ProfileID: "owner-superuser", ProfileVersion: &version, BindingRevision: &revision, RequestKey: "request-one", Confirm: true}
}
func TestClientAccessPureTransitionGuards(t *testing.T) {
	for _, test := range []struct {
		name, id string
		edit     func(*clientAccessRequest)
		status   int
		code     string
	}{
		{"confirm", "managed", func(r *clientAccessRequest) { r.Confirm = false }, 428, "confirmation_required"},
		{"revision-required", "managed", func(r *clientAccessRequest) { r.BindingRevision = nil }, 428, "confirmation_required"},
		{"stale-connection", "managed", func(r *clientAccessRequest) { v := uint64(6); r.BindingRevision = &v }, 412, "connection_changed"},
		{"stale-profile", "managed", func(r *clientAccessRequest) { v := int64(9); r.ProfileVersion = &v }, 412, "profile_changed"},
		{"key-required", "managed", func(r *clientAccessRequest) { r.RequestKey = "" }, 400, "invalid_request_key"},
		{"key-controls", "managed", func(r *clientAccessRequest) { r.RequestKey = "invalid\nkey" }, 400, "invalid_request_key"},
		{"unknown", "missing", func(r *clientAccessRequest) {}, 404, "connection_not_found"},
		{"revoked", "revoked", func(r *clientAccessRequest) {}, 409, "connection_inactive"},
		{"delegated", "delegated", func(r *clientAccessRequest) {}, 409, "reconnect_required"},
		{"readonly-ceiling", "restricted", func(r *clientAccessRequest) {}, 409, "reconnect_required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := clientAccessPureFixture()
			encoded, _ := json.Marshal(before)
			request := clientAccessPureRequest()
			test.edit(&request)
			_, err := decideClientAccess(before, test.id, "control", request, []string{"shell:test"}, true, time.Unix(1000, 0))
			if err == nil || err.Status != test.status || err.Code != test.code {
				t.Fatalf("failure=%v; want %d/%s", err, test.status, test.code)
			}
			after, _ := json.Marshal(before)
			if string(encoded) != string(after) {
				t.Fatal("decision mutated its input")
			}
		})
	}
}

func TestClientAccessOnboardedOwnerRequiresControl(t *testing.T) {
	before := clientAccessPureFixture()
	request := clientAccessPureRequest()
	if _, failure := decideClientAccess(before, "modern", "managed:owner", request, nil, false, time.Unix(1000, 0)); failure == nil || failure.Code != "reconnect_required" {
		t.Fatalf("non-control owner grant accepted: %v", failure)
	}
	decision, failure := decideClientAccess(before, "modern", "control", request, nil, true, time.Unix(1000, 0))
	if failure != nil || !oauthHasFullOwnerShape(decision.Bundle.Clients.Clients["modern"]) || decision.Receipt.After.BindingRevision != 8 {
		t.Fatalf("control owner grant: %+v %v", decision, failure)
	}
	if slices.Contains(clientAccessCapabilities(before, "modern", true, true, false, 1000).AllowedLevels, "owner") {
		t.Fatal("non-control actor offered owner")
	}
}

func TestClientAccessRegistrationOwnerPreservesRevocation(t *testing.T) {
	before := clientAccessPureFixture()
	before.Clients.Clients["oauth"] = oauthClientMetadata{Role: "client", CreatedAt: 1, BindingRevision: 7}
	before.Clients.Clients["connection"] = oauthClientMetadata{Role: "client", CreatedAt: 1, BindingRevision: 4, RegistrationID: "oauth", Onboarded: true, ProfileID: "preset-readonly", ConsentProfileID: "preset-readonly"}
	before.Clients.Clients["revoked-connection"] = oauthClientMetadata{Role: "client", CreatedAt: 1, BindingRevision: 3, RegistrationID: "oauth", Revoked: true}
	decision, failure := decideClientAccess(before, "oauth", "control", clientAccessPureRequest(), nil, true, time.Unix(1000, 0))
	if failure != nil {
		t.Fatal(failure)
	}
	child := decision.Bundle.Clients.Clients["connection"]
	if !oauthHasFullOwnerShape(child) || child.ConsentProfileID != "" || child.BindingRevision != 5 {
		t.Fatalf("child was not promoted: %+v", child)
	}
	if got := decision.Bundle.Clients.Clients["revoked-connection"]; !reflect.DeepEqual(got, before.Clients.Clients["revoked-connection"]) {
		t.Fatalf("revoked child changed: %+v", got)
	}
}
func TestClientAccessPureReplayAndUndo(t *testing.T) {
	now := time.Unix(1000, 0)
	before := clientAccessPureFixture()
	request := clientAccessPureRequest()
	applied, err := decideClientAccess(before, "managed", "control", request, nil, true, now)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Bundle.Tokens.Tokens["managed"].Role != "owner" || applied.Receipt.After.BindingRevision != 8 || applied.Bundle.Generation != 12 {
		t.Fatal("incorrect transition")
	}
	if before.Tokens.Tokens["managed"].Role != "client" || before.ClientAccess != nil {
		t.Fatal("input was mutated")
	}
	replay, err := decideClientAccess(applied.Bundle, "managed", "control", request, nil, true, now.Add(time.Hour))
	if err != nil || !replay.Replay || !reflect.DeepEqual(replay.Receipt, applied.Receipt) {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	changed := request
	changed.Level = "readonly"
	changed.ProfileID = "preset-readonly"
	if _, err = decideClientAccess(applied.Bundle, "managed", "control", changed, nil, true, now); err == nil || err.Code != "request_key_conflict" {
		t.Fatal("reused key accepted different payload")
	}
	revision := uint64(8)
	undo := clientAccessRequest{UndoOf: applied.Receipt.OperationID, BindingRevision: &revision, RequestKey: "undo-one", Confirm: true}
	restored, err := decideClientAccess(applied.Bundle, "managed", "control", undo, nil, true, now)
	if err != nil || restored.Receipt.After.Role != "client" || restored.Receipt.After.ProfileID != "preset-readonly" || restored.Receipt.After.BindingRevision != 9 {
		t.Fatalf("undo=%+v err=%v", restored, err)
	}
	p := applied.Bundle.Profiles.Profiles["preset-readonly"]
	p.Version++
	applied.Bundle.Profiles.Profiles[p.ID] = p
	if _, err = decideClientAccess(applied.Bundle, "managed", "control", undo, nil, true, now); err == nil || err.Code != "undo_profile_changed" {
		t.Fatal("undo accepted a changed previous profile")
	}
}
func TestClientAccessPureScopedCopy(t *testing.T) {
	before := clientAccessPureFixture()
	request := clientAccessPureRequest()
	request.Level = "custom"
	request.Constraints = &clientAccessConstraints{AllowedTargets: json.RawMessage(`["shell:test"]`), ReadRoots: json.RawMessage(`["/srv/project"]`)}
	applied, err := decideClientAccess(before, "managed", "control", request, nil, true, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	copy := applied.Receipt.Profile
	if copy == nil || copy.ID == "owner-superuser" || copy.ReadRoots == nil || !reflect.DeepEqual(copy.AllowedTargets, []string{"shell:test"}) {
		t.Fatal("copy lost its narrowing")
	}
	if len(before.Profiles.Profiles) != 3 || len(applied.Bundle.Profiles.Profiles) != 4 {
		t.Fatal("copy mutated source or failed to bind")
	}
	if applied.Receipt.After.Role != "client" || applied.Receipt.After.ProfileID != copy.ID {
		t.Fatal("copy was not bound in the decision")
	}
	narrow := cloneAccessProfile(*copy)
	for _, patch := range []clientAccessConstraints{
		{ReadRoots: json.RawMessage("null")},
		{ReadRoots: json.RawMessage(`["/srv"]`)},
		{ReadRoots: json.RawMessage(`["/srv/project/../private"]`)},
		{AllowedTargets: json.RawMessage(`["control:test"]`)},
	} {
		if _, err := clientAccessCopyProfile(narrow, patch, "new-copy", time.Unix(1000, 0)); err == nil {
			t.Fatalf("scope expansion accepted: %+v", patch)
		}
	}
}
func TestClientAccessPureRevocationAndCapabilities(t *testing.T) {
	before := clientAccessPureFixture()
	request := clientAccessPureRequest()
	request.Level = ""
	request.ProfileID = ""
	request.ProfileVersion = nil
	request.Revoke = true
	decision, err := decideClientAccess(before, "oauth", "control", request, nil, true, time.Unix(1000, 0))
	if err != nil || !decision.Bundle.Clients.Clients["oauth"].Revoked || decision.Receipt.After.BindingRevision != 8 {
		t.Fatalf("legacy OAuth revoke: %+v %v", decision, err)
	}
	if before.Clients.Clients["oauth"].Revoked || decision.Bundle.Clients.Clients["modern"].Revoked {
		t.Fatal("revocation affected another connection")
	}
	for _, test := range []struct {
		id            string
		owner, writer bool
		level         string
		want          bool
		scope         string
	}{
		{"managed", true, true, "owner", true, "this_credential"},
		{"oauth", true, true, "owner", true, "connection_access_and_refresh_credentials"},
		{"modern", true, true, "owner", true, "connection_access_and_refresh_credentials"},
		{"restricted", true, true, "worker", false, "this_credential"},
		{"delegated", true, true, "custom", false, "this_credential"},
		{"managed", false, true, "owner", false, ""},
		{"managed", true, false, "owner", false, ""},
	} {
		cap := clientAccessCapabilities(before, test.id, test.owner, test.writer, true, 1000)
		if slices.Contains(cap.AllowedLevels, test.level) != test.want || cap.RevocationScope != test.scope {
			t.Fatalf("%s: %+v", test.id, cap)
		}
		if !test.owner && len(cap.AvailableProfiles) != 0 {
			t.Fatal("non-owner capabilities leaked profiles")
		}
	}
}
func TestClientAccessPureOwnerFenceAndReceiptDigest(t *testing.T) {
	bundle := clientAccessPureFixture()
	owner := bundle.Tokens.Tokens["managed"]
	owner.Role = "owner"
	bundle.Tokens.Tokens["managed"] = owner
	observed := bindingOwner{kind: "managed", id: "managed", revision: 7, expires: 1500}
	if clientAccessOwnerActor(observed, bundle, false, 1000) != "managed:managed" {
		t.Fatal("valid owner rejected")
	}
	for _, variant := range []struct {
		owner    bindingOwner
		readonly bool
		now      int64
	}{
		{bindingOwner{kind: "managed", id: "managed", revision: 6, expires: 1500}, false, 1000},
		{observed, true, 1000}, {observed, false, 1500},
		{bindingOwner{kind: "oauth", id: "modern", revision: 7, expires: 1500}, false, 1000},
	} {
		if clientAccessOwnerActor(variant.owner, bundle, variant.readonly, variant.now) != "" {
			t.Fatal("stale, readonly or modern owner admitted")
		}
	}
	applied, err := decideClientAccess(clientAccessPureFixture(), "managed", "control", clientAccessPureRequest(), nil, true, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	legacy := applied.Bundle
	legacy.ClientAccess = nil
	if authSnapshotDigest(legacy) != authSnapshotDigest(applied.Bundle) {
		t.Fatal("receipt extension changed the permission digest seen by old readers")
	}
	if clientAccessJournalDigest(applied.Bundle.ClientAccess) == "" || validateClientAccessJournal(applied.Bundle.ClientAccess) != nil {
		t.Fatal("valid receipt journal rejected")
	}
	journal := clientAccessJournal{Operations: cloneAccessRecords(applied.Bundle.ClientAccess.Operations)}
	receipt := applied.Receipt
	receipt.ClientID = "different"
	journal.Operations[receipt.OperationID] = receipt
	if validateClientAccessJournal(&journal) == nil {
		t.Fatal("inconsistent receipt was accepted")
	}
}

func TestClientAccessPureInspectionCapabilitiesAndOpaqueNarrowing(t *testing.T) {
	before := clientAccessPureFixture()
	original := before.Profiles.Profiles["owner-superuser"]
	original.InspectAllFiles = true
	before.Profiles.Profiles[original.ID] = original
	cap := clientAccessCapabilities(before, "managed", true, true, false, 1000)
	if slices.Contains(cap.AllowedLevels, "owner") {
		t.Fatal("capability advertised unavailable full inspection")
	}
	for _, p := range cap.AvailableProfiles {
		if p.ID == original.ID {
			t.Fatal("inspection profile offered to non-control owner")
		}
	}
	original.InspectAllFiles = false
	original.AllowedTargets = []string{"shell:test"}
	original.ReadRoots = &[]string{}
	original.TargetIdentities = map[string]string{"shell:test": "device-original"}
	original.TargetFolders = map[string][]string{"device-original": {"/srv/reviewed"}}
	original.DeniedTools = []string{"shell:test/shell_exec"}
	original.ToolRules = []AccessToolRule{{Target: "shell:test", Tool: "file_editor", ReadOnly: true}}
	before.Profiles.Profiles[original.ID] = original
	request := clientAccessPureRequest()
	request.Level = "custom"
	request.Constraints = &clientAccessConstraints{AllowedTargets: json.RawMessage(`["shell:test"]`)}
	changed, err := decideClientAccess(before, "managed", "control", request, nil, true, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	copy := changed.Receipt.Profile
	if !reflect.DeepEqual(copy.TargetIdentities, original.TargetIdentities) || !reflect.DeepEqual(copy.TargetFolders, original.TargetFolders) || !reflect.DeepEqual(copy.DeniedTools, original.DeniedTools) || !reflect.DeepEqual(copy.ToolRules, original.ToolRules) {
		t.Fatal("atomic copy lost identity, folder or opaque tool restrictions")
	}
	copy.TargetFolders["device-original"][0] = "/mutated-copy"
	if before.Profiles.Profiles[original.ID].TargetFolders["device-original"][0] != "/srv/reviewed" {
		t.Fatal("copy shares mutable policy with input")
	}
}
func TestClientAccessPureKeyAndPresetTargetValidation(t *testing.T) {
	for _, key := range []string{"key	control", "key\x7fcontrol", "key\u0085control"} {
		if clientAccessKeyValid(key) {
			t.Fatalf("control key accepted: %q", key)
		}
	}
	before := clientAccessPureFixture()
	delete(before.Profiles.Profiles, "preset-worker")
	request := clientAccessPureRequest()
	request.Level, request.ProfileID = "worker", "preset-worker"
	zero := int64(0)
	request.ProfileVersion = &zero
	request.PresetTargets = []string{"shell:test", "control:test"}
	_, failure := decideClientAccess(before, "managed", "control", request, request.PresetTargets, true, time.Unix(1000, 0))
	if failure == nil || failure.Code != "invalid_worker_target" {
		t.Fatalf("forbidden worker target silently changed: %v", failure)
	}
}
func TestClientAccessPureLastSeenUsesVerifiedSubject(t *testing.T) {
	events := []auditEvent{
		{Time: time.Unix(100, 0).UTC().Format(time.RFC3339), Name: "mcp_auth_ok", Fields: map[string]any{"auth_kind": "oauth_jwt", "jwt_claims": map[string]any{"client_id": "oauth"}}},
		{Time: time.Unix(101, 0).UTC().Format(time.RFC3339), Name: "ctl_auth_ok", Fields: map[string]any{"auth_kind": "oauth_jwt", "jwt_claims": map[string]any{"jti": "managed", "client_id": "display"}}},
		{Time: time.Unix(102, 0).UTC().Format(time.RFC3339), Name: "mcp_auth_denied", Fields: map[string]any{"client_id": "rejected"}},
		{Time: time.Unix(103, 0).UTC().Format(time.RFC3339), Name: "mcp_auth_ok", Fields: map[string]any{"auth_kind": "configured_mcp_bearer", "client_id": "shared-name"}},
	}
	seen := clientAccessLastSeen(events, 200)
	if !reflect.DeepEqual(seen, map[string]int64{"oauth:oauth": 100, "managed:managed": 101}) {
		t.Fatalf("incorrect contact identity: %v", seen)
	}
}
