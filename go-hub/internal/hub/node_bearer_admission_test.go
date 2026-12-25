package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Focused real HTTP/private-store regression. No fleet execution or runtime
// acceptance is claimed. Expected <5 seconds; maximum 30 seconds in cloud CI.
//
// The token has the form issued before signed connection rights, which every
// reader still has to take to the writer.
func bearerAdmissionNodes(t *testing.T) (*Server, *Server, string, string) {
	t.Helper()
	writer, member, token, nodeKey := signedConnectionNodes(t)
	claims, err := writer.verifyJWT(token)
	if err != nil {
		t.Fatal(err)
	}
	if token, err = writer.signJWT(claims); err != nil {
		t.Fatal(err)
	}
	return writer, member, token, nodeKey
}

func signedConnectionNodes(t *testing.T) (*Server, *Server, string, string) {
	t.Helper()
	writer := membershipWriterNode(t, "writer-node")
	server := httptest.NewServer(writer.Handler())
	t.Cleanup(server.Close)
	writer.cfg.NodePublicURL = server.URL
	writer.ensureWriterSelfEntry()
	_, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		profiles["fixture"] = AccessProfile{ID: "fixture", AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted,
			AllowedTargets: []string{"shell:member-a"}, AllowedTools: []string{"shell_exec"}, Version: 1, UpdatedAt: time.Now().UTC()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	writer.mu.Lock()
	writer.oauthClients["fixture-oauth"] = oauthClientMetadata{CreatedAt: time.Now().Unix(), ProfileID: "fixture"}
	err = writer.saveOAuthClientsStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := membershipHTTP(writer, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil); got.Code != http.StatusOK {
		t.Fatal("profile generation export", got.Code)
	}
	member, nodeID, nodeKey := membershipMemberNode(t, "member-a", server.URL, writer.authLocalID)
	member.cfg.OAuthClientSecret = "" // The reader never receives the writer signer.
	grant := membershipIssueGrant(t, writer, "shell:member-a")
	if got := membershipJoin(t, writer, grant, nodeID, nodeKey, "shell:member-a", "http://127.0.0.1:1"); got["__status"] != http.StatusOK {
		t.Fatal("join", got)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	member.membershipMemberTick(client, true)
	member.membershipMemberTick(client, false)
	token, err := writer.issueOAuthAccessToken("fixture-oauth", writer.cfg.MCPResource, "gptadmin.read gptadmin.exec")
	if err != nil {
		t.Fatal(err)
	}
	return writer, member, token, nodeKey
}

func TestNodeBearerAdmissionPreservesOriginalCallerAndLocalPolicy(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	if _, err := member.verifyJWT(token); err == nil {
		t.Fatal("fixture reader unexpectedly verifies writer signature locally")
	}
	request := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	if !member.mcpAuth(response, request) {
		t.Fatalf("writer bearer rejected: %d %s", response.Code, response.Body.String())
	}
	claims, _ := request.Context().Value(authClaimsContextKey{}).(map[string]any)
	if claims["client_id"] != "fixture-oauth" || claims["sub"] != "admin" || claims["iss"] != writer.cfg.PublicOrigin {
		t.Fatal("original caller changed")
	}
	if AccessProfileIDFromRequest(request) != "fixture" {
		t.Fatal("actual replicated profile selection lost")
	}
	if authorizeToolCall(request, "shell:member-a", "shell_exec") != nil {
		t.Fatal("allowed call denied")
	}
	if authorizeToolCall(request, "shell:other", "shell_exec") == nil || authorizeToolCall(request, "shell:member-a", "mcp_manage") == nil {
		t.Fatal("local policy bypass")
	}
}

func TestNodeBearerAdmissionWaitsForHandoffHeartbeat(t *testing.T) {
	writer, member, token, key := bearerAdmissionNodes(t)
	orderedMemberFixtureView(t, writer, "member-mesh")
	writer.membershipMu.Lock()
	node := writer.membership.Nodes[member.nodeIdentity.NodeID]
	node.LeaseExpires = time.Now().Add(-time.Minute)
	node.State = nodeStateOffline
	writer.membershipMu.Unlock()
	body, _ := json.Marshal(map[string]string{"token": token})
	result := make(chan int, 1)
	go func() { result <- admissionHTTP(writer, key, body).Code }()
	select {
	case code := <-result:
		t.Fatalf("admission returned %d before fresh heartbeat", code)
	case <-time.After(100 * time.Millisecond):
	}
	member.membershipMemberTick(&http.Client{Timeout: time.Second}, false)
	select {
	case code := <-result:
		if code != http.StatusOK {
			t.Fatalf("admission after fresh heartbeat: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("admission did not finish")
	}
}

func TestNodeBearerAdmissionRevocationDuringHandoff(t *testing.T) {
	writer, member, token, key := bearerAdmissionNodes(t)
	orderedMemberFixtureView(t, writer, "member-mesh")
	writer.membershipMu.Lock()
	node := writer.membership.Nodes[member.nodeIdentity.NodeID]
	node.LeaseExpires = time.Now().Add(-time.Minute)
	writer.membershipMu.Unlock()
	body, _ := json.Marshal(map[string]string{"token": token})
	result := make(chan int, 1)
	go func() { result <- admissionHTTP(writer, key, body).Code }()
	select {
	case code := <-result:
		t.Fatalf("expired lease returned %d before revocation", code)
	case <-time.After(100 * time.Millisecond):
	}
	writer.membershipMu.Lock()
	node.State = nodeStateDisabled
	node.LeaseExpires = time.Now().Add(time.Minute)
	writer.membershipMu.Unlock()
	if code := <-result; code != http.StatusForbidden {
		t.Fatalf("disabled member got %d", code)
	}
}

func TestNodeBearerAdmissionRejectsInvalidAndDisabledAuthority(t *testing.T) {
	writer, member, token, nodeKey := bearerAdmissionNodes(t)
	body, _ := json.Marshal(map[string]string{"token": token})
	for _, outer := range []string{"", "fixture-owner", token} {
		if got := membershipHTTP(writer, http.MethodPost, nodeBearerAdmissionPath, outer, body); got.Code != http.StatusUnauthorized {
			t.Fatalf("non-node outer accepted: %d", got.Code)
		}
	}
	// Different signer, expiry and audience must be checked by the writer.
	for _, claims := range []map[string]any{
		{"exp": time.Now().Add(-time.Hour).Unix()},
		{"exp": time.Now().Add(time.Hour).Unix(), "iss": "https://foreign.example", "aud": "https://foreign.example/mcp", "kid": writer.jwtKeyID()},
	} {
		bad, err := writer.signJWT(claims)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), bad); err == nil {
			t.Fatal("invalid writer bearer admitted")
		}
	}
	if _, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token+"x"); err == nil {
		t.Fatal("tampered token admitted")
	}
	writer.membershipMu.Lock()
	writer.membership.Nodes[member.nodeIdentity.NodeID].State = nodeStateDisabled
	writer.membershipMu.Unlock()
	if got := admissionHTTP(writer, nodeKey, body); got.Code != http.StatusForbidden {
		t.Fatal("disabled node admitted", got.Code)
	}
}

func TestNodeBearerAdmissionBindsProofAndNeverRedirects(t *testing.T) {
	_, member, token, _ := bearerAdmissionNodes(t)
	state := member.authState
	good := nodeBearerAdmission{WriterID: state.WriterID, Generation: state.Generation,
		AuthorityDigest: state.Digest, TokenDigest: hashNodeSecret(token), Claims: map[string]any{"client_id": "fixture-oauth"}}
	for _, kind := range []string{"writer", "generation", "authority", "token", "oversized", "trailing", "redirect", "status", "unauthorized", "forbidden"} {
		t.Run(kind, func(t *testing.T) {
			proof := good
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "writer":
					proof.WriterID = "foreign"
				case "generation":
					proof.Generation++
				case "authority":
					proof.AuthorityDigest = "foreign"
				case "token":
					proof.TokenDigest = "foreign"
				case "oversized":
					w.Write(bytes.Repeat([]byte("x"), nodeBearerAdmissionLimit+1))
					return
				case "redirect":
					http.Redirect(w, r, "http://127.0.0.1:1", http.StatusTemporaryRedirect)
					return
				case "status":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case "unauthorized":
					w.WriteHeader(http.StatusUnauthorized)
					return
				case "forbidden":
					w.WriteHeader(http.StatusForbidden)
					return
				}
				json.NewEncoder(w).Encode(proof)
				if kind == "trailing" {
					w.Write([]byte(`{}`))
				}
			}))
			defer server.Close()
			member.nodeIdentity.WriterURL = server.URL
			_, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
			if kind == "unauthorized" || kind == "forbidden" {
				if err == nil || nodeBearerUnavailable(err) || len(nodeBearerUnavailableAuditFields(err)) != 0 {
					t.Fatalf("writer %s was not preserved as a genuine authorization denial: %v", kind, err)
				}
				return
			}
			if err == nil || !nodeBearerUnavailable(err) {
				t.Fatal("unbound proof admitted or misleading reauthentication", err)
			}
			wantReason := "proof_validation"
			if kind == "writer" {
				wantReason = "control_source_mismatch"
			}
			if kind == "generation" {
				wantReason = "snapshot_generation_mismatch"
			}
			if kind == "redirect" || kind == "status" {
				wantReason = "writer_status"
			}
			assertNodeBearerUnavailableReason(t, err, wantReason)
		})
	}
}

