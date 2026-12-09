package hub

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestManagedStreamChildProcess(t *testing.T) {
	if os.Getenv("GPTADMIN_STREAM_CHILD_FIXTURE") != "1" {
		return
	}
	listener, err := net.FileListener(os.NewFile(3, "fixture"))
	if err != nil {
		os.Exit(2)
	}
	_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&call) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if call.Method == "subscriptions/listen" {
			w.Header().Set("Content-Type", "text/event-stream")
			ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged", "params": map[string]any{"notifications": call.Params["notifications"], "_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": call.ID}}})
			fmt.Fprintf(w, "data: %s\n\n", ack)
			event, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/resources/updated", "params": map[string]any{"uri": "fixture://a", "_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": call.ID}}})
			fmt.Fprintf(w, "data: %s\n\n", event)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if call.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": map[string]any{"resources": []any{map[string]any{"uri": "fixture://a", "name": "fixture"}}, "tools": []any{}}})
	}))
	os.Exit(0)
}

func TestRegisteredNodeResourceStreamAndOrdinaryRequest(t *testing.T) {
	childListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	childURL := "http://" + childListener.Addr().String()
	childFile, err := childListener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(binary, "-test.run=^TestManagedStreamChildProcess$")
	child.Env = []string{"GPTADMIN_STREAM_CHILD_FIXTURE=1"}
	child.ExtraFiles = []*os.File{childFile}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childFile.Close()
	childListener.Close()
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	dir := t.TempDir()
	registry := filepath.Join(dir, "agents.json")
	if err := os.WriteFile(registry, []byte(fmt.Sprintf(`[{"ref":"fixture","transport":"streamable-http","url":%q,"protocol_version":"2026-07-28","enabled":true}]`, childURL)), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	const secret = "isolated-fixture-signing-secret"
	const credential = "isolated-executor-credential-1234567890"
	hubDir := filepath.Join(dir, "hub")
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hubDir, "access_profiles_state.json"), []byte(`{"profiles":{"fixture-owner":{"id":"fixture-owner","name":"Fixture owner","access_mode":"full","approval_mode":"unrestricted","allowed_targets":["*"],"allowed_tools":["*"],"version":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Addr: listener.Addr().String(), ConfigDir: filepath.Join(dir, "hub"), CtlToken: "fixture-control", ShellToken: "fixture-shell", OAuthClientSecret: secret, PublicOrigin: base, MCPResource: base, DefaultTimeout: 10 * time.Second})
	executor := shell.New(shell.Config{Name: "test-node", HubURL: base, BaseURL: base, Token: credential, IdentityDir: filepath.Join(dir, "identity"), SpillDir: filepath.Join(dir, "spill"), OutboxDir: filepath.Join(dir, "outbox"), MCPConfig: registry, QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, PollInterval: time.Second, HeartbeatEnabled: true, HeartbeatInterval: time.Second, DefaultHome: dir, DefaultCwd: dir})
	name, identity, err := executor.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterLocalExecutor(name, identity, credential); err != nil {
		t.Fatal(err)
	}
	s.SetNodeRuntimeCounters(executor)
	executor.SetLocalCatalogSink(func(children []map[string]any) { s.UpdateLocalChildCatalog(name, children) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	go func() { done <- s.ServeContext(ctx, listener) }()
	go func() { done <- executor.ListenAndServeContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		executor.StopCallbacks()
		<-done
		<-done
		executor.Close()
		s.Close()
	})
	encode := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"sub": "owner", "client_id": "fixture", "profile_id": "fixture-owner", "iss": base, "aud": base, "resource": base, "scope": "gptadmin.read gptadmin.exec", "kid": "gptadmin-hs256-v1", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	unsigned := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + encode(claims)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(unsigned))
	token := unsigned + "." + encode(mac.Sum(nil))
	client := &http.Client{Timeout: 15 * time.Second}
	post := func(body, sid string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, base+"/connection/fixture/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		return client.Do(req)
	}
	var sid string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		response, callErr := post(`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`, "")
		if callErr == nil {
			sid = response.Header.Get("Mcp-Session-Id")
			if response.StatusCode == http.StatusForbidden {
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				t.Fatalf("fixture initialization denied: %s", body)
			}
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		if sid != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sid == "" {
		t.Fatal("registered child did not initialize")
	}
	s.connectionMu.Lock()
	session := s.connectionSessions[sid]
	s.connectionMu.Unlock()
	request := resourcewire.Request{Target: session.Target, Ref: session.Ref, Scope: session.Scope, Instance: session.Instance, PrincipalRef: s.managedResourceCredentialRef(session.Target), Correlation: "fixture", ResourceURIs: []string{"fixture://a"}}
	streamCtx, stopStream := context.WithCancel(context.Background())
	defer stopStream()
	frames := make(chan resourcewire.Frame, 2)
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- s.StreamManagedResource(streamCtx, request, func(frame resourcewire.Frame) error { frames <- frame; return nil })
	}()
	for _, kind := range []string{"ack", "event"} {
		select {
		case frame := <-frames:
			if frame.Kind != kind {
				t.Fatalf("unexpected frame: %+v", frame)
			}
		case err := <-streamDone:
			t.Fatalf("stream ended: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("stream frame timeout")
		}
	}
	response, err := post(`{"jsonrpc":"2.0","id":"resources","method":"resources/list","params":{}}`, sid)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(data), "fixture://a") {
		t.Fatalf("ordinary queued child call failed: status=%d body=%s err=%v", response.StatusCode, data, err)
	}
	stopStream()
	select {
	case <-streamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stream cancellation did not finish")
	}
	caller := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	caller.Header.Set("Authorization", "Bearer "+token)
	if !s.mcpAuth(httptest.NewRecorder(), caller) {
		t.Fatal("fixture owner authentication failed")
	}
	descriptor := s.managedConnectionDescriptor(caller, session.Target)
	endpoint, binding := firstString(descriptor, "endpoint"), firstString(descriptor, "binding_generation")
	if endpoint == "" || binding == "" {
		t.Fatal("bound descriptor unavailable")
	}
	listenBody := `{"jsonrpc":"2.0","id":"rebind","method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"fixture","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},"notifications":{"resourceSubscriptions":["fixture://a"]}}}`
	listen, _ := http.NewRequest(http.MethodPost, base+endpoint, strings.NewReader(listenBody))
	listen.Header.Set("Authorization", "Bearer "+token)
	listen.Header.Set("Gptadmin-Connection-Binding", binding)
	listen.Header.Set("Content-Type", "application/json")
	listen.Header.Set("Accept", "application/json, text/event-stream")
	listen.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	listen.Header.Set("Mcp-Method", "subscriptions/listen")
	stream, err := client.Do(listen)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK || !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("bound listen rejected: status=%d", stream.StatusCode)
	}
	scanner := bufio.NewScanner(stream.Body)
	for _, want := range []string{"notifications/subscriptions/acknowledged", "notifications/resources/updated"} {
		found := false
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing pre-rebind %s: %v", want, scanner.Err())
		}
	}
	legacyRequest, _ := http.NewRequest(http.MethodPost, base+"/connection/fixture/mcp", strings.NewReader(listenBody))
	legacyRequest.Header = listen.Header.Clone()
	legacyRequest.Header.Del("Gptadmin-Connection-Binding")
	legacyStream, err := client.Do(legacyRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer legacyStream.Body.Close()
	if legacyStream.StatusCode != http.StatusOK || !strings.HasPrefix(legacyStream.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("legacy listen rejected: status=%d", legacyStream.StatusCode)
	}
	legacyScanner := bufio.NewScanner(legacyStream.Body)
	for _, want := range []string{"notifications/subscriptions/acknowledged", "notifications/resources/updated"} {
		found := false
		for legacyScanner.Scan() {
			if strings.Contains(legacyScanner.Text(), want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing legacy pre-rebind %s: %v", want, legacyScanner.Err())
		}
	}
	// Change the registered executor token without changing the catalog or identity.
	s.mu.Lock()
	s.localExecutorTokens["shell:"+name] = "replacement-executor-credential-1234567890"
	s.mu.Unlock()
	closed := make(chan error, 1)
	go func() {
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "data:") {
				closed <- fmt.Errorf("event delivered after executor rebind")
				return
			}
		}
		closed <- scanner.Err()
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("bound stream after rebind: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("bound stream remained open after executor rebind")
	}
	legacyClosed := make(chan struct{})
	go func() {
		for legacyScanner.Scan() {
		}
		close(legacyClosed)
	}()
	select {
	case <-legacyClosed:
		t.Fatal("legacy stream closed after executor rebind")
	case <-time.After(1500 * time.Millisecond):
	}
}
