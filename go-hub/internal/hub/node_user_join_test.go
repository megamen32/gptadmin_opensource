package hub

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestFullUserJoinWriterAdmission(t *testing.T) {
	writer := membershipWriterNode(t, "owner")
	const base = "/admin/api/nodes/"
	post := func(path, key string, data any, want int) map[string]any {
		t.Helper()
		body, _ := json.Marshal(data)
		res := membershipHTTP(writer, http.MethodPost, base+path, key, body)
		if res.Code != want {
			t.Fatalf("%s: HTTP %d, want %d", path, res.Code, want)
		}
		var result map[string]any
		if json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatal("invalid response")
		}
		return result
	}
	const name = "shell:user-stage"
	grantBody := map[string]string{"name": name, "frp_relay_ipv4": "127.0.0.22"}
	post("grant-user", "fixture-owner", grantBody, 400)
	delete(grantBody, "frp_relay_ipv4")
	post("grant-user", "", grantBody, 401)
	post("grant-user", "fixture-owner", grantBody, 400)
	grantBody["local_id"] = "fixture-executor"
	grantBody["local_fingerprint"] = "fixture-fingerprint"
	grant := post("grant-user", "fixture-owner", grantBody, 200)["grant"].(string)
	request := nodeJoinRequest{Name: name, NodeID: strings.Repeat("a", 32), NodeKey: strings.Repeat("b", 64),
		Endpoints: []string{"https://user.example"}, Build: nodeJoinBuild{GitCommit: GitCommit, BuildVersion: BuildVersion}}
	post("join", grant, request, 403)
	post("join-user", membershipIssueGrant(t, writer, name), request, 403)
	request.Build.GitCommit = "another-build"
	post("join-user", grant, request, 409)
	request.Build.GitCommit = GitCommit
	request.Build.BuildVersion = "other-version"
	post("join-user", grant, request, 409)
	request.Build.BuildVersion = BuildVersion
	request.OrderedNodeID = "not-authorized"
	post("join-user", grant, request, 403)
	request.OrderedNodeID = ""
	post("join-user", grant, request, 403)
	request.LocalID = grantBody["local_id"]
	request.LocalFingerprint = "different"
	post("join-user", grant, request, 403)
	request.LocalFingerprint = grantBody["local_fingerprint"]
	result := post("join-user", grant, request, 200)
	if result["node_id"] != request.NodeID || result["state"] != nodeStateJoining || result["ordered_invitation"] != nil || result["frp_spaceweb_pool"] != nil {
		t.Fatal("unexpected staged membership")
	}
	post("join-user", grant, request, 403)
	post("heartbeat", request.NodeKey, map[string]any{"state": "joining", "local_name": name, "local_id": request.LocalID, "local_fingerprint": "different"}, 403)
}