func TestNodeBearerAdmissionReleasesGateBeforeResponseAndBoundsAdmission(t *testing.T) {
	writer, member, token, nodeKey := bearerAdmissionNodes(t)
	raw, _ := json.Marshal(map[string]string{"token": token})
	w := &blockedAuthResponse{ResponseWriter: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
	request := httptest.NewRequest("POST", nodeBearerAdmissionPath, bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer "+nodeKey)
	done := make(chan struct{})
	deadlineWriter := &admissionDeadlineWriter{ResponseWriter: w}
	go func() { writer.Handler().ServeHTTP(deadlineWriter, request); close(done) }()
	defer func() { close(w.release); <-done }()
	select {
	case <-w.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("response not reached")
	}
	if !writer.authMu.TryLock() {
		t.Fatal("admission holds generation lock across response write")
	}
	writer.authMu.Unlock()
	if !writer.mu.TryLock() {
		t.Fatal("admission holds hub lock across response write")
	}
	writer.mu.Unlock()
	if deadlineWriter.deadline.Sub(time.Now()) > 5*time.Second || deadlineWriter.deadline.IsZero() {
		t.Fatal("body read deadline absent")
	}
	for i := 0; i < cap(member.nodeBearerAdmissionSlots); i++ {
		member.nodeBearerAdmissionSlots <- struct{}{}
	}
	response := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "https://member.example/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if member.mcpAuth(response, r) || response.Code != http.StatusTooManyRequests || response.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("busy writer falsely requests OAuth reconnect", response.Code)
	}
	for i := 0; i < cap(member.nodeBearerAdmissionSlots); i++ {
		<-member.nodeBearerAdmissionSlots
	}
	if got := admissionHTTP(writer, nodeKey, []byte(`{"token":"`+strings.Repeat("x", 17000)+`"}`)); got.Code != http.StatusBadRequest {
		t.Fatal("oversized token admitted", got.Code)
	}
}

// Local deadline spy only. Positive delegated authentication above uses a real
// httptest TCP server and the actual ingress wrapper, not this test boundary.
type admissionDeadlineWriter struct {
	http.ResponseWriter
	deadline time.Time
}

func (w *admissionDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}
func admissionHTTP(writer *Server, nodeKey string, body []byte) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	w := &admissionDeadlineWriter{ResponseWriter: response}
	r := httptest.NewRequest("POST", nodeBearerAdmissionPath, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+nodeKey)
	writer.Handler().ServeHTTP(w, r)
	return response
}

