package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVaultHistoryCrossNode(t *testing.T) {
	writer, member, token, nodeKey := bearerAdmissionNodes(t)
	writer.cfg.AdminPassword = "synthetic"
	_, err := writer.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
		p := profiles["fixture"]
		p.AllowedTargets = []string{"hub", "shell:direct", "shell:member-a"}
		p.AllowedTools = []string{"shell_exec", "secret_status"}
		profiles["fixture"] = p
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := membershipHTTP(writer, "POST", "/admin/api/auth-snapshot/export", "fixture-owner", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	member.membershipMemberTick(&http.Client{}, true)
	member.membershipMemberTick(&http.Client{}, false)
	added := vaultAdmin(t, writer, map[string]any{"action": "add", "visibility": "shared", "name": "cross-node", "value": "fixture-value", "confirm": true}, 200)
	ref := firstString(mapValue(sliceValue(added["items"])[0]), "secret_ref")
	var context string
	submit := func(key string) map[string]any {
		t.Helper()
		for attempt := 0; attempt < 2; attempt++ {
			body, _ := json.Marshal(map[string]any{"target": "shell:member-a", "cmd": "printf synthetic-safe", "secret_env": map[string]string{"KEY": ref}, "background": true, "idempotency_key": key, "context": context})
			w := membershipHTTP(member, "POST", "/mcp-relay/shell_exec", token, body)
			var result map[string]any
			json.Unmarshal(w.Body.Bytes(), &result)
			if w.Code == 428 {
				context = firstString(result, "context")
				if context == "" {
					t.Fatalf("precondition: %v", result["error"])
				}
				continue
			}
			if w.Code != 200 {
				t.Fatalf("submit %d %.150s", w.Code, w.Body.String())
			}
			return result
		}
		t.Fatal("instruction bootstrap failed")
		return nil
	}
	first := submit("")
	id := firstString(first, "job_id")
	if id == "" {
		t.Fatal("no operation")
	}
	member.mu.Lock()
	writerURL := member.nodeIdentity.WriterURL
	member.nodeIdentity.WriterURL = "http://127.0.0.1:1"
	member.settings.Values["vault_outbox_max_events"] = 1
	member.mu.Unlock()
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		if _, err := tx.tx.Exec(`CREATE TABLE IF NOT EXISTS vault_outbox (event_id TEXT PRIMARY KEY, created REAL NOT NULL, payload BLOB NOT NULL)`); err != nil {
			return err
		}
		_, err := tx.tx.Exec(`INSERT INTO vault_outbox VALUES ('pending-fixture', ?, ?)`, float64(time.Now().Unix()), `{}`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	poll := httptest.NewRequest("GET", "https://member.example/queue/member-a?timeout=1&durable_accept=1&receipt_redaction=1&protected_output=1&server_id=member-a-identity&public_key=member-a-public&fingerprint=member-a-fingerprint", nil)
	poll.Header.Set("Authorization", "Bearer "+strings.Repeat("y", 32))
	w := httptest.NewRecorder()
	member.Handler().ServeHTTP(w, poll)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "audit") {
		t.Fatalf("saturated audit backlog must refuse dispatch: %d %s", w.Code, w.Body.String())
	}
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var n int
		if err := tx.tx.QueryRow(`SELECT count(*) FROM vault_outbox WHERE event_id='pending-fixture'`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return errors.New("saturation lost pending event")
		}
		_, err := tx.tx.Exec(`DELETE FROM vault_outbox WHERE event_id='pending-fixture'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	member.Handler().ServeHTTP(w, poll.Clone(poll.Context()))
	if w.Code != 200 || !strings.Contains(w.Body.String(), id) {
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		t.Fatalf("dispatch failed %d status %s", w.Code, firstString(v, "status"))
	}
	acceptFixtureJob(t, member, poll, id)
	var delivered []byte
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		return tx.tx.QueryRow("SELECT payload FROM vault_outbox LIMIT 1").Scan(&delivered)
	}); err != nil {
		t.Fatalf("outbox missing: %v", err)
	}
	for _, bad := range []string{"fixture-value", "printf synthetic-safe", ref, token, "writer.example"} {
		if strings.Contains(string(delivered), bad) {
			t.Fatal("sensitive data in usage outbox")
		}
	}
	member.mu.Lock()
	member.nodeIdentity.WriterURL = writerURL
	member.settings.Values["vault_outbox_max_events"] = 1
	member.mu.Unlock()
	memberConfig := member.cfg
	if err := member.Close(); err != nil {
		t.Fatal(err)
	}
	member = New(memberConfig)
	defer member.Close()
	if err := member.RegisterLocalExecutor("member-a", map[string]string{"server_id": "member-a-identity", "public_key": "member-a-public", "fingerprint": "member-a-fingerprint"}, strings.Repeat("y", 32)); err != nil {
		t.Fatal(err)
	}
	if err := member.InitializeAuthContinuity(); err != nil {
		t.Fatalf("member restart: %v", err)
	}
	member.mu.Lock()
	member.nodeIdentity.WriterURL = writerURL
	member.settings.Values["vault_outbox_max_events"] = 1
	member.mu.Unlock()
	oldPeer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	member.flushVaultOutbox(oldPeer.Client(), oldPeer.URL, "old-peer")
	oldPeer.Close()
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var count int
		if err := tx.tx.QueryRow("SELECT count(*) FROM vault_delivery_receipts").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("old peer falsely acknowledged independent storage")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if w := membershipHTTP(writer, "POST", nodeVaultUsePath, nodeKey, delivered); w.Code != 200 || !strings.Contains(w.Body.String(), `"storage":"independent-v1"`) {
			t.Fatalf("duplicate event delivery %d", w.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(writer.cfg.ConfigDir, "independent-vault-audit.sqlite")); err != nil {
		t.Fatalf("acknowledged event is not independently durable: %v", err)
	}
	member.membershipMemberTick(&http.Client{}, true)
	member.membershipMemberTick(&http.Client{}, true)
	member.flushVaultOutbox(&http.Client{}, writerURL, "different-writer-same-address")
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var count int
		if err := tx.tx.QueryRow("SELECT count(*) FROM vault_delivery_receipts WHERE writer=?", sha256Hex([]byte("different-writer-same-address"))).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("new writer at same address did not receive replay")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var count int
		if err := tx.tx.QueryRow("SELECT count(*) FROM vault_outbox").Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return errors.New("acknowledgement erased the only replayable copy")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	history := vaultAdmin(t, writer, map[string]any{"action": "history", "ref": ref}, 200)
	events := sliceValue(history["events"])
	if len(events) != 1 || firstString(mapValue(events[0]), "outcome") != "running" {
		t.Fatalf("writer cannot read dispatched use: %v", history)
	}
	if firstString(history, "last_use") == "" || firstString(history, "tracking_since") == "" || firstString(history, "coverage") != "incomplete" {
		t.Fatalf("missing durable last-use coverage: %v", history)
	}
	deniedBody, _ := json.Marshal(map[string]any{"target": "shell:member-a", "cmd": "printf synthetic-safe", "secret_env": map[string]string{"KEY": ref + "-missing"}, "background": true, "context": context})
	denied := membershipHTTP(member, "POST", "/mcp-relay/shell_exec", token, deniedBody)
	if denied.Code != 403 {
		t.Fatalf("denial status %d", denied.Code)
	}
	if rows := sliceValue(vaultAdmin(t, writer, map[string]any{"action": "history", "ref": ref}, 200)["events"]); len(rows) != 1 {
		t.Fatal("denied resolution was counted as a use")
	}
	if w := membershipHTTP(writer, "POST", nodeVaultUsePath, "not-a-node", []byte(`{}`)); w.Code != 403 {
		t.Fatalf("unauthorized audit ingestion %d", w.Code)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := New(writer.cfg)
	defer restarted.Close()
	if err := restarted.RegisterLocalExecutor("writer-node", map[string]string{"server_id": "writer-node-identity", "public_key": "writer-node-public", "fingerprint": "writer-node-fingerprint"}, strings.Repeat("x", 32)); err != nil {
		t.Fatal(err)
	}
	if err := restarted.InitializeAuthContinuity(); err != nil {
		t.Fatalf("restart auth continuity: %v", err)
	}
	if restarted.secretStoreErr != nil || restarted.secretStore == nil {
		t.Fatalf("restart vault unavailable: %v, nil=%t", restarted.secretStoreErr, restarted.secretStore == nil)
	}
	if restarted.effectiveAuthMode() == "reader" {
		t.Fatal("restart fixture switched to reader")
	}
	if _, err := restarted.auditSnapshot(); err != nil {
		t.Fatalf("restart audit unavailable: %v", err)
	}
	if _, _, _, err := restarted.remoteVaultHistory(sha256Hex([]byte(ref))); err != nil {
		t.Fatalf("restart usage storage unavailable: %v", err)
	}
	web := httptest.NewServer(restarted.Handler())
	defer web.Close()
	member.mu.Lock()
	member.nodeIdentity.WriterURL = web.URL
	member.mu.Unlock()
	result := membershipHTTP(member, "POST", "/queue/member-a/result", strings.Repeat("y", 32), []byte(`{"id":"`+id+`","result":{"returncode":0,"stdout":"<output withheld>","stderr":"<output withheld>"}}`))
	if result.Code != 200 {
		t.Fatalf("result %d: %s", result.Code, result.Body.String())
	}
	if err := member.withTaskDatabase(func(tx *taskTransaction) error {
		var count int
		if err := tx.tx.QueryRow("SELECT count(*) FROM vault_outbox").Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("terminal outcome exceeded reserved capacity")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.auditSnapshot(); err != nil {
		t.Fatalf("post-result audit unavailable: %v", err)
	}
	if _, _, _, err := restarted.remoteVaultHistory(sha256Hex([]byte(ref))); err != nil {
		t.Fatalf("post-result usage unavailable: %v", err)
	}
	if restarted.effectiveAuthMode() == "reader" {
		t.Fatal("post-result fixture switched to reader")
	}
	probe := httptest.NewRecorder()
	restarted.vaultHistory(probe, ref)
	if probe.Code != 200 {
		t.Fatalf("direct history %d: %s", probe.Code, probe.Body.String())
	}
	httpProbe := httptest.NewRequest("POST", "https://hub.example/admin/api/secrets", strings.NewReader(`{"action":"history","ref":"`+ref+`"}`))
	httpProbe.Header.Set("Origin", "https://hub.example")
	httpProbe.Header.Set("Content-Type", "application/json")
	httpProbe.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: restarted.signAdminSession(time.Now().Add(time.Hour))})
	httpResult := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(httpResult, httpProbe)
	if httpResult.Code != 200 {
		t.Fatalf("http history %d: %.200s", httpResult.Code, httpResult.Body.String())
	}
	history = vaultAdmin(t, restarted, map[string]any{"action": "history", "ref": ref}, 200)
	events = sliceValue(history["events"])
	if len(events) != 1 || firstString(mapValue(events[0]), "outcome") != "completed" {
		t.Fatalf("writer cannot read terminal use after restart: %v", history)
	}
	last := firstString(history, "last_use")
	db, err := openTaskDatabase(filepath.Join(restarted.cfg.ConfigDir, "independent-vault-audit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DELETE FROM audit_events"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	trimmed := vaultAdmin(t, restarted, map[string]any{"action": "history", "ref": ref}, 200)
	if len(sliceValue(trimmed["events"])) != 0 || last == "" || firstString(trimmed, "last_use") != last {
		t.Fatal("last-use did not survive history removal")
	}
}
