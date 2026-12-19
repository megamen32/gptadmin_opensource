package hub

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOperationalErrorsSurviveSuccessfulIngressTraffic(t *testing.T) {
	_, member, token, nodeKey := bearerAdmissionNodes(t)
	originalWriter := member.nodeIdentity.WriterURL
	slowWriter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(7 * time.Second):
		}
	}))
	defer slowWriter.Close()
	member.nodeIdentity.WriterURL = slowWriter.URL
	testHandler := member.Handler()
	ordinaryPath := filepath.Join(t.TempDir(), "ordinary-service.log")
	ordinary, err := os.Create(ordinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	oldSink := log.Writer()
	log.SetOutput(ordinary)
	defer func() {
		log.SetOutput(oldSink)
		ordinary.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "https://member.example/mcp?token=SECRET_QUERY", strings.NewReader(
		`{"jsonrpc":"2.0","id":"SECRET_PAYLOAD","method":"initialize","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Request-ID", "SECRET_REQUEST_TOKEN")
	req.Header.Set("Traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01")
	req.Header.Set("Mcp-Session-Id", "SECRET_SESSION")
	failed := httptest.NewRecorder()
	testHandler.ServeHTTP(failed, req)
	if failed.Code != http.StatusGatewayTimeout || !strings.Contains(failed.Body.String(), "auth_writer_timeout") {
		t.Fatalf("fixture did not reach actual member admission timeout: HTTP %d %s", failed.Code, failed.Body)
	}
	member.nodeIdentity.WriterURL = originalWriter
	// Model independently managed journal rotation: retire the file that
	// contained the 504, then send all successful ingress to the new sink.
	log.SetOutput(oldSink)
	if err := ordinary.Close(); err != nil {
		t.Fatal(err)
	}
	rotated := ordinaryPath + ".rotated"
	if err := os.Rename(ordinaryPath, rotated); err != nil {
		t.Fatal(err)
	}
	ordinary, err = os.Create(ordinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	log.SetOutput(ordinary)
	if err := os.Remove(rotated); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		ok := httptest.NewRecorder()
		testHandler.ServeHTTP(ok, httptest.NewRequest(http.MethodGet, "https://member.example/healthz", nil))
		if ok.Code != http.StatusOK {
			t.Fatalf("success fixture failed: HTTP %d", ok.Code)
		}
	}
	logPath := filepath.Join(member.cfg.ConfigDir, "operational-errors", "errors.jsonl")
	body, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("missing separate operational error after success traffic: %v", err)
	}
	for _, secret := range []string{token, nodeKey, "SECRET_", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "token="} {
		if secret == "" || bytes.Contains(body, []byte(secret)) {
			t.Fatal("operational store retained forbidden input")
		}
	}
	if bytes.Count(body, []byte("\n")) != 1 {
		t.Fatalf("success polluted failure-only log: %s", body)
	}
	var record map[string]any
	if err := json.Unmarshal(body, &record); err != nil ||
		record["service"] != "gptadmin-hub" || record["stage"] != "writer_bearer_admission" ||
		record["reason"] != "timeout" || record["status"] != float64(504) ||
		failed.Header().Get("X-GPTAdmin-Request-ID") == "" || record["request_id"] != failed.Header().Get("X-GPTAdmin-Request-ID") {
		t.Fatalf("incorrect safe error record or missing correlation: %s (%v)", body, err)
	}
	if stamp, err := time.Parse(time.RFC3339Nano, firstString(record, "time")); err != nil || stamp.Location() != time.UTC {
		t.Fatalf("missing UTC time: %v", record["time"])
	}
	if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("failure log is not private")
	}
}