func TestNodeBearerAdmissionMatchesSanitizedControlSnapshot(t *testing.T) {
	writer, member, token, _ := bearerAdmissionNodes(t)
	writer.mu.Lock()
	writer.managedMCP["legacy-owner"] = managedMCPToken{ID: "legacy-owner", TokenKind: "legacy_ctl", TokenValue: writer.cfg.CtlToken}
	err := writer.saveManagedMCPStateLocked()
	writer.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// Control-only metadata is not replicated and must not break ordinary OAuth.
	r := httptest.NewRequest("POST", "https://member.example/mcp", nil)
	if _, err := member.verifyJWTForRequest(r, token); err != nil {
		t.Fatal("writer-private control record broke scoped admission", err)
	}
}

func TestCtlAuthDistinguishesUnavailableBearerTransport(t *testing.T) {
	_, member, token, _ := bearerAdmissionNodes(t)
	writerURL := member.nodeIdentity.WriterURL
	member.nodeIdentity.WriterURL = "http://127.0.0.1:1"
	called := false
	handler := member.requireCtl(func(w http.ResponseWriter, r *http.Request) { called = true })
	request := func(bearer string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://member.example/ctl", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		return r
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request(token))
	if response.Code != http.StatusBadGateway {
		t.Fatalf("unavailable admission status = %d, want %d", response.Code, http.StatusBadGateway)
	}
	if called {
		t.Fatal("handler ran after unavailable bearer admission")
	}
	if got := response.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("unavailable admission emitted auth challenge %q", got)
	}
	member.nodeIdentity.WriterURL = writerURL
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request("not-a-jwt"))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("invalid bearer status = %d, want %d", response.Code, http.StatusUnauthorized)
	}
	if got := response.Header().Get("WWW-Authenticate"); got == "" {
		t.Fatal("invalid bearer missing auth challenge")
	}
	if called {
		t.Fatal("handler ran after invalid bearer")
	}
}

