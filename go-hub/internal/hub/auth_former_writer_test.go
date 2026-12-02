package hub

import (
	"strings"
	"testing"
)

func authContinuityNodeAt(t *testing.T, dir, mode, source, localID string) *Server {
	t.Helper()
	t.Setenv("GPTADMIN_AUTH_MODE", mode)
	t.Setenv("GPTADMIN_AUTH_SOURCE_ID", source)
	t.Setenv("GPTADMIN_CONFIG_DIR", dir)
	cfg := FromEnv()
	cfg.CtlToken = "fixture-owner"
	cfg.OAuthClientSecret = "fixture-signing"
	cfg.PublicOrigin = "https://hub.example"
	cfg.MCPResource = "https://hub.example/mcp"
	cfg.ExistingMCPBearers = nil
	s := New(cfg)
	if err := s.RegisterLocalExecutor(mode, map[string]string{"server_id": localID, "public_key": localID + "-public", "fingerprint": localID + "-fingerprint"}, strings.Repeat("x", 32)); err != nil {
		t.Fatal(err)
	}
	if err := s.InitializeAuthContinuity(); err != nil {
		t.Fatal(err)
	}
	return s
}

// Regression for the 2026-12-02 node-100 outage: the node was the elected
// auth writer, then lost its quorum (ordered mesh mode disables the legacy
// Raft voters) and restarted as a reader whose env still pinned an older
// writer. Its last applied snapshot is its own committed authority; refusing
// every authenticated request with 503 until a new writer appears is a total
// outage. A reader must keep serving its own last snapshot.
func TestFormerWriterRestartedAsReaderServesOwnSnapshot(t *testing.T) {
	dir := physicalTempDir(t)
	writer := authContinuityNodeAt(t, dir, "writer", "", "node-100")
	token, _, err := writer.issueManagedMCPToken("ordinary", 7, writer.cfg.PublicOrigin, writer.cfg.MCPResource)
	if err != nil {
		t.Fatal(err)
	}
	if got := authContinuityHTTP(writer, "GET", "/mcp", token, nil); got.Code != 200 {
		t.Fatalf("writer rejected its token: %d %s", got.Code, got.Body.String())
	}
	writer.Close()

	reader := authContinuityNodeAt(t, dir, "reader", "stale-old-writer", "node-100")
	t.Cleanup(func() { reader.Close() })
	if got := authContinuityHTTP(reader, "GET", "/mcp", token, nil); got.Code != 200 {
		t.Fatalf("former writer as reader: %d %s", got.Code, got.Body.String())
	}
	if _, _, err := reader.issueManagedMCPToken("forbidden", 7, reader.cfg.PublicOrigin, reader.cfg.MCPResource); err == nil {
		t.Fatal("reader may serve its own snapshot but must not mutate authority")
	}
}

// A snapshot written by some other writer that is not the enrolled source
// stays rejected.
func TestReaderStillRejectsForeignWriterSnapshot(t *testing.T) {
	dir := physicalTempDir(t)
	writer := authContinuityNodeAt(t, dir, "writer", "", "foreign-writer")
	writer.Close()
	reader := authContinuityNodeAt(t, dir, "reader", "enrolled-writer", "node-100")
	t.Cleanup(func() { reader.Close() })
	if got := authContinuityHTTP(reader, "GET", "/mcp", "anything", nil); got.Code != 503 {
		t.Fatalf("foreign snapshot admitted: %d %s", got.Code, got.Body.String())
	}
}
