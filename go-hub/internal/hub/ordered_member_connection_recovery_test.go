package hub

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A TCP ingress chooses an upstream when it accepts the connection. Moving its
// writer route does not move an already pooled HTTP keep-alive connection.
func TestOrderedMemberReleasesFencedHeartbeatConnection(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	original := member.authState
	setOwner := orderedMemberFixtureView(t, member, "member-mesh")
	if err := member.reconcileOrderedAuthority(); err != nil {
		t.Fatal(err)
	}
	setOwner("writer-mesh")

	type connectionKey struct{}
	var connections, writerHeartbeats atomic.Int32
	handler := writer.Handler()
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(connectionKey{}).(int32) == 1 {
			// The first connection remains attached to the demoted reader.
			// Fully consume the body, as the real membership error path does.
			_, _ = io.Copy(io.Discard, r.Body)
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "ordered writer is writer-mesh"})
			return
		}
		if r.URL.Path == "/admin/api/nodes/heartbeat" {
			writerHeartbeats.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	ingress.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, connectionKey{}, connections.Add(1))
	}
	ingress.Start()
	defer ingress.Close()
	member.nodeIdentity.WriterURL = ingress.URL
	writer.membership.WriterURL = ingress.URL
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	member.membershipMemberTick(client, true)
	if connections.Load() != 1 || writerHeartbeats.Load() != 0 {
		t.Fatal("a rejected heartbeat was replayed inside the same maintenance tick")
	}
	member.membershipMemberTick(client, true)
	if connections.Load() != 2 || writerHeartbeats.Load() != 1 {
		t.Fatalf("heartbeat stayed pinned to the fenced connection: connections=%d writer_heartbeats=%d",
			connections.Load(), writerHeartbeats.Load())
	}
	member.mu.Lock()
	state := member.authState
	member.mu.Unlock()
	if state.WriterID != original.WriterID || !state.ReadOnly || state.Pending ||
		state.Generation != original.Generation || state.Digest != original.Digest {
		t.Fatal("fresh writer connection did not restore the same-generation reader snapshot")
	}
	request := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	if !member.mcpAuth(response, request) {
		t.Fatalf("original caller was not restored: %d %s", response.Code, response.Body.String())
	}
	if authorizeToolCall(request, "shell:other", "shell_exec") == nil {
		t.Fatal("connection recovery expanded the caller's target scope")
	}
}