func TestNodeBearerUnavailableReasonAuditAllowlist(t *testing.T) {
	cases := []struct {
		name        string
		reason      nodeBearerUnavailableReason
		want        string
		unavailable bool
	}{
		{"state readiness", nodeBearerReasonState, "state_not_ready", true},
		{"eight slot capacity", nodeBearerReasonCapacity, "admission_capacity", true},
		{"timeout", nodeBearerReasonTimeout, "timeout", true},
		{"transport", nodeBearerReasonTransport, "transport", true},
		{"writer status", nodeBearerReasonWriterStatus, "writer_status", true},
		{"proof validation", nodeBearerReasonProof, "proof_validation", true},
		{"unknown never leaks", nodeBearerUnavailableReason("https://private/token"), "unspecified", true},
		{"authorization denial has no diagnostic", nodeBearerUnavailableReason("secret"), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &nodeBearerAdmissionError{unavailable: tc.unavailable, reason: tc.reason}
			fields := nodeBearerAuthDeniedAuditFields(err)
			if !tc.unavailable {
				if _, ok := fields["unavailable_reason"]; ok {
					t.Fatalf("non-unavailable error emitted diagnostic: %#v", fields)
				}
				return
			}
			if len(fields) != 1 || fields["unavailable_reason"] != tc.want {
				t.Fatalf("audit fields = %#v, want unavailable_reason=%q only", fields, tc.want)
			}
		})
	}
}

func assertNodeBearerUnavailableReason(t *testing.T, err error, want string) {
	t.Helper()
	if got, ok := nodeBearerUnavailableReasonCode(err); !ok || got != want {
		t.Fatalf("unavailable reason = %q, present=%t; want %q", got, ok, want)
	}
	fields := nodeBearerUnavailableAuditFields(err)
	delete(fields, "unavailable_cause") // covered by node_bearer_cause_test.go
	if len(fields) != 1 || fields["unavailable_reason"] != want {
		t.Fatalf("audit fields = %#v, want unavailable_reason=%q only", fields, want)
	}
}

func TestNodeBearerAdmissionClassifiesStateAndCapacity(t *testing.T) {
	t.Run("state not ready", func(t *testing.T) {
		_, member, token, _ := bearerAdmissionNodes(t)
		member.nodeIdentity = nil
		_, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
		assertNodeBearerUnavailableReason(t, err, "state_not_ready")
	})
	t.Run("8-slot capacity", func(t *testing.T) {
		_, member, token, _ := bearerAdmissionNodes(t)
		for i := 0; i < cap(member.nodeBearerAdmissionSlots); i++ {
			member.nodeBearerAdmissionSlots <- struct{}{}
		}
		defer func() {
			for i := 0; i < cap(member.nodeBearerAdmissionSlots); i++ {
				<-member.nodeBearerAdmissionSlots
			}
		}()
		_, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
		assertNodeBearerUnavailableReason(t, err, "admission_capacity")
	})
}

func TestNodeBearerAdmissionClassifiesTimeoutAndTransport(t *testing.T) {
	t.Run("transport", func(t *testing.T) {
		_, member, token, _ := bearerAdmissionNodes(t)
		member.nodeIdentity.WriterURL = "http://127.0.0.1:1"
		_, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
		assertNodeBearerUnavailableReason(t, err, "transport")
	})
	t.Run("timeout", func(t *testing.T) {
		_, member, token, _ := bearerAdmissionNodes(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(6 * time.Second)
		}))
		defer server.Close()
		member.nodeIdentity.WriterURL = server.URL
		_, err := member.verifyJWTForRequest(httptest.NewRequest("POST", "https://member.example/mcp", nil), token)
		assertNodeBearerUnavailableReason(t, err, "timeout")
	})
}

