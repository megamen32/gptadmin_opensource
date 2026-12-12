package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

// Handler/storage regression. Native acceptance separately exercises the
// packaged Node, authenticated HTTP, a lost response and process restart.
func TestClientAccessAtomicCommitAndRecovery(t *testing.T) {
	s := authContinuityNode(t, "writer", "")
	_, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["owner-superuser"] = AccessProfile{ID: "owner-superuser", Name: "Owner", InstructionSetID: "default", AccessMode: "full", ApprovalMode: "bounded_autonomous", AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, Version: 1}
		profiles["preset-readonly"] = AccessProfile{ID: "preset-readonly", Name: "Read only", InstructionSetID: "default", AccessMode: "readonly", ApprovalMode: "read_only", AllowedTargets: []string{"*"}, AllowedTools: []string{"*"}, Version: 1}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, issued, err := s.issueManagedMCPToken("atomic-fixture", 7, s.cfg.PublicOrigin, s.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/api/client-access/" + url.PathEscape(issued.ID)
	request := func(method, target string, body any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		response := authContinuityHTTP(s, method, target, "fixture-owner", raw)
		if response.Code != status {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, target, response.Code, status, response.Body.String())
		}
		result := map[string]any{}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	original := s.managedMCP[issued.ID]
	body := map[string]any{"level": "owner", "profile_id": "owner-superuser", "profile_version": 1,
		"binding_revision": original.BindingRevision, "request_key": "atomic-owner-one", "confirm": true}
	applied := request(http.MethodPut, path, body, http.StatusOK)
	operation, _ := applied["operation_id"].(string)
	if operation == "" {
		t.Fatal("missing durable operation ID")
	}
	stored := s.managedMCP[issued.ID]
	if stored.Role != "owner" || stored.ProfileID != "owner-superuser" || stored.BindingRevision != original.BindingRevision+1 {
		t.Fatalf("role and profile were not committed once: role=%s profile=%s revision=%d", stored.Role, stored.ProfileID, stored.BindingRevision)
	}
	again := request(http.MethodPut, path, body, http.StatusOK)
	if again["operation_id"] != operation || s.managedMCP[issued.ID].BindingRevision != stored.BindingRevision {
		t.Fatal("same request key executed a second transition")
	}
	recovered := request(http.MethodGet, path+"?request_key=atomic-owner-one", nil, http.StatusOK)
	if recovered["operation_id"] != operation {
		t.Fatal("lost response was not recoverable by key")
	}
	conflict := make(map[string]any)
	for k, v := range body {
		conflict[k] = v
	}
	conflict["level"] = "readonly"
	conflict["profile_id"] = "preset-readonly"
	request(http.MethodPut, path, conflict, http.StatusConflict)
	// The old API remains supported. Its independent revision must fence undo.
	external := authContinuityHTTP(s, http.MethodPut, "/admin/api/client-roles/"+url.PathEscape(issued.ID), "fixture-owner", []byte(`{"role":"client"}`))
	if external.Code != 200 {
		t.Fatalf("legacy role update: %d %s", external.Code, external.Body.String())
	}
	request(http.MethodPut, path, map[string]any{"undo_of": operation, "binding_revision": stored.BindingRevision, "request_key": "undo-after-external", "confirm": true}, http.StatusPreconditionFailed)
	if s.managedMCP[issued.ID].Role != "client" {
		t.Fatal("undo erased an external change")
	}
	current := s.managedMCP[issued.ID]
	copyBody := map[string]any{"level": "custom", "profile_id": "owner-superuser", "profile_version": 1,
		"binding_revision": current.BindingRevision, "request_key": "copy-and-bind-once", "confirm": true,
		"constraints": map[string]any{"read_roots": []string{"/srv/atomic-fixture"}}}
	copied := request(http.MethodPut, path, copyBody, http.StatusOK)
	copiedID := s.managedMCP[issued.ID].ProfileID
	count := len(s.accessProfiles)
	if copiedID == "owner-superuser" || copiedID == "" || s.accessProfiles[copiedID].ReadRoots == nil {
		t.Fatal("scoped copy was not created and bound")
	}
	repeatedCopy := request(http.MethodPut, path, copyBody, http.StatusOK)
	if copied["operation_id"] != repeatedCopy["operation_id"] || len(s.accessProfiles) != count {
		t.Fatal("retry created an orphan or duplicated profile")
	}
	snapshot, err := s.currentWriterControlBundle()
	if err != nil {
		t.Fatal(err)
	}
	replica := authContinuityNode(t, "reader", "writer-identity")
	replica.mu.Lock()
	err = replica.commitAuthSnapshotLocked(snapshot, true)
	replica.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	replicaBody := authContinuityHTTP(replica, http.MethodGet, path+"?request_key=copy-and-bind-once", "fixture-owner", nil)
	if replicaBody.Code != 200 {
		t.Fatalf("replica receipt: %d %s", replicaBody.Code, replicaBody.Body.String())
	}
	var replicaResult map[string]any
	if err = json.Unmarshal(replicaBody.Body.Bytes(), &replicaResult); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(replicaResult["operation_id"]) != fmt.Sprint(copied["operation_id"]) {
		t.Fatal("receipt did not follow authority snapshot")
	}
}
