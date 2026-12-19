package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func TestOrderedReaderDurableProbeForKnownStandaloneExecutor(t *testing.T) {
	dir := t.TempDir()
	reader := newOrderedStandaloneHub(t, dir, "standalone-reader")
	defer reader.Close()
	newCredential := func() string {
		t.Helper()
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(key[:])
	}
	valid, shared := newCredential(), newCredential()
	reader.cfg.AuthMode = "reader"
	reader.cfg.ShellToken = shared
	const name = "fixture-reader-executor"
	const path = "/queue/" + name + "/durable-capability"
	reader.ordered.statusFile = filepath.Join(reader.cfg.ConfigDir, "test-ordered-reader.json")
	view, err := json.Marshal(map[string]any{"roles": map[string]any{"coordinator": map[string]any{"owner_node_id": "fixture-coordinator"}}, "alive_table": map[string]any{reader.ordered.id: map[string]any{}, "fixture-coordinator": map[string]any{}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(reader.ordered.statusFile, view, 0600); err != nil {
		t.Fatal(err)
	}
	health := reader.ordered.health()
	if reader.cfg.AuthMode != "reader" || reader.cfg.MeshMode != "ordered" || health["writable"] != false || health["status_fresh"] != true || health["roster_member"] != true || health["coordinator"] != "fixture-coordinator" || reader.servesExecutorQueues() {
		t.Fatal("ordered reader fixture does not match expected roster and write gate")
	}
	var writerCalls atomic.Int64
	writer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writerCalls.Add(1); w.WriteHeader(http.StatusBadGateway) }))
	defer writer.Close()
	reader.memberQuorumHubs.Set([]string{writer.URL})
	type observation struct {
		code    int
		durable bool
	}
	validProbe := make(chan observation, 1)
	handler := reader.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, r)
		for k, values := range rr.Header() {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
		if tokenMatches(r, valid) {
			var b struct {
				Durable int `json:"durable_accept"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &b)
			select {
			case validProbe <- observation{rr.Code, b.Durable == 1}:
			default:
			}
		}
	}))
	defer srv.Close()
	worker := shell.New(shell.Config{Name: name, Token: valid, HubURL: srv.URL, IdentityDir: filepath.Join(dir, "identity"),
		OutboxDir: filepath.Join(dir, "outbox"), SpillDir: filepath.Join(dir, "spill"), DefaultCwd: dir, DefaultHome: dir,
		QueueEnabled: true, Mode: "long_poll", QueueTimeout: 1, QueueRetry: time.Second, ExecTimeout: 5, LogLimit: 1024, DisableSelfUpdate: true})
	defer worker.Close()
	_, identity, err := worker.LocalIdentity()
	if err != nil {
		t.Fatal(err)
	}
	reader.mu.Lock()
	reader.agents["shell:"+name] = &Agent{AgentID: "shell:" + name, Kind: "virtual_shell", Status: "online", Meta: map[string]any{
		"approved": true, "server_id": identity["server_id"], "fingerprint": identity["fingerprint"], "public_key": identity["public_key"], shellTokenHashMetaKey: shellTokenHash(valid),
	}}
	reader.mu.Unlock()
	q := url.Values{"server_id": {identity["server_id"]}, "fingerprint": {identity["fingerprint"]}, "public_key": {identity["public_key"]}}
	for _, token := range []string{"", newCredential(), shared} {
		req := httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("unbound proof for this registered standalone executor was not rejected: HTTP %d", rr.Code)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- worker.ListenAndServeContext(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case got := <-validProbe:
		if got.code != http.StatusOK || !got.durable {
			t.Fatalf("registered standalone executor was denied on an ordered reader: HTTP %d durable=%v", got.code, got.durable)
		}
	case <-ctx.Done():
		t.Fatal("the isolated standalone runtime did not send its normal capability probe")
	}
	if writerCalls.Load() != 0 {
		t.Fatal("standalone capability probe unexpectedly went to the fixture writer")
	}
}