func TestNodeBearerUnavailableHTTPContract(t *testing.T) {
	for _, tc := range []struct {
		reason nodeBearerUnavailableReason
		status int
		code   string
		retry  bool
	}{
		{nodeBearerReasonState, 503, "auth_snapshot_not_ready", true},
		{nodeBearerReasonCapacity, 429, "auth_admission_capacity", true},
		{nodeBearerReasonTimeout, 504, "auth_writer_timeout", true},
		{nodeBearerReasonTransport, 502, "auth_writer_transport", true},
		{nodeBearerReasonWriterStatus, 503, "auth_writer_not_ready", true},
		{nodeBearerReasonProof, 502, "auth_proof_invalid", false},
		{"control_source_mismatch", 409, "auth_control_source_mismatch", false},
		{"snapshot_generation_mismatch", 409, "auth_snapshot_generation_mismatch", true},
		{"SECRET_raw_value", 503, "auth_admission_unavailable", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeNodeBearerUnavailable(w, &nodeBearerAdmissionError{unavailable: true, reason: tc.reason})
			var body map[string]any
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || w.Code != tc.status || body["code"] != tc.code || body["retryable"] != tc.retry || body["executed"] != false || strings.Contains(w.Body.String(), "SECRET_") || w.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("wrong safe admission response: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNodeBearerAdmissionRefreshesChangedAuthorityBeforeDispatch(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		name, wantStatus, wantCalls := "allow", http.StatusOK, int32(1)
		if revoke {
			name, wantStatus, wantCalls = "revoke", http.StatusForbidden, 0
		}
		t.Run(name, func(t *testing.T) {
			writer, member, token, _ := bearerAdmissionNodes(t)
			before := member.authState.Generation
			_, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
				p := profiles["fixture"]
				p.Name = "changed between reader heartbeats"
				p.Version++
				if revoke {
					p.AllowedTools = []string{"fs_read"}
				}
				profiles["fixture"] = p
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			handler := member.authSnapshotGate(http.HandlerFunc(member.requireCtl(func(w http.ResponseWriter, r *http.Request) {
				if AccessProfileIDFromRequest(r) != "fixture" {
					t.Error("original caller profile lost")
				}
				if err := authorizeToolCall(r, "shell:member-a", "shell_exec"); err != nil {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				calls.Add(1)
				w.WriteHeader(http.StatusOK)
			})))
			server := httptest.NewServer(handler)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp-relay/call", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal("automatic snapshot recovery did not finish", err)
			}
			_ = resp.Body.Close()
			server.Close()
			if resp.StatusCode != wantStatus || calls.Load() != wantCalls {
				t.Fatalf("status=%d calls=%d want status=%d calls=%d", resp.StatusCode, calls.Load(), wantStatus, wantCalls)
			}
			if member.authState.Generation <= before {
				t.Fatal("reader did not apply the authenticated newer snapshot")
			}
			if !member.authMu.TryLock() {
				t.Fatal("refreshed admission leaked its generation lock")
			}
			member.authMu.Unlock()
		})
	}
}

// A timeout in the authenticated writer admission path is not a denied token
// or a command receipt. After recovery the same authorization is checked again
// and an explicit new request may dispatch once; the first request never did.
func TestEnrolledMCPAdmission504FailsClosedAndRecovers(t *testing.T) {
	_, member, token, _ := bearerAdmissionNodes(t)
	originalWriter := member.nodeIdentity.WriterURL
	slowWriter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(7 * time.Second):
		}
	}))
	defer slowWriter.Close()
	calls := 0
	serve := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://member.example/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp := httptest.NewRecorder()
		if member.mcpAuth(resp, req) {
			if err := authorizeToolCall(req, "shell:member-a", "shell_exec"); err != nil {
				t.Fatalf("caller lost originally authorized target: %v", err)
			}
			if err := authorizeToolCall(req, "shell:other", "shell_exec"); err == nil {
				t.Fatal("authentication recovery expanded the original profile")
			}
			calls++
			resp.WriteHeader(http.StatusNoContent)
		}
		return resp
	}
	member.nodeIdentity.WriterURL = slowWriter.URL
	failed := serve(token)
	var body map[string]any
	if err := json.Unmarshal(failed.Body.Bytes(), &body); err != nil {
		t.Fatalf("504 returned a non-JSON error: %v", err)
	}
	if failed.Code != http.StatusGatewayTimeout || body["code"] != "auth_writer_timeout" ||
		body["executed"] != false || body["retryable"] != true || calls != 0 {
		t.Fatalf("writer timeout did not fail before execution: %d %#v calls=%d", failed.Code, body, calls)
	}
	member.nodeIdentity.WriterURL = originalWriter
	if denied := serve("not-a-jwt"); denied.Code != http.StatusUnauthorized || calls != 0 {
		t.Fatalf("invalid token was not rejected after recovery: %d calls=%d", denied.Code, calls)
	}
	if ok := serve(token); ok.Code != http.StatusNoContent || calls != 1 {
		t.Fatalf("authorized request did not recover: %d calls=%d", ok.Code, calls)
	}
}
