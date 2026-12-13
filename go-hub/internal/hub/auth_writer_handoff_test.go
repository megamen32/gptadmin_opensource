package hub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLegacyUseRequiresNewerSnapshotBeforePromotion(t *testing.T) {
	source := authContinuityNode(t, "writer", "")
	dir := physicalTempDir(t)
	open := func(mode string) *Server {
		return authContinuityNodeAt(t, dir, mode, "writer-identity", "target")
	}
	export := func() []byte {
		r := authContinuityHTTP(source, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil)
		if r.Code != 200 {
			t.Fatal(r.Code)
		}
		return r.Body.Bytes()
	}
	old := export()
	reader := open("reader")
	defer reader.Close()
	apply := func(snapshot []byte, want int) {
		t.Helper()
		if r := authContinuityHTTP(reader, "POST", "/admin/api/auth-snapshot/apply", "fixture-owner", snapshot); r.Code != want {
			t.Fatalf("apply status %d, want %d", r.Code, want)
		}
	}
	apply(old, 200)
	reader.Close()
	open("legacy").Close()
	reader = open("reader")
	defer reader.Close()
	if r := authContinuityHTTP(reader, "GET", "/mcp", "fixture-owner", nil); r.Code != 503 {
		t.Fatalf("retained slot served: %d", r.Code)
	}
	apply(old, 409)
	token, _, err := source.issueManagedMCPToken("fresh", 7, source.cfg.PublicOrigin, source.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	apply(export(), 200)
	reader.Close()
	source.Close()
	writer := open("writer")
	defer writer.Close()
	if r := authContinuityHTTP(writer, "GET", "/mcp", token, nil); r.Code != 200 {
		t.Fatalf("fresh authority unavailable: %d", r.Code)
	}
}

func TestSingleWriterHandoffPreservesReplicatedAuth(t *testing.T) {
	primary := authContinuityNode(t, "writer", "")
	reader := authContinuityNode(t, "reader", "writer-identity")
	token, _, err := primary.issueManagedMCPToken("ordinary", 7, primary.cfg.PublicOrigin, primary.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	registration := authContinuityHTTP(primary, "POST", "/register", "", []byte(`{"redirect_uris":["http://127.0.0.1:49173/callback"],"client_name":"handoff-probe"}`))
	if registration.Code != 201 {
		t.Fatalf("register: %d %s", registration.Code, registration.Body.String())
	}
	var client map[string]any
	if err = json.Unmarshal(registration.Body.Bytes(), &client); err != nil {
		t.Fatal(err)
	}
	exported := authContinuityHTTP(primary, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil)
	if exported.Code != 200 {
		t.Fatalf("export %d", exported.Code)
	}
	applied := authContinuityHTTP(reader, "POST", "/admin/api/auth-snapshot/apply", "fixture-owner", exported.Body.Bytes())
	if applied.Code != 200 {
		t.Fatalf("apply %d: %s", applied.Code, applied.Body.String())
	}
	cfg := reader.cfg
	if err = reader.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.AuthMode = "writer"
	cfg.AuthSourceID = ""
	promoted := New(cfg)
	defer promoted.Close()
	if err = promoted.RegisterLocalExecutor("reader", map[string]string{"server_id": "reader-identity", "public_key": "reader-public", "fingerprint": "reader-fingerprint"}, strings.Repeat("x", 32)); err != nil {
		t.Fatal(err)
	}
	if err = promoted.InitializeAuthContinuity(); err != nil {
		t.Fatal(err)
	}
	if promoted.authState.ReadOnly || promoted.authState.WriterID != "reader-identity" {
		t.Fatalf("writer state %+v", promoted.authState)
	}
	if got := authContinuityHTTP(promoted, "GET", "/mcp", token, nil); got.Code == 401 {
		t.Fatal("prior managed token rejected")
	}
	id, _ := client["client_id"].(string)
	if _, ok := promoted.oauthClients[id]; !ok {
		t.Fatal("registered client lost during handoff")
	}
	r := authContinuityHTTP(promoted, "POST", "/register", "", []byte(`{"redirect_uris":["http://127.0.0.1:49174/callback"],"client_name":"new-writer-probe"}`))
	if r.Code != 201 {
		t.Fatalf("new writer cannot register: %d %s", r.Code, r.Body.String())
	}
}
