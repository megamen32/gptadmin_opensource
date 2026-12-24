package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/connectionrights"
)

// Two connections of one client are two authorities. An executor that checks
// access itself must be able to tell their otherwise identical commands apart.
func TestNativeQueueProjectionPreservesOriginalAdmissionLineage(t *testing.T) {
	signer, public := rightsSigner(t, "shared")
	hub := &Server{}
	records := connectionRecords{}
	for _, id := range []string{"grant-a", "grant-b"} {
		subject := connectionrights.SubjectOf(connectionrights.KindOAuth, id)
		record, err := connectionrights.Issue(signer, subject, 1, []string{"fixture-node"}, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		records[subject] = record
	}
	hub.connectionRights.install(connectionRightsBundle{}, public, records, time.Now())
	project := func(grant string) []byte {
		t.Helper()
		claims := map[string]any{"sub": "fixture-owner", "client_id": "fixture-client", "oauth_binding_id": grant}
		r := requestWithAuthClaims(httptest.NewRequest(http.MethodPost, "/mcp", nil), claims)
		r = r.WithContext(context.WithValue(r.Context(), launchConnectionKey{}, launchConnection(oauthConnectionID(claims), "", oauthClientMetadata{}, true, managedMCPToken{}, false)))
		job := &shellJob{ID: "same-fixture-receipt", Server: "fixture-node", ToolName: "shell_exec",
			Arguments: map[string]any{"cmd": "printf harmless"}, Caller: taskCallerFromRequest(r)}
		payload := map[string]any{"cmd": "printf harmless"}
		hub.attachConnectionRights(payload, job, httptest.NewRequest(http.MethodGet, "/queue/fixture-node?connection_rights=1", nil))
		encoded, err := json.Marshal(payload[connectionrights.Field])
		if err != nil {
			t.Fatal(err)
		}
		record, err := connectionrights.Decode(encoded)
		if err != nil || connectionrights.Verify(public, record) != nil || record.Record.Subject != connectionrights.SubjectOf(connectionrights.KindOAuth, grant) {
			t.Fatalf("the offer carries no verifiable decision of %s: %v", grant, err)
		}
		return encoded
	}
	if bytes.Equal(project("grant-a"), project("grant-b")) {
		t.Fatal("two connections collapsed into one")
	}
}
